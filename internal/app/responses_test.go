package app

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"aster-gateway/internal/provider"
	openaiupstream "aster-gateway/internal/upstream/openai"
)

// TestResponseRelayAuthenticatesAndPreservesContract 验证完整非流式 Responses 转发链路。
func TestResponseRelayAuthenticatesAndPreservesContract(t *testing.T) {
	// Arrange：TLS 上游验证固定路径、凭据隔离和扩展字段透明性。
	providerCredential := "test-provider-responses-secret"
	inputCanary := "response-input-never-log"
	var calls atomic.Int32
	responseBody := `{"id":"resp-app","object":"response","created_at":1,"model":"gpt-test","output":[{"id":"call-1","type":"function_call","name":"lookup","arguments":"{\"id\":1}"}],"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3},"future_detail":{"cached":1}}`
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" {
			t.Errorf("upstream request = %s %s", r.Method, r.URL.String())
		}
		if r.Header.Get("Authorization") != "Bearer "+providerCredential ||
			r.Header.Get("Accept") != "application/json" ||
			r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("unexpected headers: %+v", r.Header)
		}
		if r.Header.Get("Cookie") != "" || r.Header.Get("X-Unsafe-Client-Header") != "" {
			t.Errorf("unsafe upstream headers: %+v", r.Header)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read upstream body: %v", err)
		}
		for _, expected := range []string{
			inputCanary,
			`"input_image"`,
			`"tools"`,
			`"previous_response_id"`,
			`9007199254740993`,
		} {
			if !strings.Contains(string(body), expected) {
				t.Errorf("upstream request lost %q: %s", expected, body)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, responseBody)
	}))
	t.Cleanup(upstream.Close)
	openAIClient, err := openaiupstream.NewClient(upstream.Client(), "aster-gateway/test")
	if err != nil {
		t.Fatalf("openai.NewClient() error = %v", err)
	}
	fixture := newAuthFixtureWithOpenAI(t, openAIClient)
	apiToken := createChatAPIToken(t, fixture)
	createChatChannel(t, fixture, "Responses primary", upstream.URL+"/v1", providerCredential)
	requestBody := `{
		"model":"gpt-test",
		"input":[{"role":"user","content":[
			{"type":"input_text","text":"` + inputCanary + `"},
			{"type":"input_image","image_url":"https://example.test/image.png"}
		]}],
		"tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}],
		"previous_response_id":"resp-previous",
		"future_big_integer":9007199254740993,
		"store":false
	}`

	// Act：使用下游 API Token 调用公共 Responses 路由。
	recorder := responseRequest(
		fixture.handler,
		http.MethodPost,
		requestBody,
		apiToken,
		"application/json; charset=utf-8",
	)

	// Assert：只访问一次上游，成功响应和固定安全头保持正确。
	if recorder.Code != http.StatusOK ||
		recorder.Body.String() != responseBody ||
		calls.Load() != 1 {
		t.Fatalf(
			"response = %d %s, calls = %d",
			recorder.Code,
			recorder.Body.String(),
			calls.Load(),
		)
	}
	if recorder.Header().Get("Content-Type") != "application/json; charset=utf-8" ||
		recorder.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("headers = %+v", recorder.Header())
	}
	for _, forbidden := range []string{providerCredential, apiToken, inputCanary} {
		if strings.Contains(recorder.Body.String(), forbidden) ||
			strings.Contains(fixture.logs.String(), forbidden) {
			t.Fatalf("sensitive value leaked: %q, logs=%s", forbidden, fixture.logs.String())
		}
	}
}

