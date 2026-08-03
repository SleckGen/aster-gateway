package observability

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

// TestMetricsPrometheusSnapshot 验证指标格式、聚合结果和敏感标签边界。
func TestMetricsPrometheusSnapshot(t *testing.T) {
	// Arrange：创建具有固定启动时间的注册表并记录三类指标。
	startedAt := time.Unix(1_700_000_000, 0).UTC()
	metrics := NewMetrics(Info{Service: "aster-gateway", Version: "test"}, startedAt)
	metrics.HTTPStarted()
	metrics.HTTPCompleted(httpMethodForTest, "/healthz", 200, 12*time.Millisecond)
	metrics.HTTPStarted()
	metrics.HTTPCompleted("TRACE", "/users/private-value", 503, -time.Second)
	metrics.UpstreamCompleted("openai", "success", 250*time.Millisecond)
	metrics.UpstreamCompleted("private-host", "private-result", time.Second)
	metrics.ReadinessCompleted("database", true, 5*time.Millisecond)

	// Act：编码 Prometheus 0.0.4 快照。
	var output bytes.Buffer
	if err := metrics.WritePrometheus(&output); err != nil {
		t.Fatalf("WritePrometheus() error = %v", err)
	}
	text := output.String()

	// Assert：帮助、类型、固定标签、累积桶和运行时指标完整存在。
	wants := []string{
		"# TYPE aster_gateway_http_requests_total counter",
		`aster_gateway_http_requests_total{method="GET",route="/healthz",status="200"} 1`,
		`aster_gateway_http_requests_total{method="OTHER",route="unmatched",status="503"} 1`,
		`aster_gateway_http_request_duration_seconds_bucket{method="GET",route="/healthz",le="0.025"} 1`,
		`aster_gateway_upstream_requests_total{provider="unknown",outcome="unknown"} 1`,
		`aster_gateway_readiness_checks_total{dependency="database",outcome="success"} 1`,
		"aster_gateway_process_start_time_seconds 1700000000",
		`aster_gateway_build_info{service="aster-gateway",version="test"} 1`,
		"aster_gateway_go_goroutines ",
	}
	for _, want := range wants {
		if !strings.Contains(text, want) {
			t.Errorf("metrics output does not contain %q\n%s", want, text)
		}
	}
	for _, forbidden := range []string{"private-value", "private-host", "private-result"} {
		if strings.Contains(text, forbidden) {
			t.Errorf("metrics output exposed %q", forbidden)
		}
	}

	// HTTP 聚合快照不受标签维度影响，并在请求完成后归零在途计数。
	snapshot := metrics.HTTPSnapshot()
	if snapshot.RequestsTotal != 2 || snapshot.ErrorsTotal != 1 || snapshot.InFlight != 0 {
		t.Fatalf("HTTP snapshot = %+v", snapshot)
	}
}

// httpMethodForTest 是指标测试使用的固定 HTTP 方法。
const httpMethodForTest = "GET"

// TestMetricsWritesStableOrdering 验证相同快照的文本顺序保持稳定。
func TestMetricsWritesStableOrdering(t *testing.T) {
	// Arrange：以非排序顺序写入多个系列。
	metrics := NewMetrics(Info{Service: "aster-gateway", Version: "test"}, time.Unix(1, 0))
	metrics.HTTPStarted()
	metrics.HTTPCompleted("POST", "/v1/responses", 200, time.Second)
	metrics.HTTPStarted()
	metrics.HTTPCompleted("GET", "/healthz", 200, time.Millisecond)

	// Act：连续抓取两次文本。
	var first bytes.Buffer
	var second bytes.Buffer
	if err := metrics.WritePrometheus(&first); err != nil {
		t.Fatalf("first WritePrometheus() error = %v", err)
	}
	if err := metrics.WritePrometheus(&second); err != nil {
		t.Fatalf("second WritePrometheus() error = %v", err)
	}

	// Assert：除动态运行时值外，HTTP 系列的固定排序一致。
	firstGET := strings.Index(first.String(), `method="GET"`)
	firstPOST := strings.Index(first.String(), `method="POST"`)
	secondGET := strings.Index(second.String(), `method="GET"`)
	secondPOST := strings.Index(second.String(), `method="POST"`)
	if firstGET < 0 || firstPOST < 0 || secondGET < 0 || secondPOST < 0 || firstGET >= firstPOST || secondGET >= secondPOST {
		t.Fatalf("metric ordering is unstable")
	}
}
