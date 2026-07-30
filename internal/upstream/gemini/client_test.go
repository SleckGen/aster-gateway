package gemini

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aster-gateway/internal/modelapi"
	"aster-gateway/internal/provider"
)

// clientTestTimeoutError 是非流式请求错误分类测试使用的固定网络超时。
type clientTestTimeoutError struct{}

// Error 返回不包含请求数据的固定测试文本。
func (clientTestTimeoutError) Error() string {
	// 1. 固定文本允许验证公开错误不会拼接底层错误内容。
	return "test network timeout"
}

// Timeout 声明该测试错误满足 net.Error 超时语义。
func (clientTestTimeoutError) Timeout() bool {
	// 1. 返回 true 使客户端走统一超时分类。
	return true
}

// Temporary 保持与传统 net.Error 实现兼容。
func (clientTestTimeoutError) Temporary() bool {
	// 1. 临时性不参与客户端分类。
	return true
}

// clientTestDoerFunc 允许测试以函数注入单次 HTTP 执行行为。
type clientTestDoerFunc func(*http.Request) (*http.Response, error)

// Do 实现 geminiHTTPDoer。
func (function clientTestDoerFunc) Do(request *http.Request) (*http.Response, error) {
	// 1. 原样委托测试函数，保留请求 Context。
	return function(request)
}

// clientTestReaderFunc 允许测试控制成功或错误响应正文的读取结果。
type clientTestReaderFunc func([]byte) (int, error)

// Read 实现 io.Reader 并原样委托测试函数。
func (function clientTestReaderFunc) Read(buffer []byte) (int, error) {
	// 1. 测试函数决定是否阻塞、取消或返回固定读取错误。
	return function(buffer)
}

// TestClientCreateChatCompletion 验证非流式端点、请求头、正文与响应转换。
func TestClientCreateChatCompletion(t *testing.T) {
	// 1. 服务端检查所有固定协议字段，并返回一份合法 Gemini 响应。
	const credential = "test-gemini-api-key"
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(
		writer http.ResponseWriter,
		request *http.Request,
	) {
		calls.Add(1)
		if request.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", request.Method)
		}
		wantPath := "/v1beta/models/gemini-2.5-flash:generateContent"
		if request.URL.Path != wantPath || request.URL.RawQuery != "" {
			t.Errorf("URL = %s, want path %s without query", request.URL.String(), wantPath)
		}
		if request.Header.Get("x-goog-api-key") != credential ||
			request.Header.Get("Content-Type") != "application/json" ||
			request.Header.Get("Accept") != "application/json" ||
			request.Header.Get("User-Agent") != "aster-gateway/client-test" {
			t.Errorf("unexpected protocol headers: %+v", request.Header)
		}
		if request.Header.Get("Cookie") != "" {
			t.Errorf("Cookie header leaked into upstream request")
		}
		body, err := io.ReadAll(request.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			return
		}
		if strings.Contains(string(body), credential) ||
			strings.Contains(string(body), `"model"`) ||
			strings.Contains(string(body), `"stream"`) ||
			!strings.Contains(string(body), `"contents"`) {
			t.Errorf("unexpected request body: %s", body)
		}

		writer.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = io.WriteString(writer, clientTestSuccessResponse())
	}))
	t.Cleanup(server.Close)

	// 2. 调用方 Cookie Jar 和重定向策略必须保留在原客户端中但不进入克隆客户端。
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookiejar.New() error = %v", err)
	}
	serverURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("url.Parse() error = %v", err)
	}
	jar.SetCookies(serverURL, []*http.Cookie{{
		Name:  "session",
		Value: "must-not-be-sent",
	}})
	httpClient := server.Client()
	httpClient.Jar = jar
	originalRedirect := func(_ *http.Request, _ []*http.Request) error {
		return nil
	}
	httpClient.CheckRedirect = originalRedirect
	client, err := NewClientWithOptions(ClientOptions{
		HTTPClient: httpClient,
		UserAgent:  "aster-gateway/client-test",
		Now: func() time.Time {
			return time.Unix(9, 0)
		},
	})
	if err != nil {
		t.Fatalf("NewClientWithOptions() error = %v", err)
	}
	if httpClient.Jar != jar || httpClient.CheckRedirect == nil {
		t.Fatalf("constructor mutated caller-owned HTTP client")
	}

	// 3. 公开入口仅发送一次，并返回固定时钟下的 OpenAI 兼容正文。
	response, err := client.CreateChatCompletion(
		context.Background(),
		clientTestResolvedChannel(server.URL+"/v1beta", credential),
		clientTestChatRequest(false),
	)
	if err != nil {
		t.Fatalf("CreateChatCompletion() error = %v", err)
	}
	want := `{"id":"resp_client","object":"chat.completion","created":9,"model":"gemini-2.5-flash","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`
	if string(response) != want {
		t.Fatalf("response = %s, want %s", response, want)
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1", calls.Load())
	}
}