// TestResponseRejectsInvalidRequestsBeforeUpstream 验证入口守卫不会产生 Responses 上游调用。
func TestResponseRejectsInvalidRequestsBeforeUpstream(t *testing.T) {
	// Arrange：任何访问都计为守卫失败。
	var calls atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(w, "unexpected", http.StatusInternalServerError)
	}))
	t.Cleanup(upstream.Close)
	openAIClient, err := openaiupstream.NewClient(upstream.Client(), "aster-gateway/test")
	if err != nil {
		t.Fatalf("openai.NewClient() error = %v", err)
	}
	fixture := newAuthFixtureWithOpenAI(t, openAIClient)
	apiToken := createChatAPIToken(t, fixture)
	createChatChannel(t, fixture, "Responses guards", upstream.URL, "test-provider-secret")

	// tests 描述方法、认证、媒体类型、正文和大小边界。
	tests := []struct {
		// name 是子测试名称。
		name string
		// method 是下游 HTTP 方法。
		method string
		// body 是原始请求正文。
		body string
		// token 是下游 Bearer 令牌。
		token string
		// contentType 是下游媒体类型。
		contentType string
		// status 是期望 HTTP 状态。
		status int
		// code 是期望稳定错误码。
		code string
	}{
		{name: "method", method: http.MethodGet, token: apiToken, contentType: "application/json", status: http.StatusMethodNotAllowed, code: "method_not_allowed"},
		{name: "missing token", method: http.MethodPost, body: `{"model":"m"}`, contentType: "application/json", status: http.StatusUnauthorized, code: "invalid_api_key"},
		{name: "invalid token", method: http.MethodPost, body: `{"model":"m"}`, token: "invalid", contentType: "application/json", status: http.StatusUnauthorized, code: "invalid_api_key"},
		{name: "content type", method: http.MethodPost, body: `{"model":"m"}`, token: apiToken, contentType: "text/plain", status: http.StatusUnsupportedMediaType, code: "unsupported_media_type"},
		{name: "empty body", method: http.MethodPost, token: apiToken, contentType: "application/json", status: http.StatusBadRequest, code: "invalid_request"},
		{name: "array body", method: http.MethodPost, body: `[]`, token: apiToken, contentType: "application/json", status: http.StatusBadRequest, code: "invalid_request"},
		{name: "stream type", method: http.MethodPost, body: `{"stream":"true"}`, token: apiToken, contentType: "application/json", status: http.StatusBadRequest, code: "invalid_type"},
		{name: "non-stream options", method: http.MethodPost, body: `{"stream_options":{}}`, token: apiToken, contentType: "application/json", status: http.StatusBadRequest, code: "unsupported_value"},
		{name: "duplicate unknown", method: http.MethodPost, body: `{"private":1,"private":2}`, token: apiToken, contentType: "application/json", status: http.StatusBadRequest, code: "invalid_request"},
		{name: "oversized", method: http.MethodPost, body: strings.Repeat("x", int(openaiupstream.MaxResponseRequestBytes)+1), token: apiToken, contentType: "application/json", status: http.StatusRequestEntityTooLarge, code: "request_too_large"},
	}

	// 逐项执行完整 Handler，并确认固定错误头和无上游调用。
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			recorder := responseRequest(
				fixture.handler,
				test.method,
				test.body,
				test.token,
				test.contentType,
			)
			if recorder.Code != test.status ||
				!strings.Contains(recorder.Body.String(), `"code":"`+test.code+`"`) {
				t.Fatalf("response = %d %s", recorder.Code, recorder.Body.String())
			}
			if recorder.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("Cache-Control = %q", recorder.Header().Get("Cache-Control"))
			}
		})
	}
	if calls.Load() != 0 {
		t.Fatalf("invalid requests reached upstream %d times", calls.Load())
	}
}

