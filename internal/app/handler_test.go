package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"aster-gateway/internal/observability"
)

// readinessStub 为运行状态测试提供可控的依赖探测结果。
type readinessStub struct {
	// err 是 Ping 调用应返回的预设错误。
	err error
}

// Ping 返回测试预设的就绪错误。
func (s readinessStub) Ping(context.Context) error {
	// 不访问外部依赖，直接返回夹具状态。
	return s.err
}

// newTestHandler 创建带内存日志和可控就绪依赖的 HTTP Handler。
func newTestHandler(readiness Readiness, logs *bytes.Buffer) http.Handler {
	// logger 把访问日志写入调用方提供的缓冲区。
	logger := slog.New(slog.NewJSONHandler(logs, nil))
	return NewHandler(Dependencies{
		Info:      Info{Service: "aster-gateway", Version: "test"},
		Logger:    logger,
		Readiness: readiness,
	})
}

// TestHealthz 验证存活检查响应和访问日志字段。
func TestHealthz(t *testing.T) {
	// Arrange：创建健康处理器和 GET 请求。
	var logs bytes.Buffer
	handler := newTestHandler(readinessStub{}, &logs)
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	request.Header.Set("traceparent", "00-0123456789abcdef0123456789abcdef-0123456789abcdef-01")

	// Act：执行请求。
	handler.ServeHTTP(recorder, request)

	// Assert：响应内容和日志指标正确。
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusOK)
	}
	if contentType := recorder.Header().Get("Content-Type"); contentType != "application/json; charset=utf-8" {
		t.Fatalf("Content-Type = %q, want application/json; charset=utf-8", contentType)
	}
	if requestID := recorder.Header().Get("X-Request-ID"); len(requestID) != 32 {
		t.Fatalf("X-Request-ID = %q, want 32 hexadecimal characters", requestID)
	}
	if traceparent := recorder.Header().Get("traceparent"); !strings.HasPrefix(traceparent, "00-0123456789abcdef0123456789abcdef-") || len(traceparent) != 55 {
		t.Fatalf("traceparent = %q", traceparent)
	}
	var payload healthResponse
	if err := json.NewDecoder(recorder.Body).Decode(&payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if payload.Status != "ok" || payload.Service != "aster-gateway" || payload.Version != "test" {
		t.Fatalf("unexpected response: %+v", payload)
	}
	for _, field := range []string{`"method":"GET"`, `"path":"/healthz"`, `"status":200`, `"bytes":`, `"request_id":`, `"trace_id":"0123456789abcdef0123456789abcdef"`, `"span_id":`} {
		if !strings.Contains(logs.String(), field) {
			t.Errorf("access log %q does not contain %s", logs.String(), field)
		}
	}
}

// TestMetricsEndpoint 验证监控端点格式、方法约束和低基数路由统计。
func TestMetricsEndpoint(t *testing.T) {
	// Arrange：注入固定指标注册表并先产生一个健康请求。
	metrics := observability.NewMetrics(
		observability.Info{Service: "aster-gateway", Version: "test"},
		time.Unix(1_700_000_000, 0),
	)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	handler := NewHandler(Dependencies{
		Info:      Info{Service: "aster-gateway", Version: "test"},
		Logger:    logger,
		Readiness: readinessStub{},
		Metrics:   metrics,
	})
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/healthz?secret=value", nil))

	// Act：抓取指标文本。
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))

	// Assert：端点可直接抓取、禁止缓存，且查询参数不进入标签。
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusOK)
	}
	if got := recorder.Header().Get("Content-Type"); got != "text/plain; version=0.0.4; charset=utf-8" {
		t.Fatalf("Content-Type = %q", got)
	}
	if got := recorder.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q", got)
	}
	body := recorder.Body.String()
	if !strings.Contains(body, `aster_gateway_http_requests_total{method="GET",route="/healthz",status="200"} 1`) || strings.Contains(body, "secret") {
		t.Fatalf("unexpected metrics body:\n%s", body)
	}

	// 非 GET 请求必须沿用统一 405 契约。
	methodRecorder := httptest.NewRecorder()
	handler.ServeHTTP(methodRecorder, httptest.NewRequest(http.MethodPost, "/metrics", nil))
	if methodRecorder.Code != http.StatusMethodNotAllowed || methodRecorder.Header().Get("Allow") != http.MethodGet {
		t.Fatalf("POST response = %d, Allow = %q", methodRecorder.Code, methodRecorder.Header().Get("Allow"))
	}
}

// TestReadyz 验证就绪、数据库不可用和缺少依赖三种状态。
func TestReadyz(t *testing.T) {
	// tests 描述每种就绪依赖输入及期望响应。
	tests := []struct {
		// name 是子测试名称。
		name string
		// readiness 是注入的依赖探测器。
		readiness Readiness
		// wantStatus 是期望 HTTP 状态码。
		wantStatus int
		// wantBody 是响应体必须包含的稳定字段。
		wantBody string
	}{
		{name: "ready", readiness: readinessStub{}, wantStatus: http.StatusOK, wantBody: `"status":"ready"`},
		{name: "database unavailable", readiness: readinessStub{err: errors.New("database detail")}, wantStatus: http.StatusServiceUnavailable, wantBody: `"code":"service_not_ready"`},
		{name: "missing dependency", readiness: nil, wantStatus: http.StatusServiceUnavailable, wantBody: `"code":"service_not_ready"`},
	}
	// 逐项执行 Arrange、Act、Assert。
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var logs bytes.Buffer
			handler := newTestHandler(test.readiness, &logs)
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/readyz", nil))
			if recorder.Code != test.wantStatus || !strings.Contains(recorder.Body.String(), test.wantBody) {
				t.Fatalf("response = %d %s", recorder.Code, recorder.Body.String())
			}
			if strings.Contains(recorder.Body.String(), "database detail") {
				t.Fatal("response exposed internal error")
			}
		})
	}
}

// TestHealthzRejectsOtherMethods 验证存活端点拒绝非 GET 方法。
func TestHealthzRejectsOtherMethods(t *testing.T) {
	// Arrange / Act：向存活端点发送 POST。
	var logs bytes.Buffer
	handler := newTestHandler(readinessStub{}, &logs)
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/healthz", strings.NewReader("{}"))
	handler.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusMethodNotAllowed || recorder.Header().Get("Allow") != http.MethodGet {
		t.Fatalf("response = %d, Allow %q", recorder.Code, recorder.Header().Get("Allow"))
	}
	if !strings.Contains(recorder.Body.String(), `"code":"method_not_allowed"`) {
		t.Fatalf("unexpected body: %s", recorder.Body.String())
	}
}

// TestUnknownRoute 验证未知路径使用统一 404 错误契约。
func TestUnknownRoute(t *testing.T) {
	// Arrange / Act：请求未注册路径。
	var logs bytes.Buffer
	handler := newTestHandler(readinessStub{}, &logs)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/missing", nil))
	if recorder.Code != http.StatusNotFound || !strings.Contains(recorder.Body.String(), `"code":"route_not_found"`) {
		t.Fatalf("response = %d %s", recorder.Code, recorder.Body.String())
	}
}

// Assert：返回 405、Allow 头和稳定错误码。
// Assert：状态码和稳定错误码正确。
