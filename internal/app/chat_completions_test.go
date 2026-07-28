package app

import (
	"bufio"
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
	"time"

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
			name: "non-stream options", method: http.MethodPost,
			body: `{"model":"m","messages":[{"role":"user"}],"stream_options":{}}`, token: apiToken, contentType: "application/json; charset=utf-8",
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

// TestChatCompletionStreamsEventsImmediately 验证网关逐事件刷新且完整保留用量块。
func TestChatCompletionStreamsEventsImmediately(t *testing.T) {
	// Arrange：上游发送首块后等待测试许可，证明网关没有整段缓冲。
	providerCredential := "test-provider-stream-secret"
	promptCanary := "stream-prompt-never-log"
	continueStream := make(chan struct{})
	var calls atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+providerCredential ||
			r.Header.Get("Accept") != "text/event-stream" ||
			r.Header.Get("Accept-Encoding") != "identity" {
			t.Errorf("unexpected upstream headers: %+v", r.Header)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read upstream body: %v", err)
		}
		if !strings.Contains(string(body), promptCanary) ||
			!strings.Contains(string(body), `"include_usage":true`) {
			t.Errorf("upstream body = %s", body)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, chatStreamChunk("first"))
		w.(http.Flusher).Flush()
		select {
		case <-continueStream:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, chatStreamUsageChunk())
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		w.(http.Flusher).Flush()
	}))
	t.Cleanup(upstream.Close)
	openAIClient, err := openaiupstream.NewClient(upstream.Client(), "aster-gateway/test")
	if err != nil {
		t.Fatalf("openai.NewClient() error = %v", err)
	}
	fixture := newAuthFixtureWithOpenAI(t, openAIClient)
	apiToken := createChatAPIToken(t, fixture)
	createChatChannel(t, fixture, "Streaming chat", upstream.URL+"/v1", providerCredential)
	gateway := httptest.NewServer(fixture.handler)
	t.Cleanup(gateway.Close)
	requestContext, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(
		requestContext,
		http.MethodPost,
		gateway.URL+"/v1/chat/completions",
		strings.NewReader(`{
			"model":"m",
			"messages":[{"role":"user","content":"`+promptCanary+`"}],
			"stream":true,
			"stream_options":{"include_usage":true}
		}`),
	)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	request.Header.Set("Authorization", "Bearer "+apiToken)
	request.Header.Set("Content-Type", "application/json")

	// Act：在上游继续发送之前读取网关首事件。
	response, err := gateway.Client().Do(request)
	if err != nil {
		t.Fatalf("gateway request: %v", err)
	}
	defer response.Body.Close()
	reader := bufio.NewReader(response.Body)
	firstEvent, err := readChatStreamEvent(reader)
	if err != nil {
		t.Fatalf("read first SSE event: %v", err)
	}

	// Assert：首事件已刷新，随后才允许上游发送用量和终止事件。
	if response.StatusCode != http.StatusOK ||
		response.Header.Get("Content-Type") != "text/event-stream; charset=utf-8" ||
		response.Header.Get("Cache-Control") != "no-store" ||
		response.Header.Get("X-Accel-Buffering") != "no" ||
		!strings.Contains(firstEvent, `"content":"first"`) {
		t.Fatalf("response = %d %+v, first = %q", response.StatusCode, response.Header, firstEvent)
	}
	close(continueStream)
	remainder, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read remaining SSE events: %v", err)
	}
	completeBody := firstEvent + string(remainder)
	if !strings.Contains(completeBody, `"choices":[]`) ||
		!strings.Contains(completeBody, `"future_tokens":1`) ||
		strings.Count(completeBody, "data: [DONE]") != 1 ||
		calls.Load() != 1 {
		t.Fatalf("body = %q, calls = %d", completeBody, calls.Load())
	}
	// 日志必须排除下游令牌、渠道凭据、prompt 和模型输出。
	for _, forbidden := range []string{apiToken, providerCredential, promptCanary, "first"} {
		if strings.Contains(fixture.logs.String(), forbidden) {
			t.Fatalf("streaming log leaked %q: %s", forbidden, fixture.logs.String())
		}
	}
}

