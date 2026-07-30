package anthropic

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aster-gateway/internal/modelapi"
	"aster-gateway/internal/provider"
)

// anthropicDoerFunc 允许测试以内联函数构造最小请求执行器。
type anthropicDoerFunc func(*http.Request) (*http.Response, error)

// Do 调用测试注入的请求函数。
func (function anthropicDoerFunc) Do(request *http.Request) (*http.Response, error) {
	// 1. 直接转发参数，便于测试观察是否发生网络发送。
	return function(request)
}

// anthropicFailingReadCloser 模拟收到响应头后正文读取失败。
type anthropicFailingReadCloser struct{}

// Read 始终返回固定传输读取错误。
func (anthropicFailingReadCloser) Read([]byte) (int, error) {
	// 1. 固定错误不包含 URL、凭据或响应正文。
	return 0, errors.New("test response body read failed")
}

// Close 模拟成功关闭无资源的测试正文。
func (anthropicFailingReadCloser) Close() error {
	// 1. 测试读取器没有需要释放的外部资源。
	return nil
}

// anthropicCancelingSuccessReadCloser 返回正文时同步取消父上下文。
type anthropicCancelingSuccessReadCloser struct {
	// cancel 终止当前测试请求上下文。
	cancel context.CancelFunc
	// body 是一次性返回的测试正文。
	body []byte
	// read 表示正文是否已经交付。
	read bool
}

// Read 返回一次完整正文并触发父上下文取消。
func (r *anthropicCancelingSuccessReadCloser) Read(destination []byte) (int, error) {
	// 1. 已经交付正文后返回标准 EOF。
	if r.read {
		return 0, io.EOF
	}
	// 2. 取消与成功读取发生在同一边界，验证取消语义优先。
	r.read = true
	r.cancel()
	return copy(destination, r.body), nil
}

// Close 模拟成功关闭已经取消的测试正文。
func (*anthropicCancelingSuccessReadCloser) Close() error {
	// 测试读取器没有外部资源需要释放。
	return nil
}

