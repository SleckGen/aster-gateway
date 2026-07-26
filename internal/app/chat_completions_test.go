package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"aster-gateway/internal/provider"
	openaiupstream "aster-gateway/internal/upstream/openai"
)

// TestChatCompletionRelayAuthenticatesAndPreservesContract 验证完整非流式转发链路。
func TestChatCompletionRelayAuthenticatesAndPreservesContract(t *testing.T) {
	// Arrange：模拟 TLS 上游并准备敏感 canary。
	providerCredential := "test-provider-chat-secret"
	promptCanary := "prompt-canary-never-log"
	toolArgumentCanary := "tool-argument-canary-never-log"
	var calls atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
			t.Errorf("upstream request = %s %s", r.Method, r.URL.String())
		}
		if r.Header.Get("Authorization") != "Bearer "+providerCredential ||
			r.Header.Get("Content-Type") != "application/json" ||
			r.Header.Get("Accept") != "application/json" ||
			r.Header.Get("X-Unsafe-Client-Header") != "" ||
			r.Header.Get("Cookie") != "" {
			t.Errorf("unsafe upstream headers: %+v", r.Header)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read upstream body: %v", err)
		}
		for _, expected := range []string{
			promptCanary,
			toolArgumentCanary,
			`"future_big_integer":9007199254740993`,
		} {
			if !strings.Contains(string(body), expected) {
				t.Errorf("upstream request lost %q: %s", expected, body)
			}
		}
		_, _ = w.Write([]byte(`{
			"id":"chatcmpl-test",
			"object":"chat.completion",
			"created":1,
			"model":"gpt-test",
			"choices":[{
				"index":0,
				"message":{
					"role":"assistant",
					"content":null,
					"tool_calls":[{"id":"call-1","type":"function","function":{"name":"lookup","arguments":"{\"ok\":true}"}}]
				},
				"finish_reason":"tool_calls"
			}],
			"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3,"future_details":{"cached":1}}
		}`))
	}))
	t.Cleanup(upstream.Close)
	openAIClient, err := openaiupstream.NewClient(upstream.Client(), "aster-gateway/test")
	if err != nil {
		t.Fatalf("openai.NewClient() error = %v", err)
	}
	fixture := newAuthFixtureWithOpenAI(t, openAIClient)
	apiToken := createChatAPIToken(t, fixture)
	createChatChannel(t, fixture, "Chat primary", upstream.URL+"/v1", providerCredential)
	requestBody := fmt.Sprintf(`{
		"model":"gpt-test",
		"messages":[{"role":"user","content":%q}],
		"tools":[{"type":"function","function":{"name":"lookup","description":%q,"parameters":{"type":"object"}}}],
		"future_big_integer":9007199254740993
	}`, promptCanary, toolArgumentCanary)

	// Act：携带下游 API Token 和不会被转发的客户端头调用网关。
	recorder := chatRequest(fixture.handler, http.MethodPost, requestBody, apiToken, "application/json")

	// Assert：返回完整工具和 usage 扩展字段，且响应禁止缓存。
	if recorder.Code != http.StatusOK ||
		recorder.Header().Get("Cache-Control") != "no-store" ||
		recorder.Header().Get("Content-Type") != "application/json; charset=utf-8" ||
		!strings.Contains(recorder.Body.String(), `"tool_calls"`) ||
		!strings.Contains(recorder.Body.String(), `"future_details"`) ||
		calls.Load() != 1 {
		t.Fatalf("response = %d %s, calls = %d", recorder.Code, recorder.Body.String(), calls.Load())
	}

	// Assert：API Token 最近使用时间已更新。
	tokens, err := fixture.apiTokens.List(context.Background(), fixture.operator.ID)
	if err != nil || len(tokens) != 1 || tokens[0].LastUsedAt == nil {
		t.Fatalf("API tokens = %+v, %v", tokens, err)
	}

	// Assert：响应和日志不包含下游令牌、上游凭据或请求内容。
	for _, forbidden := range []string{
		apiToken,
		providerCredential,
		promptCanary,
		toolArgumentCanary,
	} {
		if strings.Contains(recorder.Body.String(), forbidden) || strings.Contains(fixture.logs.String(), forbidden) {
			t.Fatalf("sensitive value leaked: %q, logs=%s", forbidden, fixture.logs.String())
		}
	}
}