// TestChatCompletionStreamWriteDeadlineResetsBetweenEvents 验证事件间空闲不会继承已过期写时限。
func TestChatCompletionStreamWriteDeadlineResetsBetweenEvents(t *testing.T) {
	// Arrange：首事件前和每个后续事件之间都等待超过单次下游写时限。
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		time.Sleep(80 * time.Millisecond)
		_, _ = io.WriteString(w, chatStreamChunk("first-deadline"))
		w.(http.Flusher).Flush()
		time.Sleep(80 * time.Millisecond)
		_, _ = io.WriteString(w, chatStreamChunk("second-deadline"))
		w.(http.Flusher).Flush()
		time.Sleep(80 * time.Millisecond)
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		w.(http.Flusher).Flush()
	}))
	t.Cleanup(upstream.Close)
	openAIClient := newAppStreamTestClient(
		t,
		upstream.Client(),
		500*time.Millisecond,
		2*time.Second,
	)
	fixture := newAuthFixtureWithOpenAIAndWriteTimeout(
		t,
		openAIClient,
		30*time.Millisecond,
	)
	apiToken := createChatAPIToken(t, fixture)
	createChatChannel(t, fixture, "Write deadline chat", upstream.URL, "test-provider-stream-secret")

	// 生产服务器保留普通请求的绝对 WriteTimeout，聊天准备层必须在到期前将其清除。
	gateway := httptest.NewUnstartedServer(fixture.handler)
	gateway.Config.WriteTimeout = 30 * time.Millisecond
	gateway.Start()
	t.Cleanup(gateway.Close)
	requestContext, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	// Act：读取完整响应，跨越三个大于单次写时限的空闲周期。
	response := performChatStreamRequest(
		t,
		gateway,
		requestContext,
		apiToken,
		`{"model":"m","messages":[{"role":"user","content":"deadline"}],"stream":true}`,
	)
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)

	// Assert：每次快速实际写入均成功，最终终止标记没有被旧期限截断。
	if err != nil ||
		response.StatusCode != http.StatusOK ||
		!strings.Contains(string(body), `"content":"first-deadline"`) ||
		!strings.Contains(string(body), `"content":"second-deadline"`) ||
		strings.Count(string(body), "data: [DONE]") != 1 {
		t.Fatalf("status = %d, body = %q, error = %v", response.StatusCode, body, err)
	}
}

