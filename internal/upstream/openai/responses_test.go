package openai

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// TestParseResponseRequestPreservesCompatibleFields 验证最低控制字段校验不会丢失 Responses 扩展内容。
func TestParseResponseRequestPreservesCompatibleFields(t *testing.T) {
	// Arrange：请求同时包含多模态、工具、结构化输出、状态引用和大整数。
	body := `{
		"model":"gpt-test",
		"input":[
			{"role":"user","content":[
				{"type":"input_text","text":"hello"},
				{"type":"input_image","image_url":"https://example.test/image.png"},
				{"type":"input_file","file_id":"file-test"}
			]}
		],
		"tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}],
		"text":{"format":{"type":"json_schema","name":"answer","schema":{"type":"object"}}},
		"previous_response_id":"resp-previous",
		"future_big_integer":9007199254740993,
		"store":false,
		"stream":false
	}`

	// Act：解析为保留原始 JSON 的受控请求。
	request, err := ParseResponseRequest([]byte(body))

	// Assert：响应模式正确且兼容字段没有经过 DTO 重建。
	if err != nil {
		t.Fatalf("ParseResponseRequest() error = %v", err)
	}
	if request.Streaming() {
		t.Fatal("Streaming() = true")
	}
	for _, expected := range []string{
		`"input_image"`,
		`"input_file"`,
		`"tools"`,
		`"json_schema"`,
		`"previous_response_id"`,
		`9007199254740993`,
		`"store":false`,
	} {
		if !strings.Contains(string(request.body), expected) {
			t.Fatalf("request body lost %s: %s", expected, request.body)
		}
	}
}

// TestParseResponseRequestAcceptsStreamingContract 验证流式控制字段与未知选项保持原始语义。
func TestParseResponseRequestAcceptsStreamingContract(t *testing.T) {
	// Arrange：官方创建参数允许 model 和 input 由其他状态或提示词配置提供。
	body := `{
		"prompt":{"id":"pmpt-test","variables":{"name":"Aster"}},
		"stream":true,
		"stream_options":{
			"include_obfuscation":false,
			"future_option":9007199254740993
		}
	}`

	// Act：解析流式请求。
	request, err := ParseResponseRequest([]byte(body))

	// Assert：不额外要求固定 model/input，且流式选项原样保留。
	if err != nil {
		t.Fatalf("ParseResponseRequest() error = %v", err)
	}
	if !request.Streaming() {
		t.Fatal("Streaming() = false")
	}
	for _, expected := range []string{
		`"prompt"`,
		`"stream":true`,
		`"include_obfuscation":false`,
		`9007199254740993`,
	} {
		if !strings.Contains(string(request.body), expected) {
			t.Fatalf("request body lost %s: %s", expected, request.body)
		}
	}
}

// TestParseResponseRequestRejectsInvalidContracts 验证所有本地 Responses 控制字段守卫。
func TestParseResponseRequestRejectsInvalidContracts(t *testing.T) {
	// tests 描述不允许进入上游的请求及对应公开错误。
	tests := []struct {
		// name 是子测试名称。
		name string
		// body 是待解析 JSON。
		body string
		// param 是期望关联的固定字段。
		param string
		// code 是期望稳定错误码。
		code string
	}{
		{name: "empty", body: ``, code: "invalid_request"},
		{name: "array", body: `[]`, code: "invalid_request"},
		{name: "trailing", body: `{"model":"m"} {}`, code: "invalid_request"},
		{name: "duplicate stream", body: `{"stream":false,"stream":true}`, param: "stream", code: "invalid_request"},
		{name: "duplicate model", body: `{"model":"a","model":"b"}`, param: "model", code: "invalid_request"},
		{name: "duplicate unknown", body: `{"private-canary":1,"private-canary":2}`, code: "invalid_request"},
		{name: "stream null", body: `{"stream":null}`, param: "stream", code: "invalid_type"},
		{name: "stream string", body: `{"stream":"true"}`, param: "stream", code: "invalid_type"},
		{name: "non-stream options", body: `{"stream_options":{}}`, param: "stream_options", code: "unsupported_value"},
		{name: "null stream options", body: `{"stream":true,"stream_options":null}`, param: "stream_options", code: "invalid_type"},
		{name: "array stream options", body: `{"stream":true,"stream_options":[]}`, param: "stream_options", code: "invalid_type"},
		{name: "invalid obfuscation", body: `{"stream":true,"stream_options":{"include_obfuscation":"false"}}`, param: "stream_options", code: "invalid_type"},
		{name: "null obfuscation", body: `{"stream":true,"stream_options":{"include_obfuscation":null}}`, param: "stream_options", code: "invalid_type"},
		{name: "duplicate option", body: `{"stream":true,"stream_options":{"include_obfuscation":true,"include_obfuscation":false}}`, param: "stream_options", code: "invalid_type"},
	}

	// 逐项确认错误分类固定且不包含原始正文。
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := ParseResponseRequest([]byte(test.body))
			var validationErr *ResponseValidationError
			if !errors.As(err, &validationErr) {
				t.Fatalf("ParseResponseRequest() error = %v", err)
			}
			if validationErr.Param != test.param || validationErr.Code != test.code {
				t.Fatalf("validation error = %+v", validationErr)
			}
			if test.body != "" && strings.Contains(validationErr.Error(), test.body) {
				t.Fatal("validation error exposed request body")
			}
		})
	}
}