// TestResponseReturnsUnavailableWithoutChannelsAndFailsOver 验证无渠道返回 503，多个 OpenAI 渠道确定性故障转移。
func TestResponseReturnsUnavailableWithoutChannelsAndFailsOver(t *testing.T) {
	// 1. 同一 TLS 上游按渠道路径模拟主渠道失败和备用渠道成功。
	var primaryCalls atomic.Int32
	var secondaryCalls atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/primary/v1/responses":
			primaryCalls.Add(1)
			http.Error(w, "primary unavailable", http.StatusInternalServerError)
		case "/secondary/v1/responses":
			secondaryCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(
				w,
				`{"id":"resp-failover","object":"response","created_at":1,"model":"m","output":[],"status":"completed","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`,
			)
		default:
			t.Errorf("unexpected upstream path: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	openAIClient, err := openaiupstream.NewClient(upstream.Client(), "aster-gateway/test")
	if err != nil {
		t.Fatalf("openai.NewClient() error = %v", err)
	}
	fixture := newAuthFixtureWithOpenAI(t, openAIClient)
	apiToken := createChatAPIToken(t, fixture)
	body := `{"model":"m","input":"hello","store":false}`

	// 2. 没有渠道时必须返回确定的 503。
	missing := responseRequest(
		fixture.handler,
		http.MethodPost,
		body,
		apiToken,
		"application/json",
	)
	if missing.Code != http.StatusServiceUnavailable ||
		!strings.Contains(missing.Body.String(), `"code":"provider_unavailable"`) {
		t.Fatalf("missing channel response = %d %s", missing.Code, missing.Body.String())
	}

	// 3. 低数值优先级的主渠道失败后，路由必须尝试备用渠道。
	primaryPriority := 10
	secondaryPriority := 20
	createProviderChannel(
		t,
		fixture,
		provider.KindOpenAI,
		"Responses primary",
		upstream.URL+"/primary/v1",
		"test-provider-primary",
		&primaryPriority,
		nil,
	)
	createProviderChannel(
		t,
		fixture,
		provider.KindOpenAI,
		"Responses secondary",
		upstream.URL+"/secondary/v1",
		"test-provider-secondary",
		&secondaryPriority,
		nil,
	)
	failover := responseRequest(
		fixture.handler,
		http.MethodPost,
		body,
		apiToken,
		"application/json",
	)
	// 4. 两个渠道各调用一次，调用方只看到备用渠道的成功结果。
	if failover.Code != http.StatusOK ||
		!strings.Contains(failover.Body.String(), `"id":"resp-failover"`) ||
		primaryCalls.Load() != 1 ||
		secondaryCalls.Load() != 1 {
		t.Fatalf(
			"failover response = %d %s, primary = %d, secondary = %d",
			failover.Code,
			failover.Body.String(),
			primaryCalls.Load(),
			secondaryCalls.Load(),
		)
	}
}

// TestResponseStreamsSemanticEventsImmediately 验证首事件实时刷新且不等待上游结束。
func TestResponseStreamsSemanticEventsImmediately(t *testing.T) {
	// Arrange：上游发送首事件后等待测试释放，再发送增量和终止事件。
	firstSent := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() {
		releaseOnce.Do(func() {
			close(release)
		})
	})
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, appResponseLifecycleEvent("response.created", "in_progress"))
		w.(http.Flusher).Flush()
		close(firstSent)
		<-release
		_, _ = io.WriteString(w, appResponseTextDelta("hello"))
		_, _ = io.WriteString(w, appResponseLifecycleEvent("response.completed", "completed"))
	}))
	t.Cleanup(upstream.Close)
	openAIClient := newAppStreamTestClient(t, upstream.Client(), time.Second, time.Minute)
	fixture := newAuthFixtureWithOpenAI(t, openAIClient)
	apiToken := createChatAPIToken(t, fixture)
	createChatChannel(t, fixture, "Responses stream", upstream.URL, "test-provider-stream-secret")
	gateway := httptest.NewServer(fixture.handler)
	t.Cleanup(gateway.Close)

	// Act：收到响应头后在上游释放前读取首个完整事件。
	response := performResponseStreamRequest(
		t,
		gateway,
		context.Background(),
		apiToken,
		`{"model":"m","input":"hello","stream":true,"store":false}`,
	)
	defer response.Body.Close()
	waitForChatStreamSignal(t, firstSent, "first Responses event")
	reader := bufio.NewReader(response.Body)
	first, err := readChatStreamEvent(reader)
	if err != nil {
		t.Fatalf("read first response event: %v", err)
	}

	// Assert：首事件已到达且响应头符合 SSE 安全契约。
	if first != appResponseLifecycleEvent("response.created", "in_progress") {
		t.Fatalf("first event = %q", first)
	}
	if response.StatusCode != http.StatusOK ||
		!strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream") ||
		response.Header.Get("Cache-Control") != "no-store" ||
		response.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("response headers = %d %+v", response.StatusCode, response.Header)
	}

	// 释放上游后读取剩余语义事件和干净 EOF。
	releaseOnce.Do(func() {
		close(release)
	})
	delta, deltaErr := readChatStreamEvent(reader)
	completed, completedErr := readChatStreamEvent(reader)
	rest, restErr := io.ReadAll(reader)
	if deltaErr != nil ||
		delta != appResponseTextDelta("hello") ||
		completedErr != nil ||
		completed != appResponseLifecycleEvent("response.completed", "completed") ||
		restErr != nil ||
		len(rest) != 0 {
		t.Fatalf(
			"delta=%q/%v completed=%q/%v rest=%q/%v",
			delta,
			deltaErr,
			completed,
			completedErr,
			rest,
			restErr,
		)
	}
}