// TestClientClassifiesSafeUpstreamErrors 验证 HTTP 与 Google RPC 状态分类及诊断脱敏。
func TestClientClassifiesSafeUpstreamErrors(t *testing.T) {
	// 1. cases 覆盖设计中所有稳定错误类别及 RPC 状态覆盖。
	cases := []struct {
		// name 是子测试名称。
		name string
		// statusCode 是服务端返回的 HTTP 状态码。
		statusCode int
		// rpcStatus 是错误正文中的 Google RPC 状态。
		rpcStatus string
		// wantKind 是期望的稳定错误分类。
		wantKind error
	}{
		{name: "invalid request", statusCode: http.StatusBadRequest, rpcStatus: "INVALID_ARGUMENT", wantKind: ErrInvalidRequest},
		{name: "authentication", statusCode: http.StatusUnauthorized, rpcStatus: "UNAUTHENTICATED", wantKind: ErrAuthentication},
		{name: "permission", statusCode: http.StatusForbidden, rpcStatus: "PERMISSION_DENIED", wantKind: ErrAuthentication},
		{name: "timeout", statusCode: http.StatusGatewayTimeout, rpcStatus: "DEADLINE_EXCEEDED", wantKind: ErrTimeout},
		{name: "rate limited", statusCode: http.StatusTooManyRequests, rpcStatus: "RESOURCE_EXHAUSTED", wantKind: ErrRateLimited},
		{name: "unavailable", statusCode: http.StatusServiceUnavailable, rpcStatus: "UNAVAILABLE", wantKind: ErrUnavailable},
		{name: "RPC overrides HTTP", statusCode: http.StatusBadRequest, rpcStatus: "UNAUTHENTICATED", wantKind: ErrAuthentication},
	}

	// 2. 每个状态只执行一次请求，并确保敏感 message 与 API Key 不进入错误。
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			const (
				credential    = "test-sensitive-api-key"
				secretMessage = "private upstream explanation"
			)
			var calls atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(
				writer http.ResponseWriter,
				request *http.Request,
			) {
				calls.Add(1)
				if strings.Contains(request.URL.String(), credential) {
					t.Errorf("credential leaked into URL")
				}
				writer.Header().Set("Content-Type", "application/json")
				writer.Header().Set("x-goog-request-id", "request_ID-123")
				writer.WriteHeader(test.statusCode)
				_, _ = io.WriteString(
					writer,
					`{"error":{"code":`+
						strconv.Itoa(test.statusCode)+
						`,"message":"`+secretMessage+
						`","status":"`+test.rpcStatus+`"}}`,
				)
			}))
			t.Cleanup(server.Close)
			client, err := NewClient(server.Client(), "aster-gateway/client-test")
			if err != nil {
				t.Fatalf("NewClient() error = %v", err)
			}

			response, err := client.CreateChatCompletion(
				context.Background(),
				clientTestResolvedChannel(server.URL, credential),
				clientTestChatRequest(false),
			)
			if response != nil || !errors.Is(err, test.wantKind) {
				t.Fatalf("result = %s, %v, want nil %v", response, err, test.wantKind)
			}
			if strings.Contains(err.Error(), credential) ||
				strings.Contains(err.Error(), secretMessage) {
				t.Fatalf("error leaked sensitive value: %v", err)
			}
			var upstreamErr *Error
			if !errors.As(err, &upstreamErr) {
				t.Fatalf("error type = %T, want *Error", err)
			}
			if upstreamErr.StatusCode != test.statusCode ||
				upstreamErr.RequestID != "request_ID-123" {
				t.Fatalf("safe diagnostics = %+v", upstreamErr)
			}
			if calls.Load() != 1 {
				t.Fatalf("upstream calls = %d, want 1", calls.Load())
			}
		})
	}
}

