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

// TestParseChatCompletionRequestPreservesCompatibleFields 验证最低校验不会丢失扩展字段。
func TestParseChatCompletionRequestPreservesCompatibleFields(t *testing.T) {
	// Arrange：请求包含工具、多模态、结构化输出和超出 JavaScript 安全范围的整数。
	body := `{
		"model":"gpt-test",
		"messages":[
			{"role":"developer","content":"be concise"},
			{"role":"user","content":[{"type":"text","text":"hello"},{"type":"image_url","image_url":{"url":"https://example.test/image.png"}}]}
		],
		"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}],
		"response_format":{"type":"json_object"},
		"future_big_integer":9007199254740993,
		"stream":false
	}`

	// Act：解析为受控 raw JSON 请求。
	request, err := ParseChatCompletionRequest([]byte(body))

	// Assert：所有兼容字段和大整数文本仍存在。
	if err != nil {
		t.Fatalf("ParseChatCompletionRequest() error = %v", err)
	}
	for _, expected := range []string{
		`"tools"`,
		`"image_url"`,
		`"response_format"`,
		`9007199254740993`,
		`"stream":false`,
	} {
		if !strings.Contains(string(request.body), expected) {
			t.Fatalf("request body lost %s: %s", expected, request.body)
		}
	}
}

// TestParseChatCompletionRequestAcceptsStreamingContract 验证流式字段保持原始语义。
func TestParseChatCompletionRequestAcceptsStreamingContract(t *testing.T) {
	// Arrange：请求包含官方流式选项、未知扩展字段和大整数。
	body := `{
		"model":"gpt-test",
		"messages":[{"role":"user","content":"hello"}],
		"stream":true,
		"stream_options":{
			"include_usage":true,
			"include_obfuscation":false,
			"future_option":9007199254740993
		}
	}`

	// Act：解析流式请求。
	request, err := ParseChatCompletionRequest([]byte(body))

	// Assert：模式正确，正文没有经过 DTO 重建。
	if err != nil {
		t.Fatalf("ParseChatCompletionRequest() error = %v", err)
	}
	if !request.Streaming() {
		t.Fatal("Streaming() = false")
	}
	for _, expected := range []string{
		`"stream":true`,
		`"include_usage":true`,
		`"include_obfuscation":false`,
		`9007199254740993`,
	} {
		if !strings.Contains(string(request.body), expected) {
			t.Fatalf("request body lost %s: %s", expected, request.body)
		}
	}
}

