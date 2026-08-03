package app

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"aster-gateway/internal/observability"
	openaiupstream "aster-gateway/internal/upstream/openai"
)

// streamingControlWriter 记录 ResponseController 是否触达底层流式能力。
type streamingControlWriter struct {
	// header 保存测试响应头。
	header http.Header
	// status 保存最后一次提交的状态码。
	status int
	// body 保存所有写入字节。
	body []byte
	// flushed 表示 Flush 已经触发。
	flushed bool
	// flushDeadline 保存 Flush 执行时仍然有效的写截止时间。
	flushDeadline time.Time
	// writeDeadline 保存控制器设置的写截止时间。
	writeDeadline time.Time
	// writeDeadlines 保存全部设置历史，用于确认惰性设置和请求结束清理。
	writeDeadlines []time.Time
}

// TestRequestRouteNormalizesMemberAndUnknownPaths 验证指标路由不会保留实体 ID 或未知路径。
func TestRequestRouteNormalizesMemberAndUnknownPaths(t *testing.T) {
	// tests 覆盖精确端点、成员资源、畸形成员和未知路径。
	tests := map[string]string{
		"/healthz":                                      "/healthz",
		"/api/v1/admin/users/user-secret/status":        "/api/v1/admin/users/{id}/status",
		"/api/v1/admin/api-tokens/token-secret":         "/api/v1/admin/api-tokens/{id}",
		"/api/v1/admin/api-tokens/token-secret/quota":   "/api/v1/admin/api-tokens/{id}/quota",
		"/api/v1/admin/channels/channel-secret/models":  "/api/v1/admin/channels/{id}/models",
		"/api/v1/admin/channels/channel-secret/unknown": "unmatched",
		"/unknown/private-value":                        "unmatched",
	}
	for path, want := range tests {
		if got := requestRoute(path); got != want {
			t.Errorf("requestRoute(%q) = %q, want %q", path, got, want)
		}
		if want == "unmatched" && strings.Contains(requestRoute(path), "secret") {
			t.Errorf("requestRoute(%q) exposed private segment", path)
		}
	}
}

// TestAccessLogCompletesMetricsAfterPanic 验证异常处理器不会永久占用在途指标。
func TestAccessLogCompletesMetricsAfterPanic(t *testing.T) {
	// Arrange：构造会 panic 的下游处理器和可检查的指标、日志缓冲区。
	metricRegistry := observability.NewMetrics(
		observability.Info{Service: "aster-gateway", Version: "test"},
		time.Now(),
	)
	var logs bytes.Buffer
	handler := accessLog(
		slog.New(slog.NewTextHandler(&logs, nil)),
		http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("test panic") }),
		0,
		nil,
		metricRegistry,
	)
	request := httptest.NewRequest(http.MethodGet, "/healthz", nil)

	// Act：捕获测试 panic，让延迟收尾逻辑先完整执行。
	func() {
		defer func() { _ = recover() }()
		handler.ServeHTTP(httptest.NewRecorder(), request)
	}()

	// Assert：异常请求按 500 计数，在途数归零，日志保留异常状态。
	snapshot := metricRegistry.HTTPSnapshot()
	if snapshot.RequestsTotal != 1 || snapshot.ErrorsTotal != 1 || snapshot.InFlight != 0 {
		t.Fatalf("HTTP snapshot = %+v", snapshot)
	}
	if !strings.Contains(logs.String(), "status=500") {
		t.Fatalf("access log = %q", logs.String())
	}
}

// Header 返回可修改的响应头集合。
func (w *streamingControlWriter) Header() http.Header {
	// 测试构造器始终初始化 header。
	return w.header
}

// WriteHeader 记录提交状态。
func (w *streamingControlWriter) WriteHeader(status int) {
	// 底层测试写入器只需保存首次调用传入值。
	w.status = status
}

// Write 追加响应字节并模拟成功写入。
func (w *streamingControlWriter) Write(body []byte) (int, error) {
	// 未显式提交状态时模拟 net/http 的隐式 200。
	if w.status == 0 {
		w.status = http.StatusOK
	}
	w.body = append(w.body, body...)
	return len(body), nil
}

// Flush 记录底层刷新调用。
func (w *streamingControlWriter) Flush() {
	// ResponseController 应通过 responseMetrics.Unwrap 到达这里。
	w.flushed = true
	w.flushDeadline = w.writeDeadline
}

// SetWriteDeadline 记录底层连接的写截止时间。
func (w *streamingControlWriter) SetWriteDeadline(deadline time.Time) error {
	// 测试写入器不执行真实网络等待，只保存参数。
	w.writeDeadline = deadline
	w.writeDeadlines = append(w.writeDeadlines, deadline)
	return nil
}

