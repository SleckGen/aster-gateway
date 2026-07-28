package openai

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestCreateResponseStreamSendsOfficialRequest 验证 Responses 流式请求隔离和语义事件终止。
func TestCreateResponseStreamSendsOfficialRequest(t *testing.T) {
	// Arrange：TLS 上游验证固定路径、白名单头和原始请求内容。
	providerCredential := "test-provider-response-stream-key"
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" || r.URL.RawQuery != "" {
			t.Errorf("upstream request = %s %s", r.Method, r.URL.String())
		}
		if r.Header.Get("Authorization") != "Bearer "+providerCredential ||
			r.Header.Get("Content-Type") != "application/json" ||
			r.Header.Get("Accept") != "text/event-stream" ||
			r.Header.Get("Accept-Encoding") != "identity" ||
			r.Header.Get("User-Agent") != "aster-gateway/test" {
			t.Errorf("unexpected headers: %+v", r.Header)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read upstream body: %v", err)
		}
		for _, expected := range []string{
			`"stream":true`,
			`"tools"`,
			`"future_big_integer":9007199254740993`,
		} {
			if !strings.Contains(string(body), expected) {
				t.Errorf("upstream body lost %s: %s", expected, body)
			}
		}

		// 依次发送创建、文本增量和完整终止事件。
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		_, _ = io.WriteString(w, responseStreamLifecycleEvent("response.created", "in_progress"))
		_, _ = io.WriteString(w, responseStreamTextDelta("hello"))
		_, _ = io.WriteString(w, responseStreamLifecycleEvent("response.completed", "completed"))
	}))
	t.Cleanup(upstream.Close)
	client := newResponseStreamTestClient(
		t,
		upstream.Client(),
		time.Second,
		time.Minute,
	)
	request := parseResponseStreamTestRequest(t)

	// Act：打开流并读取到语义终止事件。
	stream, err := client.CreateResponseStream(
		context.Background(),
		resolvedChannel(upstream.URL+"/v1", providerCredential),
		request,
	)
	if err != nil {
		t.Fatalf("CreateResponseStream() error = %v", err)
	}
	defer stream.Close()
	created, createdErr := stream.Next()
	delta, deltaErr := stream.Next()
	completed, completedErr := stream.Next()
	_, eofErr := stream.Next()

	// Assert：事件保持原始内容，且只有 completed 标记完成。
	if createdErr != nil || created.Done ||
		!strings.Contains(string(created.Bytes), "response.created") {
		t.Fatalf("created = %+v, %v", created, createdErr)
	}
	if deltaErr != nil || delta.Done ||
		!strings.Contains(string(delta.Bytes), `"delta":"hello"`) {
		t.Fatalf("delta = %+v, %v", delta, deltaErr)
	}
	if completedErr != nil || !completed.Done ||
		!strings.Contains(string(completed.Bytes), "response.completed") {
		t.Fatalf("completed = %+v, %v", completed, completedErr)
	}
	if !errors.Is(eofErr, io.EOF) {
		t.Fatalf("Next() after terminal error = %v", eofErr)
	}
}

// TestResponseStreamValidatesSemanticEvents 验证 Responses 特有事件类型、状态和终止规则。
func TestResponseStreamValidatesSemanticEvents(t *testing.T) {
	// tests 描述合法与非法的完整 SSE 事件。
	tests := []struct {
		// name 是子测试名称。
		name string
		// event 是待验证的完整 SSE 文本。
		event string
		// wantDone 表示事件应当终止流。
		wantDone bool
		// wantErr 表示事件应被协议拒绝。
		wantErr bool
	}{
		{name: "comment heartbeat", event: ": keepalive\n\n"},
		{name: "created", event: responseStreamLifecycleEvent("response.created", "in_progress")},
		{name: "queued", event: "event: response.queued\n" +
			`data: {"type":"response.queued","response":{"id":"resp-q","status":"queued"},"sequence_number":0}` + "\n\n"},
		{name: "unknown future event", event: "event: response.future.delta\n" +
			`data: {"type":"response.future.delta","future_big_integer":9007199254740993}` + "\n\n"},
		{name: "completed", event: responseStreamLifecycleEvent("response.completed", "completed"), wantDone: true},
		{name: "failed", event: responseStreamLifecycleEvent("response.failed", "failed"), wantDone: true},
		{name: "incomplete", event: responseStreamLifecycleEvent("response.incomplete", "incomplete"), wantDone: true},
		{name: "error", event: "event: error\n" +
			`data: {"type":"error","code":"server_error","message":"failed","param":null,"sequence_number":4}` + "\n\n", wantDone: true},
		{name: "done sentinel", event: "data: [DONE]\n\n", wantErr: true},
		{name: "empty data", event: "data:\n\n", wantErr: true},
		{name: "array payload", event: "data: []\n\n", wantErr: true},
		{name: "non response type", event: `data: {"type":"chat.completion.chunk"}` + "\n\n", wantErr: true},
		{name: "event mismatch", event: "event: response.output_text.done\n" +
			`data: {"type":"response.output_text.delta","delta":"x"}` + "\n\n", wantErr: true},
		{name: "negative sequence", event: `data: {"type":"response.output_text.delta","sequence_number":-1}` + "\n\n", wantErr: true},
		{name: "decimal sequence", event: `data: {"type":"response.output_text.delta","sequence_number":1.5}` + "\n\n", wantErr: true},
		{name: "wrong lifecycle status", event: responseStreamLifecycleEvent("response.completed", "in_progress"), wantErr: true},
		{name: "missing error code", event: `data: {"type":"error","message":"failed"}` + "\n\n", wantErr: true},
	}

	// 逐项通过真实通用分帧器执行 Responses 校验器。
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reader := bufio.NewReaderSize(strings.NewReader(test.event), eventStreamReaderBytes)
			event, err := readEventStreamEvent(
				reader,
				maxResponseStreamEventBytes,
				validateResponseStreamEvent,
			)
			if test.wantErr {
				if err == nil {
					t.Fatalf("readEventStreamEvent() = %+v, nil", event)
				}
				return
			}
			if err != nil || event.Done != test.wantDone || string(event.Bytes) != test.event {
				t.Fatalf("event = %+v, err = %v", event, err)
			}
		})
	}
}