// TestClientRejectsUnsafeAndOversizedResponses 验证响应类型、结构、大小与诊断白名单。
func TestClientRejectsUnsafeAndOversizedResponses(t *testing.T) {
	// 1. cases 为每种响应故障提供独立处理器和期望分类。
	cases := []struct {
		// name 是子测试名称。
		name string
		// handler 生成单次上游响应。
		handler http.HandlerFunc
		// wantKind 是期望错误分类。
		wantKind error
	}{
		{
			name: "wrong media type",
			handler: func(writer http.ResponseWriter, _ *http.Request) {
				writer.Header().Set("Content-Type", "text/plain")
				_, _ = io.WriteString(writer, clientTestSuccessResponse())
			},
			wantKind: ErrInvalidResponse,
		},
		{
			name: "invalid success JSON",
			handler: func(writer http.ResponseWriter, _ *http.Request) {
				writer.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(writer, `{"responseId":"duplicate","responseId":"duplicate"}`)
			},
			wantKind: ErrInvalidResponse,
		},
		{
			name: "oversized success body",
			handler: func(writer http.ResponseWriter, _ *http.Request) {
				writer.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(
					writer,
					strings.Repeat("x", int(maxGenerateContentResponseBytes)+1),
				)
			},
			wantKind: ErrInvalidResponse,
		},
		{
			name: "oversized error body keeps status",
			handler: func(writer http.ResponseWriter, _ *http.Request) {
				writer.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(
					writer,
					strings.Repeat("sensitive", int(maxGeminiErrorResponseBytes/9)+2),
				)
			},
			wantKind: ErrAuthentication,
		},
		{
			name: "unsafe diagnostics are discarded",
			handler: func(writer http.ResponseWriter, _ *http.Request) {
				writer.Header().Set("x-goog-request-id", "unsafe/request")
				writer.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(
					writer,
					`{"error":{"message":"private","status":"INVALID/ARGUMENT"}}`,
				)
			},
			wantKind: ErrInvalidRequest,
		},
	}

	// 2. 每个非法响应均在一次调用后稳定失败且不返回部分正文。
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(
				writer http.ResponseWriter,
				request *http.Request,
			) {
				calls.Add(1)
				test.handler(writer, request)
			}))
			t.Cleanup(server.Close)
			client, err := NewClient(server.Client(), "aster-gateway/client-test")
			if err != nil {
				t.Fatalf("NewClient() error = %v", err)
			}
			response, err := client.CreateChatCompletion(
				context.Background(),
				clientTestResolvedChannel(server.URL, "test-api-key"),
				clientTestChatRequest(false),
			)
			if response != nil || !errors.Is(err, test.wantKind) {
				t.Fatalf("result = %s, %v, want nil %v", response, err, test.wantKind)
			}
			var upstreamErr *Error
			if test.name == "unsafe diagnostics are discarded" &&
				(!errors.As(err, &upstreamErr) ||
					upstreamErr.RequestID != "" ||
					upstreamErr.RPCStatus != "") {
				t.Fatalf("unsafe diagnostics were retained: %+v", upstreamErr)
			}
			if calls.Load() != 1 {
				t.Fatalf("upstream calls = %d, want 1", calls.Load())
			}
		})
	}
}

