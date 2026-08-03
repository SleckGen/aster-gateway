package observability

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// roundTripperFunc 把函数适配为测试 HTTP 传输。
type roundTripperFunc func(*http.Request) (*http.Response, error)

// RoundTrip 执行测试函数。
func (f roundTripperFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

// TestStartServerTraceContinuesValidTrace 验证合法入站头复用 trace ID 并创建新跨度。
func TestStartServerTraceContinuesValidTrace(t *testing.T) {
	// Arrange：父跨度使用可识别的固定标识，随机源只提供新服务端 span ID。
	incoming := "00-0123456789abcdef0123456789abcdef-0123456789abcdef-03"
	random := bytes.NewReader(bytes.Repeat([]byte{0x22}, 8))

	// Act：创建服务端链路上下文。
	ctx, trace, err := StartServerTrace(context.Background(), incoming, random)

	// Assert：trace ID 与 flags 被保留，span ID 已替换且可从上下文读取。
	if err != nil {
		t.Fatalf("StartServerTrace() error = %v", err)
	}
	if trace.TraceID() != "0123456789abcdef0123456789abcdef" ||
		trace.SpanID() != "2222222222222222" ||
		trace.Traceparent() != "00-0123456789abcdef0123456789abcdef-2222222222222222-03" {
		t.Fatalf("trace = %+v, traceparent = %q", trace, trace.Traceparent())
	}
	stored, ok := FromContext(ctx)
	if !ok || stored != trace {
		t.Fatalf("context trace = %+v, exists = %t", stored, ok)
	}
}

// TestStartServerTraceReplacesInvalidInput 验证畸形或全零入站头不会被继续传播。
func TestStartServerTraceReplacesInvalidInput(t *testing.T) {
	// Arrange：随机源依次提供新的 16 字节 trace ID 和 8 字节 span ID。
	randomBytes := append(bytes.Repeat([]byte{0x11}, 16), bytes.Repeat([]byte{0x22}, 8)...)
	incoming := "00-00000000000000000000000000000000-0123456789abcdef-01"

	// Act：用全零 trace ID 创建服务端 Trace。
	_, trace, err := StartServerTrace(context.Background(), incoming, bytes.NewReader(randomBytes))

	// Assert：返回完整新标识，不回显无效入站值。
	if err != nil || trace.Traceparent() != "00-11111111111111111111111111111111-2222222222222222-00" {
		t.Fatalf("traceparent = %q, error = %v", trace.Traceparent(), err)
	}
}

// TestStartServerTraceReportsRandomFailure 验证随机源失败时不生成低熵标识。
func TestStartServerTraceReportsRandomFailure(t *testing.T) {
	// Act：使用立即失败的随机源创建新 Trace。
	_, trace, err := StartServerTrace(context.Background(), "", errorReader{})

	// Assert：错误向上返回且 Trace 保持为空。
	if err == nil || trace.Traceparent() != "" {
		t.Fatalf("trace = %+v, error = %v", trace, err)
	}
}

// errorReader 是始终返回固定错误的随机源。
type errorReader struct{}

// Read 拒绝提供任何随机字节。
func (errorReader) Read([]byte) (int, error) {
	return 0, errors.New("random unavailable")
}

// TestTransportInjectsChildWithoutMutatingRequest 验证上游传输克隆请求并记录调用指标。
func TestTransportInjectsChildWithoutMutatingRequest(t *testing.T) {
	// Arrange：创建父 Trace、固定时钟和捕获底层请求的传输。
	traceBytes := append(bytes.Repeat([]byte{0x11}, 16), bytes.Repeat([]byte{0x22}, 8)...)
	ctx, _, err := StartServerTrace(context.Background(), "", bytes.NewReader(traceBytes))
	if err != nil {
		t.Fatalf("StartServerTrace() error = %v", err)
	}
	original, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://example.com/v1", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("NewRequestWithContext() error = %v", err)
	}
	original.Header.Set("traceparent", "caller-value")
	var captured *http.Request
	base := roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		captured = request
		return &http.Response{StatusCode: http.StatusBadGateway, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
	})
	metrics := NewMetrics(Info{Service: "aster-gateway", Version: "test"}, time.Unix(1, 0))
	times := []time.Time{time.Unix(10, 0), time.Unix(10, int64(250*time.Millisecond))}
	index := 0
	transport := &Transport{
		Base:     base,
		Provider: "openai",
		Metrics:  metrics,
		Random:   bytes.NewReader(bytes.Repeat([]byte{0x33}, 8)),
		Now: func() time.Time {
			value := times[index]
			index++
			return value
		},
	}

	// Act：执行一次上游请求。
	response, err := transport.RoundTrip(original)

	// Assert：底层收到子跨度，原请求头不变，并产生 server_error 指标。
	if err != nil || response.StatusCode != http.StatusBadGateway || captured == nil || captured == original {
		t.Fatalf("response = %+v, captured = %p, original = %p, error = %v", response, captured, original, err)
	}
	if got := captured.Header.Get("traceparent"); got != "00-11111111111111111111111111111111-3333333333333333-00" {
		t.Fatalf("outbound traceparent = %q", got)
	}
	if got := original.Header.Get("traceparent"); got != "caller-value" {
		t.Fatalf("original traceparent was mutated: %q", got)
	}
	var output bytes.Buffer
	if err := metrics.WritePrometheus(&output); err != nil {
		t.Fatalf("WritePrometheus() error = %v", err)
	}
	if !strings.Contains(output.String(), `aster_gateway_upstream_requests_total{provider="openai",outcome="server_error"} 1`) {
		t.Fatalf("upstream metric is missing:\n%s", output.String())
	}
}

// TestTransportKeepsRequestWorkingWhenTraceRandomFails 验证链路标识失败不会阻断上游请求。
func TestTransportKeepsRequestWorkingWhenTraceRandomFails(t *testing.T) {
	// Arrange：构造带父 Trace 的请求和失败子跨度随机源。
	traceBytes := append(bytes.Repeat([]byte{0x11}, 16), bytes.Repeat([]byte{0x22}, 8)...)
	ctx, _, err := StartServerTrace(context.Background(), "", bytes.NewReader(traceBytes))
	if err != nil {
		t.Fatalf("StartServerTrace() error = %v", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.com", nil)
	if err != nil {
		t.Fatalf("NewRequestWithContext() error = %v", err)
	}
	called := false
	transport := &Transport{
		Base: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			called = true
			if request.Header.Get("traceparent") != "" {
				t.Fatalf("request contains incomplete traceparent")
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
		}),
		Random: errorReader{},
	}

	// Act：执行传输。
	_, err = transport.RoundTrip(request)

	// Assert：底层传输仍然被调用且结果成功返回。
	if err != nil || !called {
		t.Fatalf("called = %t, error = %v", called, err)
	}
}