// TestParseChatCompletionRequestRejectsInvalidContracts 验证所有本地请求守卫。
func TestParseChatCompletionRequestRejectsInvalidContracts(t *testing.T) {
	// tests 描述不允许进入上游的请求及其错误字段。
	tests := []struct {
		// name 是子测试名称。
		name string
		// body 是待解析 JSON。
		body string
		// param 是期望关联的字段。
		param string
		// code 是期望稳定错误码。
		code string
	}{
		{name: "empty", body: ``, code: "invalid_request"},
		{name: "array", body: `[]`, code: "invalid_request"},
		{name: "trailing", body: `{"model":"m","messages":[{"role":"user"}]} {}`, code: "invalid_request"},
		{name: "duplicate", body: `{"model":"m","messages":[{"role":"user"}],"stream":false,"stream":true}`, param: "stream", code: "invalid_request"},
		{name: "duplicate unknown", body: `{"model":"m","messages":[{"role":"user"}],"private-canary":1,"private-canary":2}`, code: "invalid_request"},
		{name: "missing model", body: `{"messages":[{"role":"user"}]}`, param: "model", code: "invalid_request"},
		{name: "invalid model", body: `{"model":1,"messages":[{"role":"user"}]}`, param: "model", code: "invalid_request"},
		{name: "missing messages", body: `{"model":"m"}`, param: "messages", code: "invalid_request"},
		{name: "empty messages", body: `{"model":"m","messages":[]}`, param: "messages", code: "invalid_request"},
		{name: "stream null", body: `{"model":"m","messages":[{"role":"user"}],"stream":null}`, param: "stream", code: "invalid_type"},
		{name: "stream string", body: `{"model":"m","messages":[{"role":"user"}],"stream":"false"}`, param: "stream", code: "invalid_type"},
		{name: "non-stream options", body: `{"model":"m","messages":[{"role":"user"}],"stream_options":{}}`, param: "stream_options", code: "unsupported_value"},
		{name: "null stream options", body: `{"model":"m","messages":[{"role":"user"}],"stream":true,"stream_options":null}`, param: "stream_options", code: "invalid_type"},
		{name: "array stream options", body: `{"model":"m","messages":[{"role":"user"}],"stream":true,"stream_options":[]}`, param: "stream_options", code: "invalid_type"},
		{name: "invalid include usage", body: `{"model":"m","messages":[{"role":"user"}],"stream":true,"stream_options":{"include_usage":"true"}}`, param: "stream_options", code: "invalid_type"},
		{name: "invalid include obfuscation", body: `{"model":"m","messages":[{"role":"user"}],"stream":true,"stream_options":{"include_obfuscation":null}}`, param: "stream_options", code: "invalid_type"},
		{name: "duplicate stream option", body: `{"model":"m","messages":[{"role":"user"}],"stream":true,"stream_options":{"include_usage":true,"include_usage":false}}`, param: "stream_options", code: "invalid_type"},
	}

	// 逐项验证解析错误不会包含完整请求正文。
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := ParseChatCompletionRequest([]byte(test.body))
			var validationErr *ChatCompletionValidationError
			if !errors.As(err, &validationErr) {
				t.Fatalf("ParseChatCompletionRequest() error = %v", err)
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

// TestCreateChatCompletionReplacesAuthorizationAndPreservesResponse 验证上游请求隔离和响应透明性。
func TestCreateChatCompletionReplacesAuthorizationAndPreservesResponse(t *testing.T) {
	// Arrange：模拟官方端点并记录调用次数。
	providerCredential := "test-provider-chat-key"
	var calls atomic.Int32
	responseBody := `{"id":"chatcmpl-test","object":"chat.completion","created":1,"model":"gpt-test","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call-1","type":"function","function":{"name":"lookup","arguments":"{\"id\":1}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3,"future_detail":{"cached":1}}}`
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" || r.URL.RawQuery != "" {
			t.Errorf("request = %s %s", r.Method, r.URL.String())
		}
		if r.Header.Get("Authorization") != "Bearer "+providerCredential ||
			r.Header.Get("Content-Type") != "application/json" ||
			r.Header.Get("Accept") != "application/json" ||
			r.Header.Get("User-Agent") != "aster-gateway/test" {
			t.Errorf("unexpected headers: %+v", r.Header)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		for _, expected := range []string{`"tools"`, `"future_big_integer":9007199254740993`} {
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
	request, err := ParseChatCompletionRequest([]byte(`{
		"model":"gpt-test",
		"messages":[{"role":"user","content":"hello"}],
		"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}],
		"future_big_integer":9007199254740993
	}`))
	if err != nil {
		t.Fatalf("ParseChatCompletionRequest() error = %v", err)
	}

	// Act：执行一次非流式聊天请求。
	response, err := client.CreateChatCompletion(
		context.Background(),
		resolvedChannel(server.URL+"/v1", providerCredential),
		request,
	)

	// Assert：只调用一次且完整响应未经 DTO 重建。
	if err != nil {
		t.Fatalf("CreateChatCompletion() error = %v", err)
	}
	if calls.Load() != 1 || string(response) != responseBody {
		t.Fatalf("calls = %d, response = %s", calls.Load(), response)
	}
}

// TestCreateChatCompletionRejectsInvalidSuccessResponses 验证成功状态的结构和大小边界。
func TestCreateChatCompletionRejectsInvalidSuccessResponses(t *testing.T) {
	// validRequest 是所有子测试复用的已校验请求。
	validRequest, err := ParseChatCompletionRequest([]byte(`{"model":"m","messages":[{"role":"user"}]}`))
	if err != nil {
		t.Fatalf("ParseChatCompletionRequest() error = %v", err)
	}
	// responses 覆盖最低响应契约和硬大小上限。
	responses := map[string]string{
		"array":            `[]`,
		"wrong object":     `{"id":"x","object":"response","created":1,"model":"m","choices":[{}]}`,
		"missing id":       `{"object":"chat.completion","created":1,"model":"m","choices":[{}]}`,
		"negative created": `{"id":"x","object":"chat.completion","created":-1,"model":"m","choices":[{}]}`,
		"empty choices":    `{"id":"x","object":"chat.completion","created":1,"model":"m","choices":[]}`,
		"trailing":         `{"id":"x","object":"chat.completion","created":1,"model":"m","choices":[{}]} {}`,
		"oversized":        strings.Repeat("x", int(maxChatCompletionResponseBytes)+1),
	}

	// 逐项注入响应并要求安全拒绝。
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
			_, err = client.CreateChatCompletion(
				context.Background(),
				resolvedChannel("https://api.openai.example/v1", "test-provider-chat-key"),
				validRequest,
			)
			if !errors.Is(err, ErrInvalidResponse) {
				t.Fatalf("CreateChatCompletion() error = %v", err)
			}
		})
	}
}