// TestClientRejectsRedirects 验证 307 和 308 不会转发 API Key。
func TestClientRejectsRedirects(t *testing.T) {
	// 1. 两种保留 POST 的重定向都必须停留在首次响应。
	for _, statusCode := range []int{
		http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect,
	} {
		t.Run(http.StatusText(statusCode), func(t *testing.T) {
			var sourceCalls atomic.Int32
			var targetCalls atomic.Int32
			var server *httptest.Server
			server = httptest.NewTLSServer(http.HandlerFunc(func(
				writer http.ResponseWriter,
				request *http.Request,
			) {
				if request.URL.Path == "/target" {
					targetCalls.Add(1)
					writer.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(writer, clientTestSuccessResponse())
					return
				}
				sourceCalls.Add(1)
				http.Redirect(writer, request, server.URL+"/target", statusCode)
			}))
			t.Cleanup(server.Close)
			httpClient := server.Client()
			httpClient.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
				return nil
			}
			client, err := NewClient(httpClient, "aster-gateway/client-test")
			if err != nil {
				t.Fatalf("NewClient() error = %v", err)
			}

			// 2. 构造器覆盖调用方跟随策略，目标路径始终保持零调用。
			response, err := client.CreateChatCompletion(
				context.Background(),
				clientTestResolvedChannel(server.URL, "redirect-test-api-key"),
				clientTestChatRequest(false),
			)
			if response != nil || !errors.Is(err, ErrInvalidResponse) {
				t.Fatalf("result = %s, %v, want nil ErrInvalidResponse", response, err)
			}
			if sourceCalls.Load() != 1 || targetCalls.Load() != 0 {
				t.Fatalf(
					"redirect calls = source %d, target %d",
					sourceCalls.Load(),
					targetCalls.Load(),
				)
			}
		})
	}
}

// TestClientClassifiesTransportFailuresWithoutRetry 验证 nil 响应、超时与取消均不重试。
func TestClientClassifiesTransportFailuresWithoutRetry(t *testing.T) {
	// 1. cases 通过最小执行器构造各类传输结果。
	cases := []struct {
		// name 是子测试名称。
		name string
		// prepare 返回请求上下文与执行器错误。
		prepare func() (context.Context, error)
		// nilResponse 表示执行器返回 nil 响应且无错误。
		nilResponse bool
		// wantKind 是期望错误分类。
		wantKind error
	}{
		{
			name: "nil response",
			prepare: func() (context.Context, error) {
				return context.Background(), nil
			},
			nilResponse: true,
			wantKind:    ErrInvalidResponse,
		},
		{
			name: "network timeout",
			prepare: func() (context.Context, error) {
				return context.Background(), clientTestTimeoutError{}
			},
			wantKind: ErrTimeout,
		},
		{
			name: "caller cancellation",
			prepare: func() (context.Context, error) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx, context.Canceled
			},
			wantKind: context.Canceled,
		},
	}

	// 2. 每个执行器只允许被调用一次。
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			ctx, transportErr := test.prepare()
			var calls atomic.Int32
			doer := clientTestDoerFunc(func(*http.Request) (*http.Response, error) {
				calls.Add(1)
				if test.nilResponse {
					return nil, nil
				}
				return nil, transportErr
			})
			client, err := newClientWithDoer(
				doer,
				"aster-gateway/client-test",
				time.Now,
			)
			if err != nil {
				t.Fatalf("newClientWithDoer() error = %v", err)
			}
			response, err := client.CreateChatCompletion(
				ctx,
				clientTestResolvedChannel(
					"https://generativelanguage.googleapis.com/v1beta",
					"test-api-key",
				),
				clientTestChatRequest(false),
			)
			if response != nil || !errors.Is(err, test.wantKind) {
				t.Fatalf("result = %s, %v, want nil %v", response, err, test.wantKind)
			}
			if calls.Load() != 1 {
				t.Fatalf("transport calls = %d, want 1", calls.Load())
			}
		})
	}
}

