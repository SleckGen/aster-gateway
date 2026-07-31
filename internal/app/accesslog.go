package app

import (
	"errors"
	"log/slog"
	"net/http"
	"time"

	"aster-gateway/internal/audit"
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
) http.Handler {
	// 返回闭包以复用日志器和下游路由树。
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 1. 在调用业务处理器前记录开始时间并包装响应写入器。
		started := time.Now()
		metrics := &responseMetrics{
			ResponseWriter: w,
			writeTimeout:   writeTimeout,
		}
		next.ServeHTTP(metrics, r)
		// 2. 没有写入响应体和状态码的处理器按 200 记录。
		if metrics.status == 0 {
			metrics.status = http.StatusOK
		}
		// 3. 只记录路径而不记录查询参数或 Authorization 等敏感信息。
		logger.Info("http request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", metrics.status,
			"bytes", metrics.bytes,
			"duration_ms", time.Since(started).Milliseconds(),
		)
		// 4. 只对固定安全动作同步追加不包含正文和凭据的审计事件。
		appendRequestAudit(logger, auditService, r, metrics.status)
		// 5. 处理器返回前重新设置期限，保护 net/http 随后的缓冲区和 chunked 终止块刷新。
		_ = metrics.refreshWriteDeadline()
	})
}
