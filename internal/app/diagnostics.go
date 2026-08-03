package app

import (
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"runtime"
	"time"

	"aster-gateway/internal/httpx"
	"aster-gateway/internal/identity"
	"aster-gateway/internal/observability"
)

// diagnosticsPingTimeout 限制管理诊断请求等待数据库的最长时间。
const diagnosticsPingTimeout = 2 * time.Second

// databaseStatsProvider 是诊断接口读取连接池统计的可选能力。
type databaseStatsProvider interface {
	// Stats 返回 database/sql 当前连接池快照。
	Stats() sql.DBStats
}

// diagnosticsResponse 是管理员可见且不含配置与凭据的运行快照。
type diagnosticsResponse struct {
	// Status 表示关键依赖当前是 ok 还是 degraded。
	Status string `json:"status"`
	// Service 保存构建身份和进程生命周期信息。
	Service diagnosticsService `json:"service"`
	// Runtime 保存当前 Go 运行时摘要。
	Runtime diagnosticsRuntime `json:"runtime"`
	// HTTP 保存当前进程累计请求摘要。
	HTTP observability.HTTPSnapshot `json:"http"`
	// Database 保存数据库探测结果和连接池摘要。
	Database diagnosticsDatabase `json:"database"`
}

// diagnosticsService 描述当前服务构建及启动时间。
type diagnosticsService struct {
	// Name 是服务名称。
	Name string `json:"name"`
	// Version 是构建版本。
	Version string `json:"version"`
	// StartedAt 是 UTC 格式的进程启动时间。
	StartedAt time.Time `json:"started_at"`
	// UptimeSeconds 是进程已运行的完整秒数。
	UptimeSeconds int64 `json:"uptime_seconds"`
}

// diagnosticsRuntime 保存低敏感度 Go 运行时容量信息。
type diagnosticsRuntime struct {
	// GoVersion 是当前 Go 工具链版本。
	GoVersion string `json:"go_version"`
	// Goroutines 是抓取快照时的协程数。
	Goroutines int `json:"goroutines"`
	// HeapAllocBytes 是当前存活堆分配字节数。
	HeapAllocBytes uint64 `json:"heap_alloc_bytes"`
	// HeapSysBytes 是运行时从系统获得的堆字节数。
	HeapSysBytes uint64 `json:"heap_sys_bytes"`
	// GCCycles 是已经完成的垃圾回收周期数。
	GCCycles uint32 `json:"gc_cycles"`
}

// diagnosticsDatabase 保存数据库可用性和连接池状态。
type diagnosticsDatabase struct {
	// Status 表示数据库探测结果是 ok 还是 unavailable。
	Status string `json:"status"`
	// PingLatencyMilliseconds 是最近一次探测耗时毫秒数。
	PingLatencyMilliseconds int64 `json:"ping_latency_ms"`
	// OpenConnections 是打开连接总数。
	OpenConnections int `json:"open_connections"`
	// InUseConnections 是正在被查询占用的连接数。
	InUseConnections int `json:"in_use_connections"`
	// IdleConnections 是连接池中的空闲连接数。
	IdleConnections int `json:"idle_connections"`
	// WaitCount 是等待连接的累计次数。
	WaitCount int64 `json:"wait_count"`
	// WaitDurationMilliseconds 是等待连接的累计毫秒数。
	WaitDurationMilliseconds int64 `json:"wait_duration_ms"`
}

// registerDiagnosticsRoutes 注册仅管理员可访问的运行诊断端点。
func registerDiagnosticsRoutes(
	mux *http.ServeMux,
	logger *slog.Logger,
	identityService *identity.Service,
	readiness Readiness,
	metrics *observability.Metrics,
	info Info,
) {
	// 1. 身份认证和管理员角色检查复用后台现有可信边界。
	mux.HandleFunc("/api/v1/admin/diagnostics", method(http.MethodGet,
		authenticate(logger, identityService, requireAdmin(func(w http.ResponseWriter, r *http.Request, _ identity.User) {
			// 2. 数据库探测使用独立短时限，失败时只返回稳定状态而不泄漏底层错误。
			database := inspectDatabase(r.Context(), readiness)
			status := "ok"
			if database.Status != "ok" {
				status = "degraded"
			}

			// 3. 运行时内存快照在请求时读取，不启动额外后台采集协程。
			var memory runtime.MemStats
			runtime.ReadMemStats(&memory)
			startedAt := metrics.StartedAt()
			if startedAt.IsZero() {
				startedAt = time.Now().UTC()
			}
			uptime := time.Since(startedAt)
			if uptime < 0 {
				uptime = 0
			}

			// 4. 响应只包含容量与状态摘要，不包含 DSN、凭据或业务实体。
			httpx.WriteJSON(w, http.StatusOK, diagnosticsResponse{
				Status: status,
				Service: diagnosticsService{
					Name:          info.Service,
					Version:       info.Version,
					StartedAt:     startedAt,
					UptimeSeconds: int64(uptime / time.Second),
				},
				Runtime: diagnosticsRuntime{
					GoVersion:      runtime.Version(),
					Goroutines:     runtime.NumGoroutine(),
					HeapAllocBytes: memory.HeapAlloc,
					HeapSysBytes:   memory.HeapSys,
					GCCycles:       memory.NumGC,
				},
				HTTP:     metrics.HTTPSnapshot(),
				Database: database,
			})
		})),
	))
}

// inspectDatabase 探测数据库并读取可选连接池统计。
func inspectDatabase(parent context.Context, readiness Readiness) diagnosticsDatabase {
	// 1. 默认状态是不可用；没有依赖时保持稳定降级结果。
	result := diagnosticsDatabase{Status: "unavailable"}
	if readiness == nil {
		return result
	}

	// 2. 连接池统计不发起查询，可在 Ping 前安全读取。
	if provider, ok := readiness.(databaseStatsProvider); ok {
		stats := provider.Stats()
		result.OpenConnections = stats.OpenConnections
		result.InUseConnections = stats.InUse
		result.IdleConnections = stats.Idle
		result.WaitCount = stats.WaitCount
		result.WaitDurationMilliseconds = stats.WaitDuration.Milliseconds()
	}

	// 3. Ping 使用短上下文并记录实际等待耗时。
	ctx, cancel := context.WithTimeout(parent, diagnosticsPingTimeout)
	defer cancel()
	started := time.Now()
	err := readiness.Ping(ctx)
	result.PingLatencyMilliseconds = time.Since(started).Milliseconds()
	if err == nil {
		result.Status = "ok"
	}
	return result
}