// TestClientPropagatesCancellationWhileReadingBody 验证响应头后的取消不会被改写。
func TestClientPropagatesCancellationWhileReadingBody(t *testing.T) {
	// 1. 成功与错误状态都使用等待请求取消后才返回的正文读取器。
	for _, statusCode := range []int{http.StatusOK, http.StatusBadRequest} {
		t.Run(http.StatusText(statusCode), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			var calls atomic.Int32
			doer := clientTestDoerFunc(func(request *http.Request) (*http.Response, error) {
				calls.Add(1)
				cancel()
				body := io.NopCloser(clientTestReaderFunc(func([]byte) (int, error) {
					return 0, request.Context().Err()
				}))
				return &http.Response{
					StatusCode: statusCode,
					Header: http.Header{
						"Content-Type": []string{"application/json"},
					},
					Body: body,
				}, nil
			})
			client, err := newClientWithDoer(
				doer,
				"aster-gateway/client-test",
				time.Now,
			)
			if err != nil {
				t.Fatalf("newClientWithDoer() error = %v", err)
			}

			// 2. 调用方取消原样返回，且仍然只有一次上游执行。
			response, err := client.CreateChatCompletion(
				ctx,
				clientTestResolvedChannel(
					"https://generativelanguage.googleapis.com/v1beta",
					"test-api-key",
				),
				clientTestChatRequest(false),
			)
			if response != nil || !errors.Is(err, context.Canceled) {
				t.Fatalf("result = %s, %v, want nil context.Canceled", response, err)
			}
			if calls.Load() != 1 {
				t.Fatalf("transport calls = %d, want 1", calls.Load())
			}
		})
	}
}

// TestClientRejectsInvalidLocalInput 验证非法构造参数、渠道和模型不会触发网络。
func TestClientRejectsInvalidLocalInput(t *testing.T) {
	// 1. 构造器拒绝 nil 客户端和不安全 User-Agent。
	if _, err := NewClient(nil, "aster-gateway/client-test"); err == nil {
		t.Fatalf("NewClient(nil) error = nil")
	}
	if _, err := NewClient(&http.Client{}, "aster\nclient"); err == nil {
		t.Fatalf("NewClient(unsafe User-Agent) error = nil")
	}

	// 2. 公开转换入口在非法模型和流式模式下均不发送请求。
	var calls atomic.Int32
	doer := clientTestDoerFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, errors.New("unexpected transport call")
	})
	client, err := newClientWithDoer(doer, "aster-gateway/client-test", time.Now)
	if err != nil {
		t.Fatalf("newClientWithDoer() error = %v", err)
	}
	invalidRequests := []modelapi.ChatRequest{
		clientTestChatRequest(true),
		clientTestChatRequest(false),
	}
	invalidRequests[1].Model = "models/gemini-2.5-flash"
	for index, request := range invalidRequests {
		response, requestErr := client.CreateChatCompletion(
			context.Background(),
			clientTestResolvedChannel(
				"https://generativelanguage.googleapis.com/v1beta",
				"test-api-key",
			),
			request,
		)
		if response != nil || requestErr == nil {
			t.Errorf("case %d = %s, %v, want local error", index, response, requestErr)
		}
	}

	// 3. 原生发送边界再次拒绝错误渠道类型、禁用状态和无效凭据。
	nativeRequest, err := ConvertChatRequest(clientTestChatRequest(false))
	if err != nil {
		t.Fatalf("ConvertChatRequest() error = %v", err)
	}
	channels := []provider.ResolvedChannel{
		clientTestResolvedChannel(
			"https://generativelanguage.googleapis.com/v1beta",
			"test-api-key",
		),
		clientTestResolvedChannel(
			"https://generativelanguage.googleapis.com/v1beta",
			"bad\nkey",
		),
	}
	channels[0].Channel.Provider = provider.KindOpenAI
	for index, channel := range channels {
		response, requestErr := client.createGenerateContent(
			context.Background(),
			channel,
			nativeRequest,
		)
		if response != nil || requestErr == nil {
			t.Errorf("channel case %d = %s, %v, want local error", index, response, requestErr)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("invalid local input sent %d transport calls", calls.Load())
	}
}