// TestChatCompletionRejectsInvalidRequestsBeforeUpstream 验证入口守卫不会产生上游调用。
func TestChatCompletionRejectsInvalidRequestsBeforeUpstream(t *testing.T) {
	// Arrange：上游只记录调用，所有测试请求都应在本地失败。
	var calls atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(upstream.Close)
	openAIClient, err := openaiupstream.NewClient(upstream.Client(), "aster-gateway/test")
	if err != nil {
		t.Fatalf("openai.NewClient() error = %v", err)
	}
	fixture := newAuthFixtureWithOpenAI(t, openAIClient)
	apiToken := createChatAPIToken(t, fixture)
	createChatChannel(t, fixture, "Chat primary", upstream.URL, "test-provider-chat-secret")

	// tests 描述方法、认证、媒体类型、协议和大小错误。
	tests := []struct {
		// name 是子测试名称。
		name string
		// method 是请求方法。
		method string
		// body 是请求正文。
		body string
		// token 是下游令牌。
		token string
		// contentType 是媒体类型。
		contentType string
		// status 是期望 HTTP 状态。
		status int
		// code 是期望公开错误码。
		code string
	}{
		{
			name: "method", method: http.MethodGet,
			body: "", token: apiToken, contentType: "application/json",
			status: http.StatusMethodNotAllowed, code: "method_not_allowed",
		},
		{
			name: "invalid token", method: http.MethodPost,
			body: `{"model":"m","messages":[{"role":"user"}]}`, token: "invalid", contentType: "application/json",
			status: http.StatusUnauthorized, code: "invalid_api_key",
		},
		{
			name: "content type", method: http.MethodPost,
			body: `{"model":"m","messages":[{"role":"user"}]}`, token: apiToken, contentType: "text/plain",
			status: http.StatusUnsupportedMediaType, code: "unsupported_media_type",
		},
		{
			name: "stream", method: http.MethodPost,
			body: `{"model":"m","messages":[{"role":"user"}],"stream":true}`, token: apiToken, contentType: "application/json; charset=utf-8",
			status: http.StatusBadRequest, code: "unsupported_value",
		},
		{
			name: "oversized", method: http.MethodPost,
			body:  strings.Repeat("x", int(openaiupstream.MaxChatCompletionRequestBytes)+1),
			token: apiToken, contentType: "application/json",
			status: http.StatusRequestEntityTooLarge, code: "request_too_large",
		},
	}

	// 逐项执行并验证固定错误形状和 no-store。
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			recorder := chatRequest(
				fixture.handler,
				test.method,
				test.body,
				test.token,
				test.contentType,
			)
			if recorder.Code != test.status ||
				recorder.Header().Get("Cache-Control") != "no-store" ||
				!strings.Contains(recorder.Body.String(), `"code":"`+test.code+`"`) {
				t.Fatalf("response = %d %s", recorder.Code, recorder.Body.String())
			}
			if test.status == http.StatusMethodNotAllowed &&
				recorder.Header().Get("Allow") != http.MethodPost {
				t.Fatalf("Allow = %q", recorder.Header().Get("Allow"))
			}
			if test.status == http.StatusUnauthorized &&
				recorder.Header().Get("WWW-Authenticate") != "Bearer" {
				t.Fatalf("WWW-Authenticate = %q", recorder.Header().Get("WWW-Authenticate"))
			}
		})
	}
	if calls.Load() != 0 {
		t.Fatalf("invalid requests reached upstream %d times", calls.Load())
	}
}