// TestCreateResponseReplacesAuthorizationAndPreservesContract 验证非流式 Responses 上游请求隔离。
func TestCreateResponseReplacesAuthorizationAndPreservesContract(t *testing.T) {
	// Arrange：TLS 上游验证固定端点、白名单头和透明正文。
	providerCredential := "test-provider-response-key"
	var calls atomic.Int32
	responseBody := `{"id":"resp-test","object":"response","created_at":1.25,"model":"gpt-test","output":[{"type":"function_call","name":"lookup","arguments":"{\"id\":1}"}],"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3},"future_big_integer":9007199254740993}`
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" || r.URL.RawQuery != "" {
			t.Errorf("request = %s %s", r.Method, r.URL.String())
		}
		if r.Header.Get("Authorization") != "Bearer "+providerCredential ||
			r.Header.Get("Content-Type") != "application/json" ||
			r.Header.Get("Accept") != "application/json" ||
			r.Header.Get("User-Agent") != "aster-gateway/test" {
			t.Errorf("unexpected headers: %+v", r.Header)
		}
		if r.Header.Get("Cookie") != "" || r.Header.Get("X-Unsafe-Client-Header") != "" {
			t.Errorf("unsafe upstream headers: %+v", r.Header)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		for _, expected := range []string{
			`"input_image"`,
			`"tools"`,
			`"future_big_integer":9007199254740993`,
		} {
			if !strings.Contains(string(body), expected) {
				t.Errorf("upstream body lost %s: %s", expected, body)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(responseBody))
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(server.Client(), "aster-gateway/test")
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	request, err := ParseResponseRequest([]byte(`{
		"model":"gpt-test",
		"input":[{"role":"user","content":[{"type":"input_image","image_url":"https://example.test/image.png"}]}],
		"tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}],
		"future_big_integer":9007199254740993,
		"store":false
	}`))
	if err != nil {
		t.Fatalf("ParseResponseRequest() error = %v", err)
	}

	// Act：执行一次非流式创建。
	response, err := client.CreateResponse(
		context.Background(),
		resolvedChannel(server.URL+"/v1", providerCredential),
		request,
	)

	// Assert：只调用一次，响应原始字节保持不变。
	if err != nil {
		t.Fatalf("CreateResponse() error = %v", err)
	}
	if calls.Load() != 1 || string(response) != responseBody {
		t.Fatalf("calls = %d, response = %s", calls.Load(), response)
	}
}

// TestCreateResponseRejectsInvalidSuccessResponses 验证非流式成功响应的最低契约和大小边界。
func TestCreateResponseRejectsInvalidSuccessResponses(t *testing.T) {
	// validRequest 是所有子测试复用的已校验请求。
	validRequest, err := ParseResponseRequest([]byte(`{"model":"m","input":"hello"}`))
	if err != nil {
		t.Fatalf("ParseResponseRequest() error = %v", err)
	}
	// responses 覆盖对象身份、创建时间、输出和解析边界。
	responses := map[string]string{
		"array":            `[]`,
		"wrong object":     `{"id":"x","object":"chat.completion","created_at":1,"model":"m","output":[]}`,
		"missing id":       `{"object":"response","created_at":1,"model":"m","output":[]}`,
		"empty model":      `{"id":"x","object":"response","created_at":1,"model":"","output":[]}`,
		"negative created": `{"id":"x","object":"response","created_at":-1,"model":"m","output":[]}`,
		"string created":   `{"id":"x","object":"response","created_at":"1","model":"m","output":[]}`,
		"null output":      `{"id":"x","object":"response","created_at":1,"model":"m","output":null}`,
		"object output":    `{"id":"x","object":"response","created_at":1,"model":"m","output":{}}`,
		"trailing":         `{"id":"x","object":"response","created_at":1,"model":"m","output":[]} {}`,
		"oversized":        strings.Repeat("x", int(maxResponseResponseBytes)+1),
	}

	// 逐项注入异常响应并要求稳定拒绝。
	for name, responseBody := range responses {
		t.Run(name, func(t *testing.T) {
			client, err := NewClient(doerFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(responseBody)),
				}, nil
			}), "aster-gateway/test")
			if err != nil {
				t.Fatalf("NewClient() error = %v", err)
			}
			_, err = client.CreateResponse(
				context.Background(),
				resolvedChannel("https://api.openai.example/v1", "test-provider-response-key"),
				validRequest,
			)
			if !errors.Is(err, ErrInvalidResponse) {
				t.Fatalf("CreateResponse() error = %v", err)
			}
		})
	}
}

