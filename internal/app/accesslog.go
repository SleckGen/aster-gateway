package app

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"aster-gateway/internal/audit"
	"aster-gateway/internal/observability"
)

// responseMetrics 包装 ResponseWriter 并收集访问日志所需的响应指标。
type responseMetrics struct {
	// ResponseWriter 是实际写入客户端连接的底层实现。
	http.ResponseWriter
	// status 是第一次提交的 HTTP 状态码。
	status int
	// bytes 是成功写入响应体的累计字节数。
	bytes int
	// writeTimeout 限制每次实际响应写入或刷新占用连接的时间。
	writeTimeout time.Duration
}

// Unwrap 返回底层 ResponseWriter，供 ResponseController 访问流式连接能力。
func (w *responseMetrics) Unwrap() http.ResponseWriter {
	// 不绕过当前包装的 Write 方法，因此状态和字节统计仍然完整。
	return w.ResponseWriter
}

// WriteHeader 记录并提交第一次状态码，忽略重复提交。
func (w *responseMetrics) WriteHeader(status int) {
	// net/http 只接受第一次状态码，本包装保持相同行为。
	if w.status != 0 {
		return
	}
	// 写入响应头前按当前时刻创建惰性截止时间。
	_ = w.refreshWriteDeadline()
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

// Write 确保默认状态码为 200，并累计实际写入字节数。
func (w *responseMetrics) Write(body []byte) (int, error) {
	// 调用方未显式写入状态码时模拟 net/http 的隐式 200。
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	if err := w.refreshWriteDeadline(); err != nil {
		return 0, err
	}
	// written 是底层连接实际接受的字节数。
	written, err := w.ResponseWriter.Write(body)
	w.bytes += written
	return written, err
}

// refreshWriteDeadline 从本次实际写入开始设置连接写截止时间。
func (w *responseMetrics) refreshWriteDeadline() error {
	// 零值用于不支持连接控制的测试写入器和显式关闭写时限的调用。
	if w.writeTimeout <= 0 {
		return nil
	}
	deadline := time.Now().Add(w.writeTimeout)
	err := http.NewResponseController(w.ResponseWriter).SetWriteDeadline(deadline)
	if errors.Is(err, http.ErrNotSupported) {
		return nil
	}
	return err
}

// accessLog 记录请求指标，并在固定安全动作完成后追加持久化审计事件。
func accessLog(
	logger *slog.Logger,
	next http.Handler,
	writeTimeout time.Duration,
	auditService *audit.Service,
	metricRegistry *observability.Metrics,
) http.Handler {
	// 返回闭包以复用日志器和下游路由树。
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 1. 在调用业务处理器前记录开始时间并包装响应写入器。
		started := time.Now()
		metricRegistry.HTTPStarted()
		metrics := &responseMetrics{
			ResponseWriter: w,
			writeTimeout:   writeTimeout,
		}
		completedNormally := false
		defer func() {
			// 2. 无显式状态的正常处理器按 200 记录；异常退出按 500 记录并继续向上层传播。
			if metrics.status == 0 {
				metrics.status = http.StatusInternalServerError
				if completedNormally {
					metrics.status = http.StatusOK
				}
			}
			// 3. 完成低基数 HTTP 指标，并只记录路径而不记录查询参数或 Authorization 等敏感信息。
			duration := time.Since(started)
			metricRegistry.HTTPCompleted(r.Method, requestRoute(r.URL.Path), metrics.status, duration)
			trace, _ := observability.FromContext(r.Context())
			metadata := metadataFrom(r)
			requestID := ""
			if metadata != nil {
				requestID = metadata.requestID
			}
			logger.Info("http request",
				"method", r.Method,
				"path", r.URL.Path,
				"status", metrics.status,
				"bytes", metrics.bytes,
				"duration_ms", duration.Milliseconds(),
				"request_id", requestID,
				"trace_id", trace.TraceID(),
				"span_id", trace.SpanID(),
			)
			// 4. 只对固定安全动作同步追加不包含正文和凭据的审计事件。
			appendRequestAudit(logger, auditService, r, metrics.status)
			// 5. 处理器返回前重新设置期限，保护 net/http 随后的缓冲区和 chunked 终止块刷新。
			_ = metrics.refreshWriteDeadline()
		}()

		// 6. 延迟收尾确保下游 panic 也不会永久占用在途计数。
		next.ServeHTTP(metrics, r)
		completedNormally = true
	})
}

// requestRoute 把实际请求路径映射为固定模板，禁止用户输入进入指标标签。
func requestRoute(path string) string {
	// 1. 精确端点直接保留公开模板。
	switch path {
	case "/healthz", "/readyz", "/metrics",
		"/api/v1/auth/login", "/api/v1/auth/me",
		"/api/v1/admin/users", "/api/v1/admin/api-tokens",
		"/api/v1/admin/usage", "/api/v1/admin/audit-events",
		"/api/v1/admin/channels", "/api/v1/admin/diagnostics",
		"/v1/chat/completions", "/v1/responses":
		return path
	}

	// 2. 成员端点只识别固定资源层级和子资源，不保留真实实体 ID。
	memberRoutes := []struct {
		// prefix 是成员路径前缀。
		prefix string
		// suffixes 是该资源允许计入指标的固定子资源。
		suffixes map[string]string
	}{
		{
			prefix: "/api/v1/admin/users/",
			suffixes: map[string]string{
				"status": "/api/v1/admin/users/{id}/status",
			},
		},
		{
			prefix: "/api/v1/admin/api-tokens/",
			suffixes: map[string]string{
				"":      "/api/v1/admin/api-tokens/{id}",
				"quota": "/api/v1/admin/api-tokens/{id}/quota",
			},
		},
		{
			prefix: "/api/v1/admin/channels/",
			suffixes: map[string]string{
				"status":     "/api/v1/admin/channels/{id}/status",
				"credential": "/api/v1/admin/channels/{id}/credential",
				"routing":    "/api/v1/admin/channels/{id}/routing",
				"models":     "/api/v1/admin/channels/{id}/models",
			},
		},
	}
	for _, route := range memberRoutes {
		if !strings.HasPrefix(path, route.prefix) {
			continue
		}
		parts := strings.Split(strings.TrimPrefix(path, route.prefix), "/")
		if len(parts) == 1 && parts[0] != "" {
			if template, ok := route.suffixes[""]; ok {
				return template
			}
		}
		if len(parts) == 2 && parts[0] != "" {
			if template, ok := route.suffixes[parts[1]]; ok {
				return template
			}
		}
	}
	// 3. 未知或畸形路径统一折叠，避免标签基数失控。
	return "unmatched"
}
