package openai

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aster-gateway/internal/provider"
)

// TestListModelsSendsOfficialRequestAndNormalizesResponse 验证官方请求契约和模型规范化。
func TestListModelsSendsOfficialRequestAndNormalizesResponse(t *testing.T) {
	// Arrange：启动只接受正确方法、路径和请求头的模拟上游。
	credential := "test-openai-api-key"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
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
		{status: http.StatusInternalServerError, kind: ErrUnavailable},
		{status: http.StatusBadRequest, kind: ErrInvalidResponse},
	}
	// 逐项执行模拟请求。
	for _, test := range tests {
		t.Run(http.StatusText(test.status), func(t *testing.T) {
			secretMessage := "sensitive upstream body detail"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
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
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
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
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(50 * time.Millisecond)
		_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(NewHTTPClient(10*time.Millisecond), "aster-gateway/test")
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	// Act / Assert：超时不暴露底层 URL 或请求头。
	_, err = client.ListModels(context.Background(), resolvedChannel(server.URL, "test-openai-api-key"))
	if !errors.Is(err, ErrTimeout) || strings.Contains(err.Error(), server.URL) {
		t.Fatalf("ListModels() error = %v", err)
	}
}

// TestHTTPClientRejectsRedirectWithoutForwardingAuthorization 验证生产重定向策略。
func TestHTTPClientRejectsRedirectWithoutForwardingAuthorization(t *testing.T) {
	// Arrange：目标服务记录是否收到任何请求或 Authorization。
	var targetCalls atomic.Int32
	var targetAuthorization atomic.Value
	target := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		targetCalls.Add(1)
		targetAuthorization.Store(r.Header.Get("Authorization"))
	}))
	t.Cleanup(target.Close)
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	t.Cleanup(source.Close)
	client, err := NewClient(NewHTTPClient(time.Second), "aster-gateway/test")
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
	// 测试绕过 Day 05 HTTPS 创建校验，以便使用本地 httptest 服务。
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
