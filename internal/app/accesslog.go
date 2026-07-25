package app

import (
	"log/slog"
	"net/http"
	"time"
)

// responseMetrics 包装 ResponseWriter 并收集访问日志所需的响应指标。
type responseMetrics struct {
	// ResponseWriter 是实际写入客户端连接的底层实现。
	http.ResponseWriter
	// status 是第一次提交的 HTTP 状态码。
	status int
	// bytes 是成功写入响应体的累计字节数。
	bytes int
}

// WriteHeader 记录并提交第一次状态码，忽略重复提交。
func (w *responseMetrics) WriteHeader(status int) {
	// net/http 只接受第一次状态码，本包装保持相同行为。
	if w.status != 0 {
		return
	}
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

// Write 确保默认状态码为 200，并累计实际写入字节数。
func (w *responseMetrics) Write(body []byte) (int, error) {
	// 调用方未显式写入状态码时模拟 net/http 的隐式 200。
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	// written 是底层连接实际接受的字节数。
	written, err := w.ResponseWriter.Write(body)
	w.bytes += written
	return written, err
}

// accessLog 为每个请求记录方法、路径、状态码、字节数和耗时。
func accessLog(logger *slog.Logger, next http.Handler) http.Handler {
	// 返回闭包以复用日志器和下游路由树。
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 1. 在调用业务处理器前记录开始时间并包装响应写入器。
		started := time.Now()
		metrics := &responseMetrics{ResponseWriter: w}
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
	})
}