// TestResponseStreamRequiresSemanticTerminal 验证干净 EOF 不能替代 Responses 终止事件。
func TestResponseStreamRequiresSemanticTerminal(t *testing.T) {
	// Arrange：上游只发送合法创建事件后立即结束。
	client := newResponseStreamTestClient(
		t,
		staticStreamResponseDoer(
			io.NopCloser(strings.NewReader(
				responseStreamLifecycleEvent("response.created", "in_progress"),
			)),
			"text/event-stream",
		),
		time.Second,
		time.Minute,
	)
	stream, err := client.CreateResponseStream(
		context.Background(),
		resolvedChannel("https://api.openai.example/v1", "test-provider-response-key"),
		parseResponseStreamTestRequest(t),
	)
	if err != nil {
		t.Fatalf("CreateResponseStream() error = %v", err)
	}
	defer stream.Close()

	// Act：读取创建事件后等待流结束。
	first, firstErr := stream.Next()
	_, terminalErr := stream.Next()

	// Assert：首事件有效，但缺少语义终止事件属于无效上游响应。
	if firstErr != nil || first.Done {
		t.Fatalf("first event = %+v, %v", first, firstErr)
	}
	if !errors.Is(terminalErr, ErrInvalidResponse) {
		t.Fatalf("terminal error = %v", terminalErr)
	}
}

// TestResponseStreamUsesResponseEventLimit 验证 Responses 终止事件不沿用聊天的较小上限。
func TestResponseStreamUsesResponseEventLimit(t *testing.T) {
	// Responses 最终事件可能携带完整响应，因此上限应与非流式成功正文一致。
	if int64(maxResponseStreamEventBytes) != maxResponseResponseBytes {
		t.Fatalf(
			"response stream limit = %d, response body limit = %d",
			maxResponseStreamEventBytes,
			maxResponseResponseBytes,
		)
	}
	if maxResponseStreamEventBytes <= maxChatCompletionStreamEventBytes {
		t.Fatalf(
			"response stream limit = %d, chat stream limit = %d",
			maxResponseStreamEventBytes,
			maxChatCompletionStreamEventBytes,
		)
	}
}

// newResponseStreamTestClient 创建使用测试时限和执行器的 Responses 适配器。
func newResponseStreamTestClient(
	t *testing.T,
	doer HTTPDoer,
	idleTimeout time.Duration,
	maxDuration time.Duration,
) *Client {
	// 标记辅助函数并通过完整选项构造器覆盖流生命周期边界。
	t.Helper()
	client, err := NewClientWithOptions(ClientOptions{
		HTTPClient:        doer,
		StreamHTTPClient:  doer,
		UserAgent:         "aster-gateway/test",
		StreamOpenTimeout: time.Second,
		StreamIdleTimeout: idleTimeout,
		StreamMaxDuration: maxDuration,
	})
	if err != nil {
		t.Fatalf("NewClientWithOptions() error = %v", err)
	}
	return client
}

// parseResponseStreamTestRequest 构造包含工具和扩展整数的合法流式请求。
func parseResponseStreamTestRequest(t *testing.T) ResponseRequest {
	// 标记辅助函数并复用真实 Responses 请求解析器。
	t.Helper()
	request, err := ParseResponseRequest([]byte(`{
		"model":"m",
		"input":"hello",
		"tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}],
		"stream":true,
		"stream_options":{"include_obfuscation":false},
		"future_big_integer":9007199254740993
	}`))
	if err != nil {
		t.Fatalf("ParseResponseRequest() error = %v", err)
	}
	return request
}

// responseStreamLifecycleEvent 返回带完整最低 Response 对象的生命周期事件。
func responseStreamLifecycleEvent(eventType, status string) string {
	// 测试调用只传入固定 ASCII 类型和状态，不参与生产 JSON 构造。
	return "event: " + eventType + "\n" +
		`data: {"type":"` + eventType +
		`","response":{"id":"resp-stream","object":"response","created_at":1,"model":"m","output":[],"status":"` +
		status +
		`"},"sequence_number":1}` + "\n\n"
}

// responseStreamTextDelta 返回一个合法的文本增量语义事件。
func responseStreamTextDelta(content string) string {
	// 测试内容只使用不需要 JSON 转义的固定 ASCII canary。
	return "event: response.output_text.delta\n" +
		`data: {"type":"response.output_text.delta","item_id":"msg-1","output_index":0,"content_index":0,"delta":"` +
		content +
		`","sequence_number":2}` + "\n\n"
}
