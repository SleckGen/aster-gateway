// Package app 组装 HTTP 路由、中间件、管理接口和运行状态端点。
package app

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"time"

	"aster-gateway/internal/abuse"
	"aster-gateway/internal/apierror"
	"aster-gateway/internal/apitoken"
	"aster-gateway/internal/audit"
	"aster-gateway/internal/httpx"
	"aster-gateway/internal/identity"
	"aster-gateway/internal/observability"
	"aster-gateway/internal/provider"
	"aster-gateway/internal/routing"
	openaiupstream "aster-gateway/internal/upstream/openai"
	"aster-gateway/internal/usage"
)

// Info 保存运行状态端点可以公开的应用构建信息。
type Info struct {
	// Service 是当前服务名称。
	Service string
	// Version 是当前构建版本。
	Version string
}

// Readiness 定义就绪检查所需的最小依赖探测能力。
type Readiness interface {
	// Ping 验证关键依赖在给定上下文内是否可用。
	Ping(context.Context) error
}

// Dependencies 汇总构建 HTTP Handler 所需的全部显式依赖。
type Dependencies struct {
	// Info 提供健康检查公开信息。
	Info Info
	// Logger 记录请求和内部错误，不得记录凭据。
	Logger *slog.Logger
	// Readiness 提供数据库等关键依赖的就绪状态。
	Readiness Readiness
	// Metrics 保存 HTTP、上游与依赖探测的进程内低基数指标。
	Metrics *observability.Metrics
	// Identity 提供后台登录、JWT 和用户管理能力。
	Identity *identity.Service
	// APITokens 提供下游 API 令牌管理能力。
	APITokens *apitoken.Service
	// Usage 提供公共模型调用的额度预留、结算和查询能力。
	Usage *usage.Service
	// Abuse 提供登录和模型接口的进程内速率与并发保护。
	Abuse *abuse.Controls
	// Audit 提供安全动作的持久化审计写入和管理查询。
	Audit *audit.Service
	// ProviderChannels 提供上游服务商渠道管理能力。
	ProviderChannels *provider.Service
	// OpenAI 仅提供管理接口使用的 OpenAI 官方模型发现能力。
	OpenAI *openaiupstream.Client
	// Router 提供公共模型接口的多服务商选路、熔断和故障转移能力。
	Router *routing.Service
	// WriteTimeout 限制每次实际响应写入客户端占用连接的时间。
	WriteTimeout time.Duration
	// AllowedOrigins 保存允许浏览器跨域访问的精确来源。
	AllowedOrigins []string
}

// healthResponse 是存活检查的公开响应。
type healthResponse struct {
	// Status 表示当前进程可以处理请求。
	Status string `json:"status"`
	// Service 是服务名称。
	Service string `json:"service"`
	// Version 是构建版本。
	Version string `json:"version"`
}

// readinessResponse 是关键依赖全部可用时的响应。
type readinessResponse struct {
	// Status 固定为 ready。
	Status string `json:"status"`
}