// TestResponseMetricsPreservesStreamingControls 验证访问日志包装不会遮蔽流式连接能力。
func TestResponseMetricsPreservesStreamingControls(t *testing.T) {
	// Arrange：把实现 Flush 和写截止时间的底层写入器包装为响应指标。
	underlying := &streamingControlWriter{header: make(http.Header)}
	metrics := &responseMetrics{ResponseWriter: underlying}
	controller := http.NewResponseController(metrics)
	deadline := time.Now().Add(time.Second)

	// Act：经包装写入、刷新并设置写截止时间。
	written, writeErr := metrics.Write([]byte("data: test\n\n"))
	flushErr := controller.Flush()
	deadlineErr := controller.SetWriteDeadline(deadline)

	// Assert：控制调用到达底层，同时指标继续累计状态和字节。
	if writeErr != nil || flushErr != nil || deadlineErr != nil {
		t.Fatalf("errors = write %v, flush %v, deadline %v", writeErr, flushErr, deadlineErr)
	}
	if written != len("data: test\n\n") ||
		metrics.status != http.StatusOK ||
		metrics.bytes != written ||
		string(underlying.body) != "data: test\n\n" ||
		!underlying.flushed ||
		!underlying.writeDeadline.Equal(deadline) ||
		metrics.Unwrap() != underlying {
		t.Fatalf("metrics = %+v, underlying = %+v", metrics, underlying)
	}
}

// TestResponseMetricsSetsLazyWriteDeadline 验证普通响应保留时限直到服务器最终刷新。
func TestResponseMetricsSetsLazyWriteDeadline(t *testing.T) {
	// Arrange：为指标包装器配置正写时限，底层记录每次 deadline 设置。
	underlying := &streamingControlWriter{header: make(http.Header)}
	metrics := &responseMetrics{
		ResponseWriter: underlying,
		writeTimeout:   time.Second,
	}

	// Act：执行一次会隐式提交状态码的普通响应写入。
	_, writeErr := metrics.Write([]byte("ok"))

	// Assert：响应头和正文写入都设置未来时限，最终服务器刷新仍受最后期限保护。
	if writeErr != nil || len(underlying.writeDeadlines) < 2 {
		t.Fatalf("write error = %v, deadlines = %+v", writeErr, underlying.writeDeadlines)
	}
	if !underlying.writeDeadlines[0].After(time.Now()) ||
		!underlying.writeDeadlines[len(underlying.writeDeadlines)-1].After(time.Now()) {
		t.Fatalf("deadlines = %+v", underlying.writeDeadlines)
	}
}

// TestWriteChatCompletionStreamEventScopesDeadlineThroughFlush 验证 SSE 写入和刷新共享单次边界。
func TestWriteChatCompletionStreamEventScopesDeadlineThroughFlush(t *testing.T) {
	// Arrange：应用指标包装器会把正文写入时限保留到显式 Flush。
	underlying := &streamingControlWriter{header: make(http.Header)}
	metrics := &responseMetrics{
		ResponseWriter: underlying,
		writeTimeout:   time.Second,
	}
	controller := http.NewResponseController(metrics)
	event := openaiupstream.ChatCompletionStreamEvent{
		Bytes: []byte("data: [DONE]\n\n"),
		Done:  true,
	}

	// Act：通过生产事件写入器写入并刷新完整终止事件。
	err := writeChatCompletionStreamEvent(
		context.Background(),
		metrics,
		controller,
		event,
		time.Second,
	)

	// Assert：Flush 执行时具有未来时限，函数返回后连接期限已经清零。
	if err != nil ||
		!underlying.flushed ||
		!underlying.flushDeadline.After(time.Now()) ||
		!underlying.writeDeadline.IsZero() {
		t.Fatalf("error = %v, underlying = %+v", err, underlying)
	}
}

// TestAccessLogRearmsDeadlineForServerFinalFlush 验证处理器返回后的标准库刷新仍有时限。
func TestAccessLogRearmsDeadlineForServerFinalFlush(t *testing.T) {
	// Arrange：内部处理器模拟 SSE 在最后一次 Flush 后清除事件写期限。
	underlying := &streamingControlWriter{header: make(http.Header)}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	handler := accessLog(
		logger,
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
		}),
		time.Second,
		nil,
		nil,
	)
	request := httptest.NewRequest(http.MethodGet, "/", nil)

	// Act：完整执行访问日志包装器直到它即将把控制权交还给 net/http。
	handler.ServeHTTP(underlying, request)

	// Assert：SSE 清零后最后一次设置重新给标准库最终 flush 留出完整时限。
	if len(underlying.writeDeadlines) < 4 ||
		!underlying.writeDeadlines[len(underlying.writeDeadlines)-1].After(time.Now()) {
		t.Fatalf("deadlines = %+v", underlying.writeDeadlines)
	}
}