// TestGeminiGenerateContentEndpoint 验证模型路径白名单和固定流查询参数。
func TestGeminiGenerateContentEndpoint(t *testing.T) {
	// 1. 普通与流式合法地址均保留版本根路径。
	nonStream, err := geminiGenerateContentEndpoint(
		"https://generativelanguage.googleapis.com/v1beta/",
		"gemini-2.5_flash",
		false,
	)
	if err != nil ||
		nonStream != "https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5_flash:generateContent" {
		t.Fatalf("non-stream endpoint = %q, %v", nonStream, err)
	}
	stream, err := geminiGenerateContentEndpoint(
		"https://generativelanguage.googleapis.com/v1beta",
		"gemini-2.5_flash",
		true,
	)
	if err != nil ||
		stream != "https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5_flash:streamGenerateContent?alt=sse" {
		t.Fatalf("stream endpoint = %q, %v", stream, err)
	}

	// 2. 路径分隔符、查询注入、非 ASCII、超长标识和不安全根地址全部拒绝。
	invalidCases := []struct {
		// baseURL 是待验证的版本根地址。
		baseURL string
		// model 是待验证的模型标识。
		model string
	}{
		{baseURL: "http://generativelanguage.googleapis.com/v1beta", model: "gemini-2.5-flash"},
		{baseURL: "https://user@example.com/v1beta", model: "gemini-2.5-flash"},
		{baseURL: "https://example.com/v1beta?key=secret", model: "gemini-2.5-flash"},
		{baseURL: "https://example.com/v1beta#fragment", model: "gemini-2.5-flash"},
		{baseURL: "https://example.com/v1beta", model: "models/gemini-2.5-flash"},
		{baseURL: "https://example.com/v1beta", model: "gemini?key=secret"},
		{baseURL: "https://example.com/v1beta", model: "模型"},
		{baseURL: "https://example.com/v1beta", model: strings.Repeat("a", 129)},
	}
	for index, test := range invalidCases {
		if endpoint, endpointErr := geminiGenerateContentEndpoint(
			test.baseURL,
			test.model,
			false,
		); endpointErr == nil || endpoint != "" {
			t.Errorf("invalid case %d = %q, %v, want empty error", index, endpoint, endpointErr)
		}
	}
}

// TestNewGeminiStreamingHTTPClientAvoidsBodyTimeout 验证生产流式传输不会继承普通请求总时限。
func TestNewGeminiStreamingHTTPClientAvoidsBodyTimeout(t *testing.T) {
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

	// 2. 流式客户端不携带 Cookie，并继续拒绝任何重定向。
	if httpClient.Jar != nil {
		t.Fatal("Jar must be nil")
	}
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

// clientTestChatRequest 返回客户端测试使用的最小合法规范化请求。
func clientTestChatRequest(stream bool) modelapi.ChatRequest {
	// 1. 每次返回独立切片，流式请求同步启用最终用量块。
	return modelapi.ChatRequest{
		Model:        "gemini-2.5-flash",
		MaxTokens:    32,
		Stream:       stream,
		IncludeUsage: stream,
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

// clientTestResolvedChannel 构造启用的 Gemini 测试渠道。
func clientTestResolvedChannel(baseURL string, credential string) provider.ResolvedChannel {
	// 1. 测试直接构造已经完成领域校验的内部渠道。
	return provider.ResolvedChannel{
		Channel: provider.Channel{
			ID:       "00112233445566778899aabbccddeeff",
			Provider: provider.KindGemini,
			BaseURL:  baseURL,
			Status:   provider.StatusActive,
		},
		Credential: credential,
	}
}

// clientTestSuccessResponse 返回合法非流式 Gemini 响应。
func clientTestSuccessResponse() string {
	// 1. 固定响应覆盖文本、终止原因和完整用量。
	return `{"candidates":[{"content":{"parts":[{"text":"hello"}],"role":"model"},"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":1,"totalTokenCount":3},"modelVersion":"gemini-2.5-flash","responseId":"resp_client"}`
}