// TestCreateChatCompletionSendsAnthropicRequest 验证认证头、路径、正文和响应转换。
func TestCreateChatCompletionSendsAnthropicRequest(t *testing.T) {
	// 1. 模拟上游严格检查固定 Anthropic 协议和禁止透传的请求头。
	credential := "test-anthropic-api-key"
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost ||
			r.URL.Path != "/v1/messages" ||
			r.URL.RawQuery != "" {
			t.Errorf("request = %s %s", r.Method, r.URL.String())
		}
		if r.Header.Get("x-api-key") != credential ||
			r.Header.Get("anthropic-version") != APIVersion ||
			r.Header.Get("Content-Type") != "application/json" ||
			r.Header.Get("Accept") != "application/json" ||
			r.Header.Get("User-Agent") != "aster-gateway/test" {
			t.Errorf("unexpected headers: %+v", r.Header)
		}
		if r.Header.Get("Authorization") != "" ||
			r.Header.Get("anthropic-beta") != "" {
			t.Errorf("downstream-only headers leaked: %+v", r.Header)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		wantBody := `{"model":"claude-test","max_tokens":32,"messages":[{"role":"user","content":[{"type":"text","text":"hello"}]}]}`
		if string(body) != wantBody {
			t.Errorf("request body = %s, want %s", body, wantBody)
		}

		// 2. 返回合法 Anthropic 消息，包含必须被客户端转换的用量。
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"msg_test",
			"type":"message",
			"role":"assistant",
			"content":[{"type":"text","text":"你好"}],
			"model":"claude-test",
			"stop_reason":"end_turn",
			"stop_sequence":null,
			"usage":{"input_tokens":2,"output_tokens":3}
		}`))
	}))
	t.Cleanup(server.Close)
	client, err := NewClientWithOptions(ClientOptions{
		HTTPClient: server.Client(),
		UserAgent:  "aster-gateway/test",
		Now: func() time.Time {
			// 1. 固定创建时间用于精确断言转换结果。
			return time.Unix(1_700_000_000, 0)
		},
	})
	if err != nil {
		t.Fatalf("NewClientWithOptions() error = %v", err)
	}

	// 3. 执行一次非流式调用。
	response, err := client.CreateChatCompletion(
		context.Background(),
		anthropicResolvedChannel(server.URL+"/v1", credential),
		minimalChatRequest(),
	)

	// 4. 上游只能调用一次，输出必须是稳定 OpenAI Chat Completion JSON。
	if err != nil {
		t.Fatalf("CreateChatCompletion() error = %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1", calls.Load())
	}
	want := `{"id":"msg_test","object":"chat.completion","created":1700000000,"model":"claude-test","choices":[{"index":0,"message":{"role":"assistant","content":"你好"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}}`
	if string(response) != want {
		t.Fatalf("CreateChatCompletion() = %s, want %s", response, want)
	}
}

// TestCreateChatCompletionClassifiesUpstreamErrors 验证状态分类和错误正文脱敏。
func TestCreateChatCompletionClassifiesUpstreamErrors(t *testing.T) {
	// 1. tests 描述每个 Anthropic 状态的稳定内部分类。
	tests := []struct {
		// status 是模拟 HTTP 状态码。
		status int
		// kind 是期望 errors.Is 匹配的分类。
		kind error
	}{
		{status: http.StatusBadRequest, kind: ErrInvalidRequest},
		{status: http.StatusUnauthorized, kind: ErrAuthentication},
		{status: http.StatusForbidden, kind: ErrAuthentication},
		{status: http.StatusRequestTimeout, kind: ErrTimeout},
		{status: http.StatusTooManyRequests, kind: ErrRateLimited},
		{status: http.StatusInternalServerError, kind: ErrUnavailable},
		{status: 529, kind: ErrOverloaded},
		{status: http.StatusFound, kind: ErrInvalidResponse},
	}

	// 2. 每个状态使用隔离 TLS 服务并确认原始 message 不进入错误。
	for _, test := range tests {
		t.Run(http.StatusText(test.status), func(t *testing.T) {
			secretMessage := "sensitive upstream diagnostic"
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("request-id", "req_test-123")
				w.WriteHeader(test.status)
				_, _ = w.Write([]byte(`{
					"type":"error",
					"error":{"type":"overloaded_error","message":"` + secretMessage + `"}
				}`))
			}))
			t.Cleanup(server.Close)
			client, err := NewClient(server.Client(), "aster-gateway/test")
			if err != nil {
				t.Fatalf("NewClient() error = %v", err)
			}

			// 3. 错误必须保留受限机器诊断并删除敏感消息和凭据。
			_, err = client.CreateChatCompletion(
				context.Background(),
				anthropicResolvedChannel(server.URL, "test-anthropic-api-key"),
				minimalChatRequest(),
			)
			if !errors.Is(err, test.kind) {
				t.Fatalf("CreateChatCompletion() error = %v, want %v", err, test.kind)
			}
			if strings.Contains(err.Error(), secretMessage) ||
				strings.Contains(err.Error(), "test-anthropic-api-key") {
				t.Fatalf("error leaked sensitive value: %v", err)
			}
			var upstreamErr *Error
			if !errors.As(err, &upstreamErr) ||
				upstreamErr.RequestID != "req_test-123" ||
				upstreamErr.Type != "overloaded_error" {
				t.Fatalf("safe diagnostics = %+v", upstreamErr)
			}
		})
	}
}

// TestCreateChatCompletionRejectsInvalidSuccess 验证媒体类型、JSON 和大小边界。
func TestCreateChatCompletionRejectsInvalidSuccess(t *testing.T) {
	// 1. responses 列出无法作为 Anthropic 消息接受的成功响应。
	responses := []struct {
		// name 是子测试名称。
		name string
		// contentType 是模拟响应媒体类型。
		contentType string
		// body 是模拟响应正文。
		body string
	}{
		{name: "missing media type", body: `{}`},
		{name: "wrong media type", contentType: "text/plain", body: `{}`},
		{name: "malformed JSON", contentType: "application/json", body: `{`},
		{name: "trailing JSON", contentType: "application/json", body: `{}` + `{}`},
		{
			name:        "duplicate identity",
			contentType: "application/json",
			body:        `{"id":"first","id":"second"}`,
		},
		{
			name:        "nested duplicate",
			contentType: "application/json",
			body:        `{"content":[{"type":"text","text":"first","text":"second"}]}`,
		},
		{name: "invalid contract", contentType: "application/json", body: `{}`},
		{
			name:        "oversized",
			contentType: "application/json",
			body:        strings.Repeat("x", int(maxMessageResponseBytes)+1),
		},
	}

	// 2. 每个非法响应都必须在写出任何 OpenAI JSON 前失败。
	for _, test := range responses {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if test.contentType != "" {
					w.Header().Set("Content-Type", test.contentType)
				}
				_, _ = w.Write([]byte(test.body))
			}))
			t.Cleanup(server.Close)
			client, err := NewClient(server.Client(), "aster-gateway/test")
			if err != nil {
				t.Fatalf("NewClient() error = %v", err)
			}
			response, err := client.CreateChatCompletion(
				context.Background(),
				anthropicResolvedChannel(server.URL, "test-anthropic-api-key"),
				minimalChatRequest(),
			)
			if !errors.Is(err, ErrInvalidResponse) || response != nil {
				t.Fatalf("CreateChatCompletion() = %s, %v", response, err)
			}
		})
	}
}

// TestCreateChatCompletionStoresOnlySanitizedDiagnostics 验证导出错误字段本身已经脱敏。
func TestCreateChatCompletionStoresOnlySanitizedDiagnostics(t *testing.T) {
	// 1. 自定义响应携带无法安全记录的空白、等号、控制字符和 Unicode。
	client, err := newClientWithDoer(anthropicDoerFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header: http.Header{
				"request-id": []string{" req\nsecret=value中文 "},
			},
			Body: io.NopCloser(strings.NewReader(`{
				"type":"error",
				"error":{"type":"rate_limit_error raw=secret中文","message":"hidden"}
			}`)),
		}, nil
	}), "aster-gateway/test", time.Now)
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	// 2. 不仅 Error 文本，导出的 RequestID 与 Type 字段也必须只含安全字符。
	_, err = client.CreateChatCompletion(
		context.Background(),
		anthropicResolvedChannel("https://api.anthropic.example/v1", "test-anthropic-api-key"),
		minimalChatRequest(),
	)
	var upstreamErr *Error
	if !errors.As(err, &upstreamErr) || !errors.Is(err, ErrRateLimited) {
		t.Fatalf("CreateChatCompletion() error = %v", err)
	}
	for fieldName, value := range map[string]string{
		"request_id": upstreamErr.RequestID,
		"type":       upstreamErr.Type,
	} {
		if value != "" {
			t.Fatalf("%s = %q, want unsafe token rejected", fieldName, value)
		}
	}
}

// TestCreateChatCompletionHandlesTransportFailures 验证超时和正文断连分类。
func TestCreateChatCompletionHandlesTransportFailures(t *testing.T) {
	// 1. 客户端总超时必须转换为稳定 ErrTimeout。
	timeoutServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(50 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(timeoutServer.Close)
	timeoutHTTPClient := NewHTTPClient(10 * time.Millisecond)
	timeoutHTTPClient.Transport = timeoutServer.Client().Transport
	timeoutClient, err := NewClient(timeoutHTTPClient, "aster-gateway/test")
	if err != nil {
		t.Fatalf("NewClient(timeout) error = %v", err)
	}
	_, err = timeoutClient.CreateChatCompletion(
		context.Background(),
		anthropicResolvedChannel(timeoutServer.URL, "test-anthropic-api-key"),
		minimalChatRequest(),
	)
	if !errors.Is(err, ErrTimeout) || strings.Contains(err.Error(), timeoutServer.URL) {
		t.Fatalf("timeout error = %v", err)
	}

	// 2. 已收到成功响应头后的普通读取故障必须归类为不可用。
	readFailureClient, err := newClientWithDoer(anthropicDoerFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header: http.Header{
				"Content-Type": []string{"application/json"},
			},
			Body: anthropicFailingReadCloser{},
		}, nil
	}), "aster-gateway/test", time.Now)
	if err != nil {
		t.Fatalf("NewClient(read failure) error = %v", err)
	}
	_, err = readFailureClient.CreateChatCompletion(
		context.Background(),
		anthropicResolvedChannel("https://api.anthropic.example/v1", "test-anthropic-api-key"),
		minimalChatRequest(),
	)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("read failure error = %v, want ErrUnavailable", err)
	}
}

// TestCreateChatCompletionHandlesNilResponseAndCancellation 验证异常执行器与调用方取消。
func TestCreateChatCompletionHandlesNilResponseAndCancellation(t *testing.T) {
	// 1. 没有错误却返回 nil 响应属于无效上游响应。
	nilResponseClient, err := newClientWithDoer(anthropicDoerFunc(
		func(*http.Request) (*http.Response, error) {
			return nil, nil
		},
	), "aster-gateway/test", time.Now)
	if err != nil {
		t.Fatalf("NewClient(nil response) error = %v", err)
	}
	_, err = nilResponseClient.CreateChatCompletion(
		context.Background(),
		anthropicResolvedChannel("https://api.anthropic.example/v1", "test-anthropic-api-key"),
		minimalChatRequest(),
	)
	if !errors.Is(err, ErrInvalidResponse) {
		t.Fatalf("nil response error = %v, want ErrInvalidResponse", err)
	}

	// 2. 调用方主动取消必须原样返回 context.Canceled。
	canceledContext, cancel := context.WithCancel(context.Background())
	cancel()
	cancelClient, err := newClientWithDoer(anthropicDoerFunc(
		func(request *http.Request) (*http.Response, error) {
			return nil, request.Context().Err()
		},
	), "aster-gateway/test", time.Now)
	if err != nil {
		t.Fatalf("NewClient(cancel) error = %v", err)
	}
	_, err = cancelClient.CreateChatCompletion(
		canceledContext,
		anthropicResolvedChannel("https://api.anthropic.example/v1", "test-anthropic-api-key"),
		minimalChatRequest(),
	)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled error = %v, want context.Canceled", err)
	}
}

// TestCreateChatCompletionPreservesCancellationAtSuccessBoundaries 验证成功响应不会掩盖父上下文取消。
func TestCreateChatCompletionPreservesCancellationAtSuccessBoundaries(t *testing.T) {
	// tests 覆盖 Do 返回成功响应和成功正文读取两个竞态边界。
	tests := []struct {
		// name 是子测试名称。
		name string
		// do 构造会在指定阶段取消父上下文的请求执行器。
		do func(context.CancelFunc) anthropicDoerFunc
	}{
		{
			name: "after response headers",
			do: func(cancel context.CancelFunc) anthropicDoerFunc {
				return func(*http.Request) (*http.Response, error) {
					cancel()
					return &http.Response{
						StatusCode: http.StatusOK,
						Header: http.Header{
							"Content-Type": []string{"application/json"},
						},
						Body: io.NopCloser(strings.NewReader(`{}`)),
					}, nil
				}
			},
		},
		{
			name: "during successful body read",
			do: func(cancel context.CancelFunc) anthropicDoerFunc {
				return func(*http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header: http.Header{
							"Content-Type": []string{"application/json"},
						},
						Body: &anthropicCancelingSuccessReadCloser{
							cancel: cancel,
							body:   []byte(`{}`),
						},
					}, nil
				}
			},
		},
	}

	// 逐项调用完整客户端入口，确保取消可以被 routing 层稳定识别。
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			client, err := newClientWithDoer(
				test.do(cancel),
				"aster-gateway/test",
				time.Now,
			)
			if err != nil {
				t.Fatalf("NewClient() error = %v", err)
			}
			_, err = client.CreateChatCompletion(
				ctx,
				anthropicResolvedChannel(
					"https://api.anthropic.example/v1",
					"test-anthropic-api-key",
				),
				minimalChatRequest(),
			)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf(
					"CreateChatCompletion() error = %v, want context.Canceled",
					err,
				)
			}
		})
	}
}

// TestAnthropicHTTPClientRejectsRedirect 验证生产客户端不转发 API Key。
func TestAnthropicHTTPClientRejectsRedirect(t *testing.T) {
	// 1. 明文目标服务记录是否收到跨主机重定向请求或 Anthropic API Key。
	var targetCalls atomic.Int32
	var targetAPIKey atomic.Value
	target := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		targetCalls.Add(1)
		targetAPIKey.Store(r.Header.Get("x-api-key"))
	}))
	t.Cleanup(target.Close)
	source := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(source.Close)

	// 2. 调用方提供会自动跟随重定向的普通客户端，构造器必须复制并收紧其策略。
	httpClient := source.Client()
	httpClient.Timeout = time.Second
	if httpClient.CheckRedirect != nil {
		t.Fatal("test client unexpectedly rejects redirects before construction")
	}
	client, err := NewClient(httpClient, "aster-gateway/test")
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	if httpClient.CheckRedirect != nil {
		t.Fatal("NewClient() mutated the caller-owned HTTP client")
	}

	// 3. 首个 307 必须作为无效响应保留，目标服务不得收到请求或密钥。
	_, err = client.CreateChatCompletion(
		context.Background(),
		anthropicResolvedChannel(source.URL, "test-anthropic-api-key"),
		minimalChatRequest(),
	)
	if !errors.Is(err, ErrInvalidResponse) || targetCalls.Load() != 0 {
		t.Fatalf("CreateChatCompletion() error = %v, target calls = %d", err, targetCalls.Load())
	}
	if value := targetAPIKey.Load(); value != nil {
		t.Fatalf("redirect target received x-api-key %q", value)
	}
}

// TestCreateChatCompletionRejectsInvalidLocalInputBeforeSending 验证本地输入防御边界。
func TestCreateChatCompletionRejectsInvalidLocalInputBeforeSending(t *testing.T) {
	// 1. 注入任何调用都会失败的执行器，确认所有错误在网络前发生。
	var calls atomic.Int32
	client, err := newClientWithDoer(anthropicDoerFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, errors.New("unexpected request")
	}), "aster-gateway/test", time.Now)
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	// 2. 协议不匹配、禁用渠道、不安全 URL 和流式请求均应本地拒绝。
	invalidCases := []struct {
		// name 是子测试名称。
		name string
		// channel 是待验证渠道。
		channel provider.ResolvedChannel
		// request 是待验证规范化请求。
		request modelapi.ChatRequest
	}{
		{
			name: "wrong provider",
			channel: provider.ResolvedChannel{
				Channel: provider.Channel{
					Provider: provider.KindOpenAI,
					Status:   provider.StatusActive,
					BaseURL:  "https://api.anthropic.example/v1",
				},
				Credential: "test-anthropic-api-key",
			},
			request: minimalChatRequest(),
		},
		{
			name: "disabled channel",
			channel: provider.ResolvedChannel{
				Channel: provider.Channel{
					Provider: provider.KindAnthropic,
					Status:   provider.StatusDisabled,
					BaseURL:  "https://api.anthropic.example/v1",
				},
				Credential: "test-anthropic-api-key",
			},
			request: minimalChatRequest(),
		},
		{
			name:    "unsafe base URL",
			channel: anthropicResolvedChannel("http://api.anthropic.example/v1", "test-anthropic-api-key"),
			request: minimalChatRequest(),
		},
		{
			name:    "stream request",
			channel: anthropicResolvedChannel("https://api.anthropic.example/v1", "test-anthropic-api-key"),
			request: func() modelapi.ChatRequest {
				// request 从合法基线开启 stream。
				request := minimalChatRequest()
				request.Stream = true
				return request
			}(),
		},
	}
	for _, test := range invalidCases {
		t.Run(test.name, func(t *testing.T) {
			_, err := client.CreateChatCompletion(
				context.Background(),
				test.channel,
				test.request,
			)
			if !errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("CreateChatCompletion() error = %v, want ErrInvalidRequest", err)
			}
		})
	}
	if calls.Load() != 0 {
		t.Fatalf("invalid local input sent %d requests", calls.Load())
	}
}

// TestNewAnthropicClientRejectsInvalidDependencies 验证客户端构造边界。
func TestNewAnthropicClientRejectsInvalidDependencies(t *testing.T) {
	// 1. 空执行器、空 User-Agent 和控制字符都必须在启动阶段拒绝。
	if _, err := NewClient(nil, "aster-gateway/test"); err == nil {
		t.Fatal("NewClient(nil) error = nil")
	}
	for _, userAgent := range []string{"", "aster\n gateway", "网关"} {
		if _, err := NewClient(http.DefaultClient, userAgent); err == nil {
			t.Fatalf("NewClient(%q) error = nil", userAgent)
		}
	}
}

// TestNewAnthropicStreamingHTTPClientAvoidsBodyTimeout 验证生产流式传输不会继承普通请求总时限。
func TestNewAnthropicStreamingHTTPClientAvoidsBodyTimeout(t *testing.T) {
	// 1. 流式客户端只把配置时长应用于连接、TLS 和响应头阶段。
	stageTimeout := 7 * time.Second
	httpClient := NewStreamingHTTPClient(stageTimeout)
	if httpClient.Timeout != 0 {
		t.Fatalf("Timeout = %s, want 0", httpClient.Timeout)
	}
	transport, ok := httpClient.Transport.(*http.Transport)
	if !ok || transport == nil {
		t.Fatalf("Transport = %T, want *http.Transport", httpClient.Transport)
	}
	if transport.TLSHandshakeTimeout != stageTimeout ||
		transport.ResponseHeaderTimeout != stageTimeout {
		t.Fatalf(
			"stage timeouts = %s/%s, want %s",
			transport.TLSHandshakeTimeout,
			transport.ResponseHeaderTimeout,
			stageTimeout,
		)
	}

	// 2. 流式客户端仍然拒绝重定向，避免 x-api-key 离开原始渠道地址。
	if httpClient.CheckRedirect == nil {
		t.Fatal("CheckRedirect = nil")
	}
	if err := httpClient.CheckRedirect(
		&http.Request{},
		nil,
	); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("CheckRedirect() error = %v, want ErrUseLastResponse", err)
	}
}

// minimalChatRequest 返回客户端测试使用的最小合法规范化请求。
func minimalChatRequest() modelapi.ChatRequest {
	// 1. 每次调用返回独立切片，避免子测试共享可变状态。
	return modelapi.ChatRequest{
		Model:     "claude-test",
		MaxTokens: 32,
		Messages: []modelapi.Message{{
			Role: modelapi.RoleUser,
			Content: []modelapi.ContentPart{{
				Kind: modelapi.ContentPartText,
				Text: "hello",
			}},
		}},
		ToolChoice: modelapi.ToolChoice{Kind: modelapi.ToolChoiceNone},
	}
}

// anthropicResolvedChannel 构造启用的 Anthropic 测试渠道。
func anthropicResolvedChannel(
	baseURL string,
	credential string,
) provider.ResolvedChannel {
	// 1. 测试直接构造已经通过领域服务校验的内部渠道。
	return provider.ResolvedChannel{
		Channel: provider.Channel{
			ID:       "00112233445566778899aabbccddeeff",
			Provider: provider.KindAnthropic,
			BaseURL:  baseURL,
			Status:   provider.StatusActive,
		},
		Credential: credential,
	}
}