// TestChatCompletionRequiresSoleActiveChannel 验证无渠道和多渠道都不会隐式选择。
func TestChatCompletionRequiresSoleActiveChannel(t *testing.T) {
	// Arrange：准备有效 API Token 和只记录调用的客户端。
	var calls atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(upstream.Close)
	openAIClient, err := openaiupstream.NewClient(upstream.Client(), "aster-gateway/test")
	if err != nil {
		t.Fatalf("openai.NewClient() error = %v", err)
	}
	fixture := newAuthFixtureWithOpenAI(t, openAIClient)
	apiToken := createChatAPIToken(t, fixture)
	body := `{"model":"m","messages":[{"role":"user","content":"hello"}]}`

	// Act / Assert：没有启用渠道时返回 503。
	missing := chatRequest(fixture.handler, http.MethodPost, body, apiToken, "application/json")
	if missing.Code != http.StatusServiceUnavailable ||
		!strings.Contains(missing.Body.String(), `"code":"provider_unavailable"`) {
		t.Fatalf("missing response = %d %s", missing.Code, missing.Body.String())
	}

	// Act：创建两个启用渠道后再次请求。
	createChatChannel(t, fixture, "Chat primary", upstream.URL, "test-provider-chat-primary")
	createChatChannel(t, fixture, "Chat secondary", upstream.URL, "test-provider-chat-secondary")
	ambiguous := chatRequest(fixture.handler, http.MethodPost, body, apiToken, "application/json")

	// Assert：歧义同样返回 503，且两种情况均未调用上游。
	if ambiguous.Code != http.StatusServiceUnavailable ||
		!strings.Contains(ambiguous.Body.String(), `"code":"provider_unavailable"`) ||
		calls.Load() != 0 {
		t.Fatalf("ambiguous response = %d %s, calls = %d", ambiguous.Code, ambiguous.Body.String(), calls.Load())
	}
}

// TestChatCompletionRejectsRevokedTokenAndDisabledOwner 验证令牌状态在上游前重新确认。
func TestChatCompletionRejectsRevokedTokenAndDisabledOwner(t *testing.T) {
	// Arrange：准备不会被调用的 TLS 上游、唯一渠道和两个有效令牌。
	var calls atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(upstream.Close)
	openAIClient, err := openaiupstream.NewClient(upstream.Client(), "aster-gateway/test")
	if err != nil {
		t.Fatalf("openai.NewClient() error = %v", err)
	}
	fixture := newAuthFixtureWithOpenAI(t, openAIClient)
	revokedToken := createChatAPIToken(t, fixture)
	ownerToken := createChatAPIToken(t, fixture)
	createChatChannel(t, fixture, "Auth state chat", upstream.URL, "test-provider-chat-secret")
	body := `{"model":"m","messages":[{"role":"user","content":"hello"}]}`

	// Act / Assert：撤销后的令牌统一返回 401。
	revokedID := revokedToken[len("ag_") : len("ag_")+16]
	if err := fixture.apiTokens.Revoke(context.Background(), revokedID); err != nil {
		t.Fatalf("revoke API token: %v", err)
	}
	revoked := chatRequest(fixture.handler, http.MethodPost, body, revokedToken, "application/json")
	if revoked.Code != http.StatusUnauthorized ||
		!strings.Contains(revoked.Body.String(), `"code":"invalid_api_key"`) {
		t.Fatalf("revoked response = %d %s", revoked.Code, revoked.Body.String())
	}

	// Act / Assert：所属用户禁用后，之前签发的另一令牌立即失效。
	if _, err := fixture.service.SetUserStatus(
		context.Background(),
		fixture.operator.ID,
		"disabled",
	); err != nil {
		t.Fatalf("disable token owner: %v", err)
	}
	disabled := chatRequest(fixture.handler, http.MethodPost, body, ownerToken, "application/json")
	if disabled.Code != http.StatusUnauthorized ||
		!strings.Contains(disabled.Body.String(), `"code":"invalid_api_key"`) ||
		calls.Load() != 0 {
		t.Fatalf("disabled response = %d %s, calls = %d", disabled.Code, disabled.Body.String(), calls.Load())
	}
}