// TestCreateResponseAcceptsResponseAtSizeLimit 验证恰好达到上限的 Response JSON 可以完整返回。
func TestCreateResponseAcceptsResponseAtSizeLimit(t *testing.T) {
	// Arrange：使用未知 padding 字段精确填满非流式成功响应上限。
	prefix := `{"id":"resp-limit","object":"response","created_at":1,"model":"m","output":[],"padding":"`
	suffix := `"}`
	paddingBytes := int(maxResponseResponseBytes) - len(prefix) - len(suffix)
	responseBody := prefix + strings.Repeat("x", paddingBytes) + suffix
	if int64(len(responseBody)) != maxResponseResponseBytes {
		t.Fatalf("response size = %d", len(responseBody))
	}
	request, err := ParseResponseRequest([]byte(`{"model":"m","input":"hello"}`))
	if err != nil {
		t.Fatalf("ParseResponseRequest() error = %v", err)
	}
	client, err := NewClient(doerFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(responseBody)),
		}, nil
	}), "aster-gateway/test")
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	// Act：读取并验证达到上限的完整响应。
	response, err := client.CreateResponse(
		context.Background(),
		resolvedChannel("https://api.openai.example/v1", "test-provider-response-key"),
		request,
	)

	// Assert：正文长度和内容都没有变化。
	if err != nil || int64(len(response)) != maxResponseResponseBytes {
		t.Fatalf("CreateResponse() = %d bytes, %v", len(response), err)
	}
}

// TestCreateResponseClassifiesUpstreamStatus 验证 Responses 复用安全上游状态分类。
func TestCreateResponseClassifiesUpstreamStatus(t *testing.T) {
	// request 是所有错误状态测试复用的合法非流式请求。
	request, err := ParseResponseRequest([]byte(`{"model":"m","input":"hello"}`))
	if err != nil {
		t.Fatalf("ParseResponseRequest() error = %v", err)
	}
	// tests 描述上游状态与稳定错误分类。
	tests := []struct {
		// status 是模拟上游 HTTP 状态。
		status int
		// kind 是期望的内部错误分类。
		kind error
	}{
		{status: http.StatusBadRequest, kind: ErrInvalidResponse},
		{status: http.StatusUnauthorized, kind: ErrAuthentication},
		{status: http.StatusForbidden, kind: ErrAuthentication},
		{status: http.StatusTooManyRequests, kind: ErrRateLimited},
		{status: http.StatusInternalServerError, kind: ErrUnavailable},
	}

	// 每个状态只允许发生一次上游调用。
	for _, test := range tests {
		t.Run(http.StatusText(test.status), func(t *testing.T) {
			var calls atomic.Int32
			client, err := NewClient(doerFunc(func(*http.Request) (*http.Response, error) {
				calls.Add(1)
				return &http.Response{
					StatusCode: test.status,
					Header:     make(http.Header),
					Body: io.NopCloser(strings.NewReader(
						`{"error":{"message":"sensitive","type":"test","code":"test"}}`,
					)),
				}, nil
			}), "aster-gateway/test")
			if err != nil {
				t.Fatalf("NewClient() error = %v", err)
			}
			_, err = client.CreateResponse(
				context.Background(),
				resolvedChannel("https://api.openai.example/v1", "test-provider-response-key"),
				request,
			)
			if !errors.Is(err, test.kind) ||
				calls.Load() != 1 ||
				strings.Contains(err.Error(), "sensitive") {
				t.Fatalf("error = %v, calls = %d", err, calls.Load())
			}
		})
	}
}
