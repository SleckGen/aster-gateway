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
	"time"

	"aster-gateway/internal/provider"
)

// doerFunc 允许测试以内联函数构造最小 HTTPDoer。
type doerFunc func(*http.Request) (*http.Response, error)

// Do 调用测试注入的请求函数。
func (f doerFunc) Do(request *http.Request) (*http.Response, error) {
	// 直接转发参数，便于测试观察是否发生网络发送。
	return f(request)
}

// failingReadCloser 模拟收到响应头后正文连接读取失败。
type failingReadCloser struct{}

// Read 始终返回传输读取错误。
func (failingReadCloser) Read([]byte) (int, error) {
	// 固定错误用于验证分类，不包含 URL 或凭据。
	return 0, errors.New("test response body read failed")
}

// Close 模拟成功关闭响应正文。
func (failingReadCloser) Close() error {
	// 测试读取器没有需要释放的资源。
	return nil
}

// cancelingSuccessReadCloser 在返回完整测试正文时同步取消父上下文。
type cancelingSuccessReadCloser struct {
	// cancel 终止当前测试请求上下文。
	cancel context.CancelFunc
	// body 是一次性返回的完整成功响应。
	body []byte
	// read 表示正文是否已经交付。
	read bool
}

// Read 返回一次完整正文并触发父上下文取消。
func (r *cancelingSuccessReadCloser) Read(destination []byte) (int, error) {
	// 1. 正文已经交付后报告标准 EOF。
	if r.read {
		return 0, io.EOF
	}
	// 2. 在成功读取边界取消父上下文，验证取消优先于后续 JSON 处理。
	r.read = true
	r.cancel()
	return copy(destination, r.body), nil
}

// Close 模拟成功关闭已经取消的响应正文。
func (*cancelingSuccessReadCloser) Close() error {
	// 测试正文没有额外资源需要释放。
	return nil
}