// TestChatCompletionClientCancellationCancelsUpstream 验证下游断开会传播到上游请求。
func TestChatCompletionClientCancellationCancelsUpstream(t *testing.T) {
	// Arrange：上游发送首事件后只等待其请求上下文结束。
	upstreamCanceled := make(chan struct{})
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, chatStreamChunk("cancel"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(upstreamCanceled)
	}))
	t.Cleanup(upstream.Close)
	openAIClient, err := openaiupstream.NewClient(upstream.Client(), "aster-gateway/test")
	if err != nil {
		t.Fatalf("openai.NewClient() error = %v", err)
	}
	fixture := newAuthFixtureWithOpenAI(t, openAIClient)
	apiToken := createChatAPIToken(t, fixture)
	createChatChannel(t, fixture, "Cancellation chat", upstream.URL, "test-provider-stream-secret")
	handlerDone := make(chan struct{})
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fixture.handler.ServeHTTP(w, r)
		close(handlerDone)
	}))
	t.Cleanup(gateway.Close)
	requestContext, cancelRequest := context.WithCancel(context.Background())
	request, err := http.NewRequestWithContext(
		requestContext,
		http.MethodPost,
		gateway.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"cancel"}],"stream":true}`),
	)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	request.Header.Set("Authorization", "Bearer "+apiToken)
	request.Header.Set("Content-Type", "application/json")
	response, err := gateway.Client().Do(request)
	if err != nil {
		t.Fatalf("gateway request: %v", err)
	}
	reader := bufio.NewReader(response.Body)
	if _, err := readChatStreamEvent(reader); err != nil {
		t.Fatalf("read first SSE event: %v", err)
	}

	// Act：读取首事件后主动取消并关闭下游响应。
	cancelRequest()
	_ = response.Body.Close()

	// Assert：上游和网关处理器都必须在限定时间内退出。
	waitForChatStreamSignal(t, upstreamCanceled, "upstream cancellation")
	waitForChatStreamSignal(t, handlerDone, "gateway handler completion")
	if strings.Contains(fixture.logs.String(), `"level":"WARN"`) ||
		strings.Contains(fixture.logs.String(), `"level":"ERROR"`) {
		t.Fatalf("client cancellation logged as failure: %s", fixture.logs.String())
	}
}

// TestChatCompletionStreamInvalidBeforeFirstEventRemainsJSON 验证首事件前协议错误不会提交 SSE。
func TestChatCompletionStreamInvalidBeforeFirstEventRemainsJSON(t *testing.T) {
	// tests 描述错误媒体类型和畸形首事件两类上游响应。
	tests := []struct {
		// name 是子测试名称。
		name string
		// contentType 是模拟上游成功响应的媒体类型。
		contentType string
		// body 是模拟上游正文。
		body string
		// canary 是任何响应和日志都不得包含的敏感文本。
		canary string
	}{
		{
			name:        "invalid content type",
			contentType: "application/json",
			body:        `{"private":"invalid-content-type-never-log"}`,
			canary:      "invalid-content-type-never-log",
		},
		{
			name:        "invalid first event",
			contentType: "text/event-stream",
			body:        "data: {\"private\":\"invalid-first-event-never-log\"}\n\n",
			canary:      "invalid-first-event-never-log",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// Arrange：每个子测试创建独立 TLS 上游和真实认证夹具。
			upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", test.contentType)
				_, _ = io.WriteString(w, test.body)
			}))
			t.Cleanup(upstream.Close)
			openAIClient, err := openaiupstream.NewClient(upstream.Client(), "aster-gateway/test")
			if err != nil {
				t.Fatalf("openai.NewClient() error = %v", err)
			}
			fixture := newAuthFixtureWithOpenAI(t, openAIClient)
			apiToken := createChatAPIToken(t, fixture)
			createChatChannel(t, fixture, "Invalid first event", upstream.URL, "test-provider-stream-secret")

			// Act：执行首事件前失败的合法流式请求。
			recorder := chatRequest(
				fixture.handler,
				http.MethodPost,
				`{"model":"m","messages":[{"role":"user","content":"invalid"}],"stream":true}`,
				apiToken,
				"application/json",
			)

			// Assert：固定 502 JSON 不包含上游正文，日志同样不包含 canary。
			if recorder.Code != http.StatusBadGateway ||
				recorder.Header().Get("Content-Type") != "application/json; charset=utf-8" ||
				!strings.Contains(recorder.Body.String(), `"code":"provider_invalid_response"`) ||
				strings.Contains(recorder.Body.String(), test.canary) ||
				strings.Contains(fixture.logs.String(), test.canary) {
				t.Fatalf(
					"response = %d %s, logs = %s",
					recorder.Code,
					recorder.Body.String(),
					fixture.logs.String(),
				)
			}
		})
	}
}

// TestChatCompletionStreamTimeoutBeforeFirstEventRemainsJSON 验证首事件前超时仍可返回 504。
func TestChatCompletionStreamTimeoutBeforeFirstEventRemainsJSON(t *testing.T) {
	// Arrange：上游提交 SSE 响应头后保持静默，等待网关取消。
	upstreamCanceled := make(chan struct{})
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(upstreamCanceled)
	}))
	t.Cleanup(upstream.Close)
	openAIClient := newAppStreamTestClient(t, upstream.Client(), 40*time.Millisecond, time.Second)
	fixture := newAuthFixtureWithOpenAI(t, openAIClient)
	apiToken := createChatAPIToken(t, fixture)
	createChatChannel(t, fixture, "First event timeout", upstream.URL, "test-provider-stream-secret")

	// Act：使用普通记录器等待处理器返回，因为响应尚未提交为 SSE。
	recorder := chatRequest(
		fixture.handler,
		http.MethodPost,
		`{"model":"m","messages":[{"role":"user","content":"timeout"}],"stream":true}`,
		apiToken,
		"application/json",
	)

	// Assert：返回 OpenAI 形状 504 JSON，且上游已经收到取消。
	if recorder.Code != http.StatusGatewayTimeout ||
		recorder.Header().Get("Content-Type") != "application/json; charset=utf-8" ||
		!strings.Contains(recorder.Body.String(), `"code":"provider_timeout"`) {
		t.Fatalf("response = %d %s", recorder.Code, recorder.Body.String())
	}
	waitForChatStreamSignal(t, upstreamCanceled, "upstream timeout cancellation")
}

// TestChatCompletionStreamTimeoutAfterFirstEventClosesSSE 验证提交后超时不会混入 JSON。
func TestChatCompletionStreamTimeoutAfterFirstEventClosesSSE(t *testing.T) {
	// Arrange：上游发送首块后保持静默，并在取消时通知测试。
	outputCanary := "stream-timeout-output-never-log"
	upstreamCanceled := make(chan struct{})
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, chatStreamChunk(outputCanary))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(upstreamCanceled)
	}))
	t.Cleanup(upstream.Close)
	openAIClient := newAppStreamTestClient(t, upstream.Client(), 40*time.Millisecond, time.Second)
	fixture := newAuthFixtureWithOpenAI(t, openAIClient)
	apiToken := createChatAPIToken(t, fixture)
	createChatChannel(t, fixture, "Committed timeout", upstream.URL, "test-provider-stream-secret")
	handlerDone := make(chan struct{})
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fixture.handler.ServeHTTP(w, r)
		close(handlerDone)
	}))
	t.Cleanup(gateway.Close)
	requestContext, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	// Act：读取已经提交的 200 SSE，随后等待网关因空闲超时结束。
	response := performChatStreamRequest(
		t,
		gateway,
		requestContext,
		apiToken,
		`{"model":"m","messages":[{"role":"user","content":"timeout"}],"stream":true}`,
	)
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil {
		t.Fatalf("read stream: %v", err)
	}
	waitForChatStreamSignal(t, upstreamCanceled, "upstream timeout cancellation")
	waitForChatStreamSignal(t, handlerDone, "gateway handler completion")

	// Assert：只保留首个有效事件，不追加错误 JSON 或终止标记。
	if response.StatusCode != http.StatusOK ||
		!strings.Contains(string(body), outputCanary) ||
		strings.Contains(string(body), `{"error"`) ||
		strings.Contains(string(body), "provider_timeout") ||
		strings.Contains(string(body), "[DONE]") {
		t.Fatalf("response = %d %q", response.StatusCode, body)
	}
	if !strings.Contains(fixture.logs.String(), "stream timed out") ||
		strings.Contains(fixture.logs.String(), outputCanary) {
		t.Fatalf("logs = %s", fixture.logs.String())
	}
}

// TestChatCompletionInvalidEventAfterCommitClosesSSE 验证后续畸形事件不会污染已提交响应。
func TestChatCompletionInvalidEventAfterCommitClosesSSE(t *testing.T) {
	// Arrange：上游依次发送合法首块和包含敏感 canary 的畸形块。
	invalidCanary := "invalid-stream-event-never-log"
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, chatStreamChunk("valid"))
		_, _ = io.WriteString(w, "data: {\"private\":\""+invalidCanary+"\"}\n\n")
		w.(http.Flusher).Flush()
	}))
	t.Cleanup(upstream.Close)
	openAIClient, err := openaiupstream.NewClient(upstream.Client(), "aster-gateway/test")
	if err != nil {
		t.Fatalf("openai.NewClient() error = %v", err)
	}
	fixture := newAuthFixtureWithOpenAI(t, openAIClient)
	apiToken := createChatAPIToken(t, fixture)
	createChatChannel(t, fixture, "Invalid stream", upstream.URL, "test-provider-stream-secret")
	handlerDone := make(chan struct{})
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fixture.handler.ServeHTTP(w, r)
		close(handlerDone)
	}))
	t.Cleanup(gateway.Close)

	// Act：读取网关最终关闭的 SSE 响应。
	requestContext, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	response := performChatStreamRequest(
		t,
		gateway,
		requestContext,
		apiToken,
		`{"model":"m","messages":[{"role":"user","content":"invalid"}],"stream":true}`,
	)
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil {
		t.Fatalf("read stream: %v", err)
	}
	waitForChatStreamSignal(t, handlerDone, "gateway handler completion")

	// Assert：只转发合法完整事件，错误内容和 JSON 错误均不出现。
	if response.StatusCode != http.StatusOK ||
		!strings.Contains(string(body), `"content":"valid"`) ||
		strings.Contains(string(body), invalidCanary) ||
		strings.Contains(string(body), `{"error"`) {
		t.Fatalf("response = %d %q", response.StatusCode, body)
	}
	if !strings.Contains(fixture.logs.String(), "invalid response") ||
		strings.Contains(fixture.logs.String(), invalidCanary) {
		t.Fatalf("logs = %s", fixture.logs.String())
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

// newAppStreamTestClient 创建使用短测试时限的流式 OpenAI 适配器。
func newAppStreamTestClient(
	t *testing.T,
	doer openaiupstream.HTTPDoer,
	idleTimeout time.Duration,
	maxDuration time.Duration,
) *openaiupstream.Client {
	// 标记辅助函数并为普通和流式路径注入同一本地执行器。
	t.Helper()
	client, err := openaiupstream.NewClientWithOptions(openaiupstream.ClientOptions{
		HTTPClient:        doer,
		StreamHTTPClient:  doer,
		UserAgent:         "aster-gateway/test",
		StreamOpenTimeout: time.Second,
		StreamIdleTimeout: idleTimeout,
		StreamMaxDuration: maxDuration,
	})
	if err != nil {
		t.Fatalf("openai.NewClientWithOptions() error = %v", err)
	}
	return client
}

// performChatStreamRequest 发起真实网络流式请求并返回已提交的响应。
func performChatStreamRequest(
	t *testing.T,
	gateway *httptest.Server,
	ctx context.Context,
	apiToken string,
	body string,
) *http.Response {
	// 1. 构造带下游 API Token 的 Chat Completions 请求。
	t.Helper()
	request, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		gateway.URL+"/v1/chat/completions",
		strings.NewReader(body),
	)
	if err != nil {
		t.Fatalf("new chat stream request: %v", err)
	}
	request.Header.Set("Authorization", "Bearer "+apiToken)
	request.Header.Set("Content-Type", "application/json")
	// 2. 返回已经收到响应头的流，正文由调用测试读取和关闭。
	response, err := gateway.Client().Do(request)
	if err != nil {
		t.Fatalf("chat stream request: %v", err)
	}
	return response
}

// readChatStreamEvent 从下游响应读取一个以空行结束的完整 SSE 事件。
func readChatStreamEvent(reader *bufio.Reader) (string, error) {
	// event 累计原始行，直到 LF 或 CRLF 空行。
	var event strings.Builder
	for {
		line, err := reader.ReadString('\n')
		event.WriteString(line)
		if err != nil {
			return event.String(), err
		}
		if line == "\n" || line == "\r\n" {
			return event.String(), nil
		}
	}
}

// waitForChatStreamSignal 等待流生命周期信号并提供统一测试上限。
func waitForChatStreamSignal(t *testing.T, signal <-chan struct{}, description string) {
	// 标记辅助函数并避免断开或超时回归导致测试永久阻塞。
	t.Helper()
	select {
	case <-signal:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", description)
	}
}

// chatStreamChunk 返回包含受控文本增量的合法 SSE 事件。
func chatStreamChunk(content string) string {
	// 测试只传入不需要 JSON 转义的固定 canary。
	return `data: {"id":"chatcmpl-app","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"` +
		content +
		`"},"finish_reason":null}]}` + "\n\n"
}

// chatStreamUsageChunk 返回 choices 为空且包含扩展字段的合法用量事件。
func chatStreamUsageChunk() string {
	// include_usage 允许最终块的 choices 为空数组。
	return `data: {"id":"chatcmpl-app","object":"chat.completion.chunk","created":1,"model":"m","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2,"future_tokens":1}}` + "\n\n"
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
