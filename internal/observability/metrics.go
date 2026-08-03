// Package observability 提供低基数指标、W3C 追踪上下文和安全运行诊断能力。
package observability

import (
	"fmt"
	"io"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// durationBuckets 是 HTTP、上游和依赖探测共用的固定秒级直方图桶。
var durationBuckets = []float64{
	0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1,
	2.5, 5, 10, 30, 60, 300, 600,
}

// Info 保存可以安全暴露为构建指标的服务身份。
type Info struct {
	// Service 是稳定的服务名称。
	Service string
	// Version 是当前构建版本。
	Version string
}

// httpCounterKey 是 HTTP 完成计数器的低基数标签组合。
type httpCounterKey struct {
	// method 是归一化 HTTP 方法。
	method string
	// route 是调用方提供的固定路由模板。
	route string
	// status 是三位 HTTP 状态码。
	status string
}

// httpDurationKey 是 HTTP 耗时直方图的标签组合。
type httpDurationKey struct {
	// method 是归一化 HTTP 方法。
	method string
	// route 是固定路由模板。
	route string
}

// upstreamCounterKey 是上游完成计数器的标签组合。
type upstreamCounterKey struct {
	// provider 是受支持的服务商枚举。
	provider string
	// outcome 是稳定的上游结果分类。
	outcome string
}

// histogram 保存一个固定桶直方图的非累计内部计数。
type histogram struct {
	// count 是全部观察值数量。
	count uint64
	// sum 是全部观察值的秒数总和。
	sum float64
	// buckets 按 durationBuckets 顺序保存每个非累计桶的计数。
	buckets []uint64
}

// Metrics 是进程内并发安全指标注册表。
type Metrics struct {
	// mu 保护全部可变计数与直方图。
	mu sync.RWMutex
	// info 是构建信息指标使用的公开服务身份。
	info Info
	// startedAt 是服务初始化时间。
	startedAt time.Time
	// httpRequests 保存 HTTP 完成计数。
	httpRequests map[httpCounterKey]uint64
	// httpDurations 保存按方法与路由划分的 HTTP 耗时。
	httpDurations map[httpDurationKey]*histogram
	// httpInFlight 是当前正在处理的 HTTP 请求数。
	httpInFlight int64
	// httpErrors 是状态码大于等于 400 的累计请求数。
	httpErrors uint64
	// upstreamRequests 保存按服务商与结果划分的实际上游尝试数。
	upstreamRequests map[upstreamCounterKey]uint64
	// upstreamDurations 保存按服务商划分的上游耗时。
	upstreamDurations map[string]*histogram
	// readinessChecks 保存按依赖与结果划分的就绪探测数。
	readinessChecks map[upstreamCounterKey]uint64
	// readinessDurations 保存按依赖划分的探测耗时。
	readinessDurations map[string]*histogram
}

// HTTPSnapshot 是管理员诊断接口使用的聚合 HTTP 快照。
type HTTPSnapshot struct {
	// RequestsTotal 是已经完成的请求总数。
	RequestsTotal uint64 `json:"requests_total"`
	// ErrorsTotal 是已经完成的 4xx 与 5xx 请求总数。
	ErrorsTotal uint64 `json:"errors_total"`
	// InFlight 是当前正在处理的请求数。
	InFlight int64 `json:"in_flight"`
}

// NewMetrics 创建空指标注册表并固定服务启动时间。
func NewMetrics(info Info, startedAt time.Time) *Metrics {
	// 1. 缺失启动时间时使用当前 UTC 时间，避免生成无意义的零时间指标。
	if startedAt.IsZero() {
		startedAt = time.Now().UTC()
	}
	// 2. 提前初始化全部映射，使记录热路径不需要处理 nil 映射。
	return &Metrics{
		info:               info,
		startedAt:          startedAt.UTC(),
		httpRequests:       make(map[httpCounterKey]uint64),
		httpDurations:      make(map[httpDurationKey]*histogram),
		upstreamRequests:   make(map[upstreamCounterKey]uint64),
		upstreamDurations:  make(map[string]*histogram),
		readinessChecks:    make(map[upstreamCounterKey]uint64),
		readinessDurations: make(map[string]*histogram),
	}
}

// StartedAt 返回指标注册表固定的服务启动时间。
func (m *Metrics) StartedAt() time.Time {
	// nil 注册表返回零时间，供调用方显式决定降级策略。
	if m == nil {
		return time.Time{}
	}
	return m.startedAt
}

// HTTPStarted 增加当前在途 HTTP 请求数。
func (m *Metrics) HTTPStarted() {
	// 指标不可用时保持业务请求正常执行。
	if m == nil {
		return
	}
	m.mu.Lock()
	m.httpInFlight++
	m.mu.Unlock()
}

// HTTPCompleted 结束一个在途请求并记录状态与耗时。
func (m *Metrics) HTTPCompleted(method, route string, status int, duration time.Duration) {
	// 1. 指标不可用时不影响响应。
	if m == nil {
		return
	}
	// 2. 在进入锁前把外部值收敛到固定标签集合。
	method = normalizeMethod(method)
	route = normalizeRouteLabel(route)
	statusLabel := normalizeStatus(status)
	durationSeconds := nonNegativeSeconds(duration)

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.httpInFlight > 0 {
		m.httpInFlight--
	}
	m.httpRequests[httpCounterKey{method: method, route: route, status: statusLabel}]++
	if status >= 400 {
		m.httpErrors++
	}
	key := httpDurationKey{method: method, route: route}
	observeHistogram(m.httpDurations, key, durationSeconds)
}

// UpstreamCompleted 记录一次实际上游 HTTP 尝试。
func (m *Metrics) UpstreamCompleted(provider, outcome string, duration time.Duration) {
	// 1. nil 注册表保持传输包装器可选。
	if m == nil {
		return
	}
	// 2. 服务商和结果都收敛到固定枚举，阻止外部主机进入标签。
	provider = normalizeProvider(provider)
	outcome = normalizeUpstreamOutcome(outcome)
	durationSeconds := nonNegativeSeconds(duration)

	m.mu.Lock()
	defer m.mu.Unlock()
	m.upstreamRequests[upstreamCounterKey{provider: provider, outcome: outcome}]++
	observeStringHistogram(m.upstreamDurations, provider, durationSeconds)
}

// ReadinessCompleted 记录一次关键依赖探测。
func (m *Metrics) ReadinessCompleted(dependency string, success bool, duration time.Duration) {
	// 1. 指标不可用时就绪检查仍按原结果返回。
	if m == nil {
		return
	}
	// 2. 当前只允许数据库依赖，其他值统一折叠。
	if dependency != "database" {
		dependency = "unknown"
	}
	outcome := "success"
	if !success {
		outcome = "failure"
	}
	durationSeconds := nonNegativeSeconds(duration)

	m.mu.Lock()
	defer m.mu.Unlock()
	m.readinessChecks[upstreamCounterKey{provider: dependency, outcome: outcome}]++
	observeStringHistogram(m.readinessDurations, dependency, durationSeconds)
}

// HTTPSnapshot 返回一致的聚合 HTTP 计数。
func (m *Metrics) HTTPSnapshot() HTTPSnapshot {
	// nil 注册表返回全零快照，便于诊断接口安全降级。
	if m == nil {
		return HTTPSnapshot{}
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var total uint64
	for _, count := range m.httpRequests {
		total += count
	}
	return HTTPSnapshot{
		RequestsTotal: total,
		ErrorsTotal:   m.httpErrors,
		InFlight:      m.httpInFlight,
	}
}

// WritePrometheus 输出 Prometheus 0.0.4 文本格式的稳定指标快照。
func (m *Metrics) WritePrometheus(output io.Writer) error {
	// 1. nil 输出或注册表是编程错误，返回错误但不触发 panic。
	if output == nil {
		return fmt.Errorf("metrics output must not be nil")
	}
	if m == nil {
		return fmt.Errorf("metrics registry must not be nil")
	}

	// 2. 在短读锁内复制全部进程计数，避免慢客户端阻塞记录热路径。
	snapshot := m.snapshot()
	// 3. Go 运行时数据在抓取时读取，不建立后台采样协程。
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)

	var builder strings.Builder
	writeMetricHeader(&builder, "aster_gateway_process_start_time_seconds", "Service process start time in Unix seconds.", "gauge")
	writeSample(&builder, "aster_gateway_process_start_time_seconds", nil, strconv.FormatInt(m.startedAt.Unix(), 10))
	writeMetricHeader(&builder, "aster_gateway_build_info", "Build information for the running service.", "gauge")
	writeSample(&builder, "aster_gateway_build_info", []label{{"service", m.info.Service}, {"version", m.info.Version}}, "1")

	writeMetricHeader(&builder, "aster_gateway_http_requests_total", "Completed HTTP requests.", "counter")
	for _, sample := range snapshot.httpCounters {
		writeSample(&builder, "aster_gateway_http_requests_total", []label{
			{"method", sample.key.method}, {"route", sample.key.route}, {"status", sample.key.status},
		}, strconv.FormatUint(sample.value, 10))
	}
	writeMetricHeader(&builder, "aster_gateway_http_request_duration_seconds", "HTTP request duration in seconds.", "histogram")
	for _, sample := range snapshot.httpHistograms {
		writeHistogram(&builder, "aster_gateway_http_request_duration_seconds", []label{
			{"method", sample.key.method}, {"route", sample.key.route},
		}, sample.value)
	}
	writeMetricHeader(&builder, "aster_gateway_http_requests_in_flight", "HTTP requests currently being handled.", "gauge")
	writeSample(&builder, "aster_gateway_http_requests_in_flight", nil, strconv.FormatInt(snapshot.inFlight, 10))

	writeMetricHeader(&builder, "aster_gateway_upstream_requests_total", "Completed upstream HTTP attempts.", "counter")
	for _, sample := range snapshot.upstreamCounters {
		writeSample(&builder, "aster_gateway_upstream_requests_total", []label{
			{"provider", sample.key.provider}, {"outcome", sample.key.outcome},
		}, strconv.FormatUint(sample.value, 10))
	}
	writeMetricHeader(&builder, "aster_gateway_upstream_request_duration_seconds", "Upstream HTTP attempt duration in seconds.", "histogram")
	for _, sample := range snapshot.upstreamHistograms {
		writeHistogram(&builder, "aster_gateway_upstream_request_duration_seconds", []label{{"provider", sample.key}}, sample.value)
	}

	writeMetricHeader(&builder, "aster_gateway_readiness_checks_total", "Readiness dependency checks.", "counter")
	for _, sample := range snapshot.readinessCounters {
		writeSample(&builder, "aster_gateway_readiness_checks_total", []label{
			{"dependency", sample.key.provider}, {"outcome", sample.key.outcome},
		}, strconv.FormatUint(sample.value, 10))
	}
	writeMetricHeader(&builder, "aster_gateway_readiness_check_duration_seconds", "Readiness dependency check duration in seconds.", "histogram")
	for _, sample := range snapshot.readinessHistograms {
		writeHistogram(&builder, "aster_gateway_readiness_check_duration_seconds", []label{{"dependency", sample.key}}, sample.value)
	}

	writeMetricHeader(&builder, "aster_gateway_go_goroutines", "Current number of goroutines.", "gauge")
	writeSample(&builder, "aster_gateway_go_goroutines", nil, strconv.Itoa(runtime.NumGoroutine()))
	writeMetricHeader(&builder, "aster_gateway_go_heap_alloc_bytes", "Current allocated heap bytes.", "gauge")
	writeSample(&builder, "aster_gateway_go_heap_alloc_bytes", nil, strconv.FormatUint(memory.HeapAlloc, 10))
	writeMetricHeader(&builder, "aster_gateway_go_heap_sys_bytes", "Current heap bytes obtained from the operating system.", "gauge")
	writeSample(&builder, "aster_gateway_go_heap_sys_bytes", nil, strconv.FormatUint(memory.HeapSys, 10))
	writeMetricHeader(&builder, "aster_gateway_go_gc_cycles_total", "Completed garbage collection cycles.", "counter")
	writeSample(&builder, "aster_gateway_go_gc_cycles_total", nil, strconv.FormatUint(uint64(memory.NumGC), 10))

	// 4. 单次写出完整快照，调用方负责 HTTP 状态和 Content-Type。
	_, err := io.WriteString(output, builder.String())
	return err
}

// metricSnapshot 是在互斥锁外完成编码所需的不可变副本。
type metricSnapshot struct {
	// httpCounters 是稳定排序后的 HTTP 计数。
	httpCounters []httpCounterSample
	// httpHistograms 是稳定排序后的 HTTP 直方图。
	httpHistograms []httpHistogramSample
	// inFlight 是抓取时的 HTTP 在途数。
	inFlight int64
	// upstreamCounters 是稳定排序后的上游计数。
	upstreamCounters []upstreamCounterSample
	// upstreamHistograms 是稳定排序后的上游直方图。
	upstreamHistograms []stringHistogramSample
	// readinessCounters 是稳定排序后的就绪计数。
	readinessCounters []upstreamCounterSample
	// readinessHistograms 是稳定排序后的就绪直方图。
	readinessHistograms []stringHistogramSample
}

// httpCounterSample 保存一个 HTTP 计数系列。
type httpCounterSample struct {
	// key 是系列标签。
	key httpCounterKey
	// value 是累计值。
	value uint64
}

// httpHistogramSample 保存一个 HTTP 直方图系列。
type httpHistogramSample struct {
	// key 是系列标签。
	key httpDurationKey
	// value 是直方图副本。
	value histogram
}

// upstreamCounterSample 保存服务商或依赖的计数系列。
type upstreamCounterSample struct {
	// key 是两个固定标签。
	key upstreamCounterKey
	// value 是累计值。
	value uint64
}

// stringHistogramSample 保存单字符串标签直方图。
type stringHistogramSample struct {
	// key 是服务商或依赖名称。
	key string
	// value 是直方图副本。
	value histogram
}

// snapshot 在读锁内复制并排序全部指标系列。
func (m *Metrics) snapshot() metricSnapshot {
	m.mu.RLock()
	defer m.mu.RUnlock()

	result := metricSnapshot{inFlight: m.httpInFlight}
	for key, value := range m.httpRequests {
		result.httpCounters = append(result.httpCounters, httpCounterSample{key: key, value: value})
	}
	for key, value := range m.httpDurations {
		result.httpHistograms = append(result.httpHistograms, httpHistogramSample{key: key, value: cloneHistogram(value)})
	}
	for key, value := range m.upstreamRequests {
		result.upstreamCounters = append(result.upstreamCounters, upstreamCounterSample{key: key, value: value})
	}
	for key, value := range m.upstreamDurations {
		result.upstreamHistograms = append(result.upstreamHistograms, stringHistogramSample{key: key, value: cloneHistogram(value)})
	}
	for key, value := range m.readinessChecks {
		result.readinessCounters = append(result.readinessCounters, upstreamCounterSample{key: key, value: value})
	}
	for key, value := range m.readinessDurations {
		result.readinessHistograms = append(result.readinessHistograms, stringHistogramSample{key: key, value: cloneHistogram(value)})
	}

	sort.Slice(result.httpCounters, func(i, j int) bool {
		left, right := result.httpCounters[i].key, result.httpCounters[j].key
		return left.method+"\x00"+left.route+"\x00"+left.status < right.method+"\x00"+right.route+"\x00"+right.status
	})
	sort.Slice(result.httpHistograms, func(i, j int) bool {
		left, right := result.httpHistograms[i].key, result.httpHistograms[j].key
		return left.method+"\x00"+left.route < right.method+"\x00"+right.route
	})
	sort.Slice(result.upstreamCounters, func(i, j int) bool {
		left, right := result.upstreamCounters[i].key, result.upstreamCounters[j].key
		return left.provider+"\x00"+left.outcome < right.provider+"\x00"+right.outcome
	})
	sort.Slice(result.upstreamHistograms, func(i, j int) bool {
		return result.upstreamHistograms[i].key < result.upstreamHistograms[j].key
	})
	sort.Slice(result.readinessCounters, func(i, j int) bool {
		left, right := result.readinessCounters[i].key, result.readinessCounters[j].key
		return left.provider+"\x00"+left.outcome < right.provider+"\x00"+right.outcome
	})
	sort.Slice(result.readinessHistograms, func(i, j int) bool {
		return result.readinessHistograms[i].key < result.readinessHistograms[j].key
	})
	return result
}

// observeHistogram 记录一个带 HTTP 复合键的直方图观察值。
func observeHistogram(values map[httpDurationKey]*histogram, key httpDurationKey, seconds float64) {
	value := values[key]
	if value == nil {
		value = newHistogram()
		values[key] = value
	}
	value.observe(seconds)
}

// observeStringHistogram 记录一个带单字符串键的直方图观察值。
func observeStringHistogram(values map[string]*histogram, key string, seconds float64) {
	value := values[key]
	if value == nil {
		value = newHistogram()
		values[key] = value
	}
	value.observe(seconds)
}

// newHistogram 创建与固定桶数量匹配的空直方图。
func newHistogram() *histogram {
	return &histogram{buckets: make([]uint64, len(durationBuckets)+1)}
}

// observe 把秒数写入一个非累计桶并更新总量。
func (h *histogram) observe(seconds float64) {
	// 1. 找到第一个包含当前值的桶；最后一个桶代表正无穷。
	index := len(durationBuckets)
	for position, upperBound := range durationBuckets {
		if seconds <= upperBound {
			index = position
			break
		}
	}
	h.buckets[index]++
	h.count++
	h.sum += seconds
}

// cloneHistogram 深复制直方图，避免编码阶段与写入阶段共享切片。
func cloneHistogram(source *histogram) histogram {
	if source == nil {
		return histogram{buckets: make([]uint64, len(durationBuckets)+1)}
	}
	return histogram{count: source.count, sum: source.sum, buckets: append([]uint64(nil), source.buckets...)}
}

// label 是 Prometheus 样本的单个有序标签。
type label struct {
	// name 是固定标签名。
	name string
	// value 是经过转义后输出的标签值来源。
	value string
}

// writeMetricHeader 输出指标帮助和类型声明。
func writeMetricHeader(builder *strings.Builder, name, help, metricType string) {
	builder.WriteString("# HELP ")
	builder.WriteString(name)
	builder.WriteByte(' ')
	builder.WriteString(help)
	builder.WriteByte('\n')
	builder.WriteString("# TYPE ")
	builder.WriteString(name)
	builder.WriteByte(' ')
	builder.WriteString(metricType)
	builder.WriteByte('\n')
}

// writeSample 输出单个指标样本。
func writeSample(builder *strings.Builder, name string, labels []label, value string) {
	builder.WriteString(name)
	writeLabels(builder, labels)
	builder.WriteByte(' ')
	builder.WriteString(value)
	builder.WriteByte('\n')
}

// writeHistogram 输出累计桶、总数与总和。
func writeHistogram(builder *strings.Builder, name string, labels []label, value histogram) {
	// 1. 内部桶是非累计值，输出时逐桶相加。
	var cumulative uint64
	for index, count := range value.buckets {
		cumulative += count
		upperBound := "+Inf"
		if index < len(durationBuckets) {
			upperBound = formatFloat(durationBuckets[index])
		}
		bucketLabels := append(append([]label(nil), labels...), label{"le", upperBound})
		writeSample(builder, name+"_bucket", bucketLabels, strconv.FormatUint(cumulative, 10))
	}
	writeSample(builder, name+"_sum", labels, formatFloat(value.sum))
	writeSample(builder, name+"_count", labels, strconv.FormatUint(value.count, 10))
}

// writeLabels 输出按调用方固定顺序提供的安全标签。
func writeLabels(builder *strings.Builder, labels []label) {
	if len(labels) == 0 {
		return
	}
	builder.WriteByte('{')
	for index, item := range labels {
		if index > 0 {
			builder.WriteByte(',')
		}
		builder.WriteString(item.name)
		builder.WriteString("=\"")
		builder.WriteString(escapeLabel(item.value))
		builder.WriteByte('"')
	}
	builder.WriteByte('}')
}

// escapeLabel 转义 Prometheus 标签中的反斜线、引号和换行。
func escapeLabel(value string) string {
	value = strings.ReplaceAll(value, "\\", "\\\\")
	value = strings.ReplaceAll(value, "\n", "\\n")
	return strings.ReplaceAll(value, "\"", "\\\"")
}

// formatFloat 使用 Prometheus 可读的最短十进制表示。
func formatFloat(value float64) string {
	return strconv.FormatFloat(value, 'g', -1, 64)
}

// nonNegativeSeconds 把异常负耗时收敛为零。
func nonNegativeSeconds(duration time.Duration) float64 {
	if duration < 0 {
		return 0
	}
	return duration.Seconds()
}

// normalizeMethod 把客户端可控方法收敛到固定集合。
func normalizeMethod(method string) string {
	switch strings.ToUpper(strings.TrimSpace(method)) {
	case "GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS":
		return strings.ToUpper(strings.TrimSpace(method))
	default:
		return "OTHER"
	}
}

// normalizeRouteLabel 对调用方传入的固定模板执行最终安全约束。
func normalizeRouteLabel(route string) string {
	// 只接受应用路由器声明的固定模板；未知输入永远不会原样成为标签。
	switch route {
	case "/healthz", "/readyz", "/metrics",
		"/api/v1/auth/login", "/api/v1/auth/me",
		"/api/v1/admin/users", "/api/v1/admin/users/{id}/status",
		"/api/v1/admin/api-tokens", "/api/v1/admin/api-tokens/{id}",
		"/api/v1/admin/api-tokens/{id}/quota", "/api/v1/admin/usage",
		"/api/v1/admin/audit-events", "/api/v1/admin/channels",
		"/api/v1/admin/channels/{id}/status", "/api/v1/admin/channels/{id}/credential",
		"/api/v1/admin/channels/{id}/routing", "/api/v1/admin/channels/{id}/models",
		"/api/v1/admin/diagnostics", "/v1/chat/completions", "/v1/responses":
		return route
	default:
		return "unmatched"
	}
}

// normalizeStatus 把异常状态码收敛到 000。
func normalizeStatus(status int) string {
	if status < 100 || status > 599 {
		return "000"
	}
	return strconv.Itoa(status)
}

// normalizeProvider 把服务商标签限制在支持枚举中。
func normalizeProvider(provider string) string {
	switch provider {
	case "openai", "anthropic", "gemini":
		return provider
	default:
		return "unknown"
	}
}

// normalizeUpstreamOutcome 把传输结果限制在固定枚举中。
func normalizeUpstreamOutcome(outcome string) string {
	switch outcome {
	case "success", "client_error", "server_error", "network_error":
		return outcome
	default:
		return "unknown"
	}
}