// TestChatCompletionAcceptsRequestAtSizeLimit 验证恰好达到请求上限的合法 JSON 可以转发。
func TestChatCompletionAcceptsRequestAtSizeLimit(t *testing.T) {
	// Arrange：构造固定开头和结尾，再用安全文本精确填满 16 MiB。
	prefix := `{"model":"m","messages":[{"role":"user","content":"`
	suffix := `"}]}`
	paddingBytes := int(openaiupstream.MaxChatCompletionRequestBytes) - len(prefix) - len(suffix)
	body := prefix + strings.Repeat("x", paddingBytes) + suffix
	if int64(len(body)) != openaiupstream.MaxChatCompletionRequestBytes {
		t.Fatalf("request size = %d", len(body))
	}

	// 上游读取完整请求并返回最小合法成功响应。
	var receivedBytes atomic.Int64
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received, err := io.Copy(io.Discard, r.Body)
		if err != nil {
			t.Errorf("read upstream body: %v", err)
		}
		receivedBytes.Store(received)
		_, _ = w.Write([]byte(`{
			"id":"chatcmpl-limit",
			"object":"chat.completion",
			"created":1,
			"model":"m",
			"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]
		}`))
	}))
	t.Cleanup(upstream.Close)
	openAIClient, err := openaiupstream.NewClient(upstream.Client(), "aster-gateway/test")
	if err != nil {
		t.Fatalf("openai.NewClient() error = %v", err)
	}
	fixture := newAuthFixtureWithOpenAI(t, openAIClient)
	apiToken := createChatAPIToken(t, fixture)
	createChatChannel(t, fixture, "Limit chat", upstream.URL, "test-provider-chat-secret")

	// Act：发送恰好达到硬上限的请求。
	recorder := chatRequest(fixture.handler, http.MethodPost, body, apiToken, "application/json")

	// Assert：请求成功且上游收到完全相同的字节数。
	if recorder.Code != http.StatusOK ||
		receivedBytes.Load() != openaiupstream.MaxChatCompletionRequestBytes {
		t.Fatalf("response = %d %s, received = %d", recorder.Code, recorder.Body.String(), receivedBytes.Load())
	}
}