// TestResponseStreamCancellationPropagatesUpstream 验证下游断开会取消 Responses 上游请求。
func TestResponseStreamCancellationPropagatesUpstream(t *testing.T) {
	// Arrange：上游刷新首事件后等待请求上下文取消。
	upstreamCanceled := make(chan struct{})
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, appResponseLifecycleEvent("response.created", "in_progress"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(upstreamCanceled)
	}))
	t.Cleanup(upstream.Close)
	openAIClient := newAppStreamTestClient(t, upstream.Client(), time.Second, time.Minute)
	fixture := newAuthFixtureWithOpenAI(t, openAIClient)
	apiToken := createChatAPIToken(t, fixture)
	createChatChannel(t, fixture, "Responses cancellation", upstream.URL, "test-provider-stream-secret")
	gateway := httptest.NewServer(fixture.handler)
	t.Cleanup(gateway.Close)
	ctx, cancel := context.WithCancel(context.Background())

	// Act：读取首事件后主动取消下游请求并关闭正文。
	response := performResponseStreamRequest(
		t,
		gateway,
		ctx,
		apiToken,
		`{"model":"m","input":"cancel","stream":true,"store":false}`,
	)
	reader := bufio.NewReader(response.Body)
	if _, err := readChatStreamEvent(reader); err != nil {
		t.Fatalf("read first response event: %v", err)
	}
	cancel()
	_ = response.Body.Close()

	// Assert：上游请求上下文在限定时间内结束。
	waitForChatStreamSignal(t, upstreamCanceled, "Responses upstream cancellation")
}

// TestResponseInvalidFirstEventRemainsJSON 验证首事件协议错误仍可返回稳定 JSON。
func TestResponseInvalidFirstEventRemainsJSON(t *testing.T) {
	// Arrange：SSE event 字段与 JSON type 故意不一致。
	invalidCanary := "invalid-response-first-event-never-log"
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(
			w,
			"event: response.output_text.done\n"+
				`data: {"type":"response.output_text.delta","delta":"`+invalidCanary+`"}`+
				"\n\n",
		)
	}))
	t.Cleanup(upstream.Close)
	openAIClient, err := openaiupstream.NewClient(upstream.Client(), "aster-gateway/test")
	if err != nil {
		t.Fatalf("openai.NewClient() error = %v", err)
	}
	fixture := newAuthFixtureWithOpenAI(t, openAIClient)
	apiToken := createChatAPIToken(t, fixture)
	createChatChannel(t, fixture, "Invalid response event", upstream.URL, "test-provider-stream-secret")

	// Act：通过内存 ResponseRecorder 执行首事件失败请求。
	recorder := responseRequest(
		fixture.handler,
		http.MethodPost,
		`{"model":"m","input":"invalid","stream":true,"store":false}`,
		apiToken,
		"application/json",
	)

	// Assert：响应仍是 502 JSON，且事件内容不进入公开错误或日志。
	if recorder.Code != http.StatusBadGateway ||
		!strings.HasPrefix(recorder.Header().Get("Content-Type"), "application/json") ||
		!strings.Contains(recorder.Body.String(), `"code":"provider_invalid_response"`) ||
		strings.Contains(recorder.Body.String(), invalidCanary) ||
		strings.Contains(fixture.logs.String(), invalidCanary) {
		t.Fatalf(
			"response = %d %s, logs=%s",
			recorder.Code,
			recorder.Body.String(),
			fixture.logs.String(),
		)
	}
}