// NewHandler 注册全部公开路由并应用统一访问日志中间件。
func NewHandler(dependencies Dependencies) http.Handler {
	// 1. 缺少显式日志器时使用丢弃输出的安全默认值。
	logger := dependencies.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	// 2. 未显式注入指标注册表时创建与当前构建身份匹配的安全默认实例。
	metrics := dependencies.Metrics
	if metrics == nil {
		metrics = observability.NewMetrics(observability.Info{
			Service: dependencies.Info.Service,
			Version: dependencies.Info.Version,
		}, time.Now().UTC())
	}

	// 3. 创建根路由器并注册不依赖业务身份的运行状态端点。
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", method(http.MethodGet, func(w http.ResponseWriter, _ *http.Request) {
		httpx.WriteJSON(w, http.StatusOK, healthResponse{
			Status:  "ok",
			Service: dependencies.Info.Service,
			Version: dependencies.Info.Version,
		})
	}))
	mux.HandleFunc("/metrics", method(http.MethodGet, func(w http.ResponseWriter, _ *http.Request) {
		// Prometheus 文本端点禁止缓存，避免监控系统读到历史快照。
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if err := metrics.WritePrometheus(w); err != nil {
			// 写入失败通常表示客户端已经断开，只记录错误且不暴露内部细节。
			logger.Error("metrics response failed", "error", err)
		}
	}))
	mux.HandleFunc("/readyz", method(http.MethodGet, func(w http.ResponseWriter, r *http.Request) {
		// started 记录数据库探测的完整等待时间。
		started := time.Now()
		// 就绪检查必须存在依赖探测器。
		if dependencies.Readiness == nil {
			metrics.ReadinessCompleted("database", false, time.Since(started))
			logger.Error("readiness dependency is unavailable")
			httpx.WriteError(w, apierror.New(http.StatusServiceUnavailable, apierror.CodeNotReady, "service not ready"))
			return
		}
		// 数据库等关键依赖不可用时返回 503，并只在日志中保留底层原因。
		if err := dependencies.Readiness.Ping(r.Context()); err != nil {
			metrics.ReadinessCompleted("database", false, time.Since(started))
			logger.Error("readiness check failed", "error", err)
			httpx.WriteError(w, apierror.Wrap(err, http.StatusServiceUnavailable, apierror.CodeNotReady, "service not ready"))
			return
		}
		metrics.ReadinessCompleted("database", true, time.Since(started))
		httpx.WriteJSON(w, http.StatusOK, readinessResponse{Status: "ready"})
	}))
	// 4. 注册身份、API 令牌、服务商渠道与运行诊断管理路由。
	registerIdentityRoutes(mux, logger, dependencies.Identity, dependencies.Abuse)
	registerAPITokenRoutes(mux, logger, dependencies.Identity, dependencies.APITokens)
	registerUsageRoutes(mux, logger, dependencies.Identity, dependencies.Usage)
	registerProviderChannelRoutes(mux, logger, dependencies.Identity, dependencies.ProviderChannels, dependencies.OpenAI)
	registerAuditRoutes(mux, logger, dependencies.Identity, dependencies.Audit)
	registerDiagnosticsRoutes(mux, logger, dependencies.Identity, dependencies.Readiness, metrics, dependencies.Info)
	// 5. 注册使用下游 API Token 的公共模型调用接口。
	registerChatCompletionRoutes(
		mux,
		logger,
		dependencies.APITokens,
		dependencies.Usage,
		dependencies.Router,
		dependencies.Abuse,
		dependencies.WriteTimeout,
	)
	registerResponseRoutes(
		mux,
		logger,
		dependencies.APITokens,
		dependencies.Usage,
		dependencies.Router,
		dependencies.Abuse,
		dependencies.WriteTimeout,
	)
	// 6. 最后注册兜底 404，确保管理接口错误契约统一。
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		httpx.WriteError(w, apierror.New(http.StatusNotFound, apierror.CodeRouteNotFound, "route not found"))
	})

	// 7. 安全头覆盖全部响应；元数据、访问日志与指标同时观察 CORS 拒绝和预检请求。
	return securityHeaders(
		withRequestMetadata(
			logger,
			prepareOpenAIModelRequest(
				accessLog(
					logger,
					cors(dependencies.AllowedOrigins, mux),
					dependencies.WriteTimeout,
					dependencies.Audit,
					metrics,
				),
			),
		),
	)
}

// method 把单个 HTTP 方法约束包装为可复用的 HandlerFunc。
func method(allowed string, next http.HandlerFunc) http.HandlerFunc {
	// 返回闭包以保留允许方法和下游处理器。
	return func(w http.ResponseWriter, r *http.Request) {
		// 1. 拒绝不支持的方法并通过 Allow 头声明合法方法。
		if r.Method != allowed {
			w.Header().Set("Allow", allowed)
			httpx.WriteError(w, apierror.New(http.StatusMethodNotAllowed, apierror.CodeMethodNotAllowed, "method not allowed"))
			return
		}
		// 2. 方法匹配后才进入业务处理器。
		next(w, r)
	}
}