// TestChatCompletionSanitizesUpstreamAuthenticationError 验证上游错误正文不会泄露。
func TestChatCompletionSanitizesUpstreamAuthenticationError(t *testing.T) {
	// Arrange：模拟把请求内容反射到诊断字段和正文的上游 401。
	providerCredential := "test-provider-rejected-secret"
	upstreamMessage := "sensitive account-specific upstream detail"
	diagnosticCanary := "prompt-canary-never-log"
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("x-request-id", diagnosticCanary)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"` + upstreamMessage + `","type":"` + diagnosticCanary + `","code":"` + diagnosticCanary + `"}}`))
	}))
	t.Cleanup(upstream.Close)
	openAIClient, err := openaiupstream.NewClient(upstream.Client(), "aster-gateway/test")
	if err != nil {
		t.Fatalf("openai.NewClient() error = %v", err)
	}
	fixture := newAuthFixtureWithOpenAI(t, openAIClient)
	apiToken := createChatAPIToken(t, fixture)
	createChatChannel(t, fixture, "Rejected chat", upstream.URL, providerCredential)

	// Act：执行会被上游拒绝的合法请求。
	recorder := chatRequest(
		fixture.handler,
		http.MethodPost,
		`{"model":"m","messages":[{"role":"user","content":"`+diagnosticCanary+`"}]}`,
		apiToken,
		"application/json",
	)

	// Assert：公开错误固定，任何上游可控诊断字段都不进入聊天日志。
	if recorder.Code != http.StatusBadGateway ||
		!strings.Contains(recorder.Body.String(), `"code":"provider_authentication_failed"`) {
		t.Fatalf("response = %d %s, logs=%s", recorder.Code, recorder.Body.String(), fixture.logs.String())
	}
	for _, forbidden := range []string{upstreamMessage, diagnosticCanary, providerCredential, apiToken} {
		if strings.Contains(recorder.Body.String(), forbidden) || strings.Contains(fixture.logs.String(), forbidden) {
			t.Fatalf("upstream error leaked %q", forbidden)
		}
	}
}

// TestChatCompletionErrorDoesNotReflectUnknownParam 验证错误参数只接受固定字段。
func TestChatCompletionErrorDoesNotReflectUnknownParam(t *testing.T) {
	// Act：直接尝试把调用方可控字段名写入公开错误。
	recorder := httptest.NewRecorder()
	writeChatCompletionError(
		recorder,
		http.StatusBadRequest,
		"invalid",
		"invalid_request_error",
		"private-canary",
		"invalid_request",
	)

	// Assert：完整错误结构存在，但未知参数编码为 null。
	expected := `{"error":{"message":"invalid","type":"invalid_request_error","param":null,"code":"invalid_request"}}`
	if strings.TrimSpace(recorder.Body.String()) != expected ||
		recorder.Header().Get("Content-Type") != "application/json; charset=utf-8" {
		t.Fatalf("response = %d %s, Content-Type=%q", recorder.Code, recorder.Body.String(), recorder.Header().Get("Content-Type"))
	}
}

// TestWriteChatCompletionUpstreamErrorMapsStatus 验证公共错误映射的关键状态。
func TestWriteChatCompletionUpstreamErrorMapsStatus(t *testing.T) {
	// tests 描述上游错误和公开状态、错误码。
	tests := []struct {
		// name 是子测试名称。
		name string
		// err 是安全上游分类。
		err error
		// status 是公开状态。
		status int
		// code 是公开错误码。
		code string
	}{
		{
			name: "rejected",
			err: &openaiupstream.Error{
				Kind:       openaiupstream.ErrInvalidResponse,
				StatusCode: http.StatusUnprocessableEntity,
			},
			status: http.StatusBadRequest,
			code:   "provider_rejected_request",
		},
		{
			name: "rate limited",
			err: &openaiupstream.Error{
				Kind:       openaiupstream.ErrRateLimited,
				StatusCode: http.StatusTooManyRequests,
			},
			status: http.StatusTooManyRequests,
			code:   "provider_rate_limited",
		},
		{
			name: "unsupported media type",
			err: &openaiupstream.Error{
				Kind:       openaiupstream.ErrInvalidResponse,
				StatusCode: http.StatusUnsupportedMediaType,
			},
			status: http.StatusBadRequest,
			code:   "provider_rejected_request",
		},
		{
			name:   "timeout",
			err:    &openaiupstream.Error{Kind: openaiupstream.ErrTimeout},
			status: http.StatusGatewayTimeout,
			code:   "provider_timeout",
		},
	}

	// 逐项调用错误写入器并解码 OpenAI 形状。
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			fixture := newAuthFixture(t)
			writeChatCompletionUpstreamError(
				recorder,
				fixtureLogger(fixture),
				test.err,
			)
			var envelope chatCompletionErrorEnvelope
			if err := json.NewDecoder(recorder.Body).Decode(&envelope); err != nil {
				t.Fatalf("decode error response: %v", err)
			}
			if recorder.Code != test.status || envelope.Error.Code != test.code {
				t.Fatalf("response = %d %+v", recorder.Code, envelope)
			}
		})
	}
}

// createChatAPIToken 为测试操作员创建一次性下游令牌。
func createChatAPIToken(t *testing.T, fixture authFixture) string {
	// 标记辅助函数并通过真实服务创建令牌。
	t.Helper()
	created, err := fixture.apiTokens.Create(
		context.Background(),
		fixture.operator.ID,
		"chat completion test",
		nil,
	)
	if err != nil {
		t.Fatalf("create API token: %v", err)
	}
	return created.Plaintext
}

// createChatChannel 创建一个启用且凭据加密的测试渠道。
func createChatChannel(
	t *testing.T,
	fixture authFixture,
	name string,
	baseURL string,
	credential string,
) provider.Channel {
	// 标记辅助函数并通过真实渠道服务执行校验、加密和持久化。
	t.Helper()
	channel, err := fixture.providerChannels.Create(context.Background(), provider.CreateInput{
		Name:       name,
		Provider:   provider.KindOpenAI,
		BaseURL:    baseURL,
		Credential: credential,
		Status:     provider.StatusActive,
	})
	if err != nil {
		t.Fatalf("create provider channel: %v", err)
	}
	return channel
}

// chatRequest 构造公共模型接口测试请求。
func chatRequest(
	handler http.Handler,
	method string,
	body string,
	token string,
	contentType string,
) *httptest.ResponseRecorder {
	// 1. 创建带原始正文的请求。
	request := httptest.NewRequest(method, "/v1/chat/completions", strings.NewReader(body))
	// 2. 只在提供值时设置认证和媒体类型，并添加禁止转发的客户端头。
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	request.Header.Set("X-Unsafe-Client-Header", "must-not-forward")
	request.Header.Set("Cookie", "must-not-forward=true")
	// 3. 执行完整应用处理器。
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

// fixtureLogger 从认证夹具构造写入相同缓冲区的测试日志器。
func fixtureLogger(fixture authFixture) *slog.Logger {
	// 该辅助函数只用于直接测试错误映射。
	return slog.New(slog.NewJSONHandler(fixture.logs, nil))
}