// TestResponseInvalidEventAfterCommitClosesSSE 验证提交后畸形事件不会污染 Responses 流。
func TestResponseInvalidEventAfterCommitClosesSSE(t *testing.T) {
	// Arrange：上游先发送合法创建事件，再发送包含敏感 canary 的无效事件。
	invalidCanary := "invalid-response-late-event-never-log"
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, appResponseLifecycleEvent("response.created", "in_progress"))
		w.(http.Flusher).Flush()
		_, _ = io.WriteString(
			w,
			`data: {"type":"chat.completion.chunk","private":"`+invalidCanary+`"}`+"\n\n",
		)
	}))
	t.Cleanup(upstream.Close)
	openAIClient, err := openaiupstream.NewClient(upstream.Client(), "aster-gateway/test")
	if err != nil {
		t.Fatalf("openai.NewClient() error = %v", err)
	}
	fixture := newAuthFixtureWithOpenAI(t, openAIClient)
	apiToken := createChatAPIToken(t, fixture)
	createChatChannel(t, fixture, "Late invalid response event", upstream.URL, "test-provider-stream-secret")
	gateway := httptest.NewServer(fixture.handler)
	t.Cleanup(gateway.Close)

	// Act：读取已经提交的完整下游正文。
	response := performResponseStreamRequest(
		t,
		gateway,
		context.Background(),
		apiToken,
		`{"model":"m","input":"invalid","stream":true,"store":false}`,
	)
	body, readErr := io.ReadAll(response.Body)
	_ = response.Body.Close()

	// Assert：只保留合法首事件，不混入 JSON 错误或敏感事件内容。
	if readErr != nil ||
		response.StatusCode != http.StatusOK ||
		string(body) != appResponseLifecycleEvent("response.created", "in_progress") ||
		strings.Contains(string(body), `"error"`) ||
		strings.Contains(string(body), invalidCanary) {
		t.Fatalf("response = %d %q, err = %v", response.StatusCode, body, readErr)
	}
	if !strings.Contains(fixture.logs.String(), "invalid response") ||
		strings.Contains(fixture.logs.String(), invalidCanary) {
		t.Fatalf("logs = %s", fixture.logs.String())
	}
}

// performResponseStreamRequest 发起真实网络 Responses 流式请求。
func performResponseStreamRequest(
	t *testing.T,
	gateway *httptest.Server,
	ctx context.Context,
	apiToken string,
	body string,
) *http.Response {
	// 1. 构造带下游 API Token 的 Responses 请求。
	t.Helper()
	request, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		gateway.URL+"/v1/responses",
		strings.NewReader(body),
	)
	if err != nil {
		t.Fatalf("new response stream request: %v", err)
	}
	request.Header.Set("Authorization", "Bearer "+apiToken)
	request.Header.Set("Content-Type", "application/json")

	// 2. 返回已经收到响应头的流，正文由调用测试负责读取和关闭。
	response, err := gateway.Client().Do(request)
	if err != nil {
		t.Fatalf("response stream request: %v", err)
	}
	return response
}

// responseRequest 构造公共 Responses 接口测试请求。
func responseRequest(
	handler http.Handler,
	method string,
	body string,
	token string,
	contentType string,
) *httptest.ResponseRecorder {
	// 1. 创建带原始正文的固定 Responses 路径请求。
	request := httptest.NewRequest(method, "/v1/responses", strings.NewReader(body))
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

// appResponseLifecycleEvent 返回应用集成测试使用的完整 Responses 生命周期事件。
func appResponseLifecycleEvent(eventType, status string) string {
	// 测试调用只使用固定 ASCII 类型和状态，不参与生产 JSON 构造。
	usageField := ""
	if eventType == "response.completed" || eventType == "response.incomplete" {
		usageField = `,"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}`
	}
	return "event: " + eventType + "\n" +
		`data: {"type":"` + eventType +
		`","response":{"id":"resp-app","object":"response","created_at":1,"model":"m","output":[],"status":"` +
		status +
		`"` + usageField + `},"sequence_number":1}` + "\n\n"
}

// appResponseTextDelta 返回应用集成测试使用的文本增量事件。
func appResponseTextDelta(content string) string {
	// 测试内容只使用不需要 JSON 转义的固定 ASCII canary。
	return "event: response.output_text.delta\n" +
		`data: {"type":"response.output_text.delta","item_id":"msg-1","output_index":0,"content_index":0,"delta":"` +
		content +
		`","sequence_number":2}` + "\n\n"
}