// TestListModelsSendsOfficialRequestAndNormalizesResponse 验证官方请求契约和模型规范化。
func TestListModelsSendsOfficialRequestAndNormalizesResponse(t *testing.T) {
	// Arrange：启动只接受正确方法、路径和请求头的模拟上游。
	credential := "test-openai-api-key"
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/models" || r.URL.RawQuery != "" {
			t.Errorf("request = %s %s", r.Method, r.URL.String())
		}
		if r.Header.Get("Authorization") != "Bearer "+credential ||
			r.Header.Get("Accept") != "application/json" ||
			r.Header.Get("User-Agent") != "aster-gateway/test" {
			t.Errorf("unexpected headers: %+v", r.Header)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"object":"list",
			"future_field":"ignored",
			"data":[
				{"id":"model-z","object":"model","created":2,"owned_by":"openai","future":true},
				{"id":"model-a","object":"model","created":1,"owned_by":"openai"},
				{"id":"model-z","object":"model","created":2,"owned_by":"openai"}
			]
		}`))
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(server.Client(), "aster-gateway/test")
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	// Act：发现模型。
	models, err := client.ListModels(context.Background(), resolvedChannel(server.URL+"/v1", credential))

	// Assert：未知字段被忽略、重复项被删除并按 ID 排序。
	if err != nil {
		t.Fatalf("ListModels() error = %v", err)
	}
	if len(models) != 2 || models[0].ID != "model-a" || models[1].ID != "model-z" {
		t.Fatalf("models = %+v", models)
	}
}

// TestListModelsAcceptsEmptyList 验证官方空模型数组是合法结果。
func TestListModelsAcceptsEmptyList(t *testing.T) {
	// Arrange：返回合法空列表。
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(server.Client(), "aster-gateway/test")
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	// Act / Assert：结果必须是可编码为空数组的非 nil 切片。
	models, err := client.ListModels(context.Background(), resolvedChannel(server.URL, "test-openai-api-key"))
	if err != nil || models == nil || len(models) != 0 {
		t.Fatalf("ListModels() = %#v, %v", models, err)
	}
}

// TestListModelsClassifiesUpstreamErrorsWithoutLeakingBody 验证上游状态分类和错误脱敏。
func TestListModelsClassifiesUpstreamErrorsWithoutLeakingBody(t *testing.T) {
	// tests 描述上游状态与期望稳定分类。
	tests := []struct {
		// status 是模拟上游 HTTP 状态码。
		status int
		// kind 是期望 errors.Is 匹配的分类。
		kind error
	}{
		{status: http.StatusUnauthorized, kind: ErrAuthentication},
		{status: http.StatusForbidden, kind: ErrAuthentication},
		{status: http.StatusTooManyRequests, kind: ErrRateLimited},
		{status: http.StatusRequestTimeout, kind: ErrTimeout},
		{status: http.StatusGatewayTimeout, kind: ErrTimeout},
		{status: http.StatusInternalServerError, kind: ErrUnavailable},
		{status: http.StatusBadRequest, kind: ErrInvalidResponse},
	}
	// 逐项执行模拟请求。
	for _, test := range tests {
		t.Run(http.StatusText(test.status), func(t *testing.T) {
			secretMessage := "sensitive upstream body detail"
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("x-request-id", "req_test-123")
				w.WriteHeader(test.status)
				_, _ = w.Write([]byte(`{"error":{"message":"` + secretMessage + `","type":"invalid_request_error","code":"invalid_api_key"}}`))
			}))
			t.Cleanup(server.Close)
			client, err := NewClient(server.Client(), "aster-gateway/test")
			if err != nil {
				t.Fatalf("NewClient() error = %v", err)
			}

			// Act：执行必然失败的模型发现。
			_, err = client.ListModels(context.Background(), resolvedChannel(server.URL, "test-openai-api-key"))

			// Assert：分类和安全诊断存在，但正文消息不进入错误。
			if !errors.Is(err, test.kind) {
				t.Fatalf("ListModels() error = %v, want %v", err, test.kind)
			}
			if strings.Contains(err.Error(), secretMessage) || strings.Contains(err.Error(), "test-openai-api-key") {
				t.Fatalf("error leaked sensitive value: %v", err)
			}
			var upstreamErr *Error
			if !errors.As(err, &upstreamErr) ||
				upstreamErr.RequestID != "req_test-123" ||
				upstreamErr.Type != "invalid_request_error" ||
				upstreamErr.Code != "invalid_api_key" {
				t.Fatalf("safe diagnostics = %+v", upstreamErr)
			}
		})
	}
}

// TestListModelsPreservesParentCancellation 验证发送和成功正文阶段不会把调用方取消误报为渠道故障。
func TestListModelsPreservesParentCancellation(t *testing.T) {
	// tests 分别覆盖 Do 返回错误、Do 返回响应和成功正文读取三个取消边界。
	tests := []struct {
		// name 是子测试名称。
		name string
		// do 构造会主动取消父上下文的测试响应。
		do func(context.CancelFunc) doerFunc
	}{
		{
			name: "during request execution",
			do: func(cancel context.CancelFunc) doerFunc {
				return func(*http.Request) (*http.Response, error) {
					cancel()
					return nil, errors.New("test transport failure after cancellation")
				}
			},
		},
		{
			name: "after response headers",
			do: func(cancel context.CancelFunc) doerFunc {
				return func(*http.Request) (*http.Response, error) {
					cancel()
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body: io.NopCloser(strings.NewReader(
							`{"object":"list","data":[]}`,
						)),
					}, nil
				}
			},
		},
		{
			name: "during successful body read",
			do: func(cancel context.CancelFunc) doerFunc {
				return func(*http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body: &cancelingSuccessReadCloser{
							cancel: cancel,
							body:   []byte(`{"object":"list","data":[]}`),
						},
					}, nil
				}
			},
		},
	}

	// 逐个边界调用真实模型发现入口并匹配原始取消语义。
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			client, err := NewClient(test.do(cancel), "aster-gateway/test")
			if err != nil {
				t.Fatalf("NewClient() error = %v", err)
			}
			_, err = client.ListModels(
				ctx,
				resolvedChannel(
					"https://api.openai.example/v1",
					"test-openai-api-key",
				),
			)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("ListModels() error = %v, want context.Canceled", err)
			}
		})
	}
}

// TestListModelsRejectsInvalidResponses 验证响应大小和 JSON 契约边界。
func TestListModelsRejectsInvalidResponses(t *testing.T) {
	// responses 列出每种不合法成功响应。
	responses := map[string]string{
		"wrong object":     `{"object":"page","data":[]}`,
		"missing data":     `{"object":"list"}`,
		"null data":        `{"object":"list","data":null}`,
		"invalid model":    `{"object":"list","data":[{"id":"","object":"model","created":0,"owned_by":"openai"}]}`,
		"wrong model type": `{"object":"list","data":[{"id":"model-a","object":"other","created":0,"owned_by":"openai"}]}`,
		"negative created": `{"object":"list","data":[{"id":"model-a","object":"model","created":-1,"owned_by":"openai"}]}`,
		"trailing JSON":    `{"object":"list","data":[]} {}`,
		"oversized":        strings.Repeat("x", maxResponseBytes+1),
	}
	// 逐项启动隔离的模拟服务。
	for name, response := range responses {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(response))
			}))
			t.Cleanup(server.Close)
			client, err := NewClient(server.Client(), "aster-gateway/test")
			if err != nil {
				t.Fatalf("NewClient() error = %v", err)
			}

			// Act / Assert：所有错误结构统一映射为无正文的无效响应。
			_, err = client.ListModels(context.Background(), resolvedChannel(server.URL, "test-openai-api-key"))
			if !errors.Is(err, ErrInvalidResponse) {
				t.Fatalf("ListModels() error = %v", err)
			}
		})
	}
}

// TestListModelsClassifiesTimeout 验证客户端总超时映射。
func TestListModelsClassifiesTimeout(t *testing.T) {
	// Arrange：模拟上游在客户端时限后才响应。
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(50 * time.Millisecond)
		_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
	}))
	t.Cleanup(server.Close)
	httpClient := NewHTTPClient(10 * time.Millisecond)
	httpClient.Transport = server.Client().Transport
	client, err := NewClient(httpClient, "aster-gateway/test")
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	// Act / Assert：超时不暴露底层 URL 或请求头。
	_, err = client.ListModels(context.Background(), resolvedChannel(server.URL, "test-openai-api-key"))
	if !errors.Is(err, ErrTimeout) || strings.Contains(err.Error(), server.URL) {
		t.Fatalf("ListModels() error = %v", err)
	}
}

// TestListModelsClassifiesResponseBodyTimeout 验证收到成功响应头后的正文超时映射。
func TestListModelsClassifiesResponseBodyTimeout(t *testing.T) {
	// Arrange：立即提交 200 响应头，随后让正文读取超过客户端总时限。
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		time.Sleep(100 * time.Millisecond)
		_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
	}))
	t.Cleanup(server.Close)
	httpClient := NewHTTPClient(10 * time.Millisecond)
	httpClient.Transport = server.Client().Transport
	client, err := NewClient(httpClient, "aster-gateway/test")
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	// Act：在响应正文尚未完成时触发客户端总超时。
	_, err = client.ListModels(context.Background(), resolvedChannel(server.URL, "test-openai-api-key"))

	// Assert：正文阶段超时仍映射为稳定超时分类。
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("ListModels() error = %v, want %v", err, ErrTimeout)
	}
}

// TestListModelsClassifiesResponseBodyReadFailure 验证正文连接失败映射为上游不可用。
func TestListModelsClassifiesResponseBodyReadFailure(t *testing.T) {
	// Arrange：注入已经收到 200 状态但正文读取失败的执行器。
	client, err := NewClient(doerFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       failingReadCloser{},
		}, nil
	}), "aster-gateway/test")
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	// Act：读取模拟上游正文。
	_, err = client.ListModels(
		context.Background(),
		resolvedChannel("https://api.openai.example/v1", "test-openai-api-key"),
	)

	// Assert：传输读取错误不能伪装成 JSON 契约错误。
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("ListModels() error = %v, want %v", err, ErrUnavailable)
	}
}

// TestListModelsRejectsUnsafeBaseURLBeforeSending 验证适配器的发送前 URL 防御边界。
func TestListModelsRejectsUnsafeBaseURLBeforeSending(t *testing.T) {
	// Arrange：任何请求发送都立即使测试失败。
	var calls atomic.Int32
	client, err := NewClient(doerFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, errors.New("unexpected request")
	}), "aster-gateway/test")
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	// Act / Assert：空查询标记和空主机名在设置 Authorization 前被拒绝。
	for _, baseURL := range []string{
		"http://api.openai.com/v1",
		"https://api.openai.com/v1?",
		"https://:443/v1",
	} {
		_, err := client.ListModels(
			context.Background(),
			resolvedChannel(baseURL, "test-openai-api-key"),
		)
		if !errors.Is(err, ErrInvalidResponse) {
			t.Fatalf("ListModels(%q) error = %v, want %v", baseURL, err, ErrInvalidResponse)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("unsafe base URL sent %d requests", calls.Load())
	}
}

// TestHTTPClientRejectsRedirectWithoutForwardingAuthorization 验证生产重定向策略。
func TestHTTPClientRejectsRedirectWithoutForwardingAuthorization(t *testing.T) {
	// Arrange：目标服务记录是否收到任何请求或 Authorization。
	var targetCalls atomic.Int32
	var targetAuthorization atomic.Value
	target := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		targetCalls.Add(1)
		targetAuthorization.Store(r.Header.Get("Authorization"))
	}))
	t.Cleanup(target.Close)
	source := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	t.Cleanup(source.Close)
	httpClient := NewHTTPClient(time.Second)
	httpClient.Transport = source.Client().Transport
	client, err := NewClient(httpClient, "aster-gateway/test")
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	// Act：模型端点返回跨服务重定向。
	_, err = client.ListModels(context.Background(), resolvedChannel(source.URL, "test-openai-api-key"))

	// Assert：302 被视为无效响应且目标服务完全未被访问。
	if !errors.Is(err, ErrInvalidResponse) || targetCalls.Load() != 0 {
		t.Fatalf("ListModels() error = %v, target calls = %d", err, targetCalls.Load())
	}
	if value := targetAuthorization.Load(); value != nil {
		t.Fatalf("redirect target received Authorization %q", value)
	}
}

// TestNewClientRejectsInvalidDependencies 验证客户端构造边界。
func TestNewClientRejectsInvalidDependencies(t *testing.T) {
	// Act / Assert：空执行器、空 User-Agent 和控制字符均被拒绝。
	if _, err := NewClient(nil, "aster-gateway/test"); err == nil {
		t.Fatal("NewClient(nil) error = nil")
	}
	for _, userAgent := range []string{"", "aster\n gateway"} {
		if _, err := NewClient(http.DefaultClient, userAgent); err == nil {
			t.Fatalf("NewClient(%q) error = nil", userAgent)
		}
	}
}

// resolvedChannel 构造适配器测试使用的启用 OpenAI 渠道。
func resolvedChannel(baseURL, credential string) provider.ResolvedChannel {
	// 测试直接构造已经通过领域校验的内部渠道。
	return provider.ResolvedChannel{
		Channel: provider.Channel{
			ID:       "00112233445566778899aabbccddeeff",
			Provider: provider.KindOpenAI,
			BaseURL:  baseURL,
			Status:   provider.StatusActive,
		},
		Credential: credential,
	}
}