// TestCreateChatCompletionAcceptsResponseAtSizeLimit 验证恰好达到响应上限的合法 JSON。
func TestCreateChatCompletionAcceptsResponseAtSizeLimit(t *testing.T) {
	// Arrange：构造最小响应结构和 padding 字段并精确填满上限。
	prefix := `{"id":"chatcmpl-limit","object":"chat.completion","created":1,"model":"m","choices":[{}],"padding":"`
	suffix := `"}`
	paddingBytes := int(maxChatCompletionResponseBytes) - len(prefix) - len(suffix)
	responseBody := prefix + strings.Repeat("x", paddingBytes) + suffix
	if int64(len(responseBody)) != maxChatCompletionResponseBytes {
		t.Fatalf("response size = %d", len(responseBody))
	}
	request, err := ParseChatCompletionRequest([]byte(`{"model":"m","messages":[{"role":"user"}]}`))
	if err != nil {
		t.Fatalf("ParseChatCompletionRequest() error = %v", err)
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

	// Act：读取并校验恰好达到上限的响应。
	response, err := client.CreateChatCompletion(
		context.Background(),
		resolvedChannel("https://api.openai.example/v1", "test-provider-chat-key"),
		request,
	)

	// Assert：完整正文被接受且长度未改变。
	if err != nil || int64(len(response)) != maxChatCompletionResponseBytes {
		t.Fatalf("CreateChatCompletion() = %d bytes, %v", len(response), err)
	}
}

// TestCreateChatCompletionClassifiesUpstreamStatus 验证聊天请求复用安全上游状态分类。
func TestCreateChatCompletionClassifiesUpstreamStatus(t *testing.T) {
	// request 是所有错误状态测试复用的合法请求。
	request, err := ParseChatCompletionRequest([]byte(`{"model":"m","messages":[{"role":"user"}]}`))
	if err != nil {
		t.Fatalf("ParseChatCompletionRequest() error = %v", err)
	}
	// tests 描述状态码和稳定错误分类。
	tests := []struct {
		// status 是模拟上游状态。
		status int
		// kind 是期望分类。
		kind error
	}{
		{status: http.StatusBadRequest, kind: ErrInvalidResponse},
		{status: http.StatusUnauthorized, kind: ErrAuthentication},
		{status: http.StatusForbidden, kind: ErrAuthentication},
		{status: http.StatusTooManyRequests, kind: ErrRateLimited},
		{status: http.StatusInternalServerError, kind: ErrUnavailable},
	}

	// 每个状态只允许发生一次调用。
	for _, test := range tests {
		t.Run(http.StatusText(test.status), func(t *testing.T) {
			var calls atomic.Int32
			client, err := NewClient(doerFunc(func(*http.Request) (*http.Response, error) {
				calls.Add(1)
				return &http.Response{
					StatusCode: test.status,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"sensitive","type":"test","code":"test"}}`)),
				}, nil
			}), "aster-gateway/test")
			if err != nil {
				t.Fatalf("NewClient() error = %v", err)
			}
			_, err = client.CreateChatCompletion(
				context.Background(),
				resolvedChannel("https://api.openai.example/v1", "test-provider-chat-key"),
				request,
			)
			if !errors.Is(err, test.kind) || calls.Load() != 1 || strings.Contains(err.Error(), "sensitive") {
				t.Fatalf("error = %v, calls = %d", err, calls.Load())
			}
		})
	}
}
