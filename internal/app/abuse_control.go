package app

import (
	"net/http"
	"strconv"
	"time"

	"aster-gateway/internal/apierror"
	"aster-gateway/internal/httpx"
)

// setRetryAfter 写入符合 HTTP 语义的正整数秒重试建议。
func setRetryAfter(w http.ResponseWriter, duration time.Duration) {
	// 向上取整避免不足一秒时错误返回零；异常时长统一建议一秒。
	seconds := int64(1)
	if duration > 0 {
		seconds = int64((duration + time.Second - 1) / time.Second)
		if seconds < 1 {
			seconds = 1
		}
	}
	w.Header().Set("Retry-After", strconv.FormatInt(seconds, 10))
	w.Header().Set("Cache-Control", "no-store")
}

// writeManagementRateLimit 写入管理 API 的统一限速错误。
func writeManagementRateLimit(w http.ResponseWriter, retryAfter time.Duration) {
	setRetryAfter(w, retryAfter)
	httpx.WriteError(w, apierror.New(http.StatusTooManyRequests, apierror.CodeRateLimitExceeded, "too many requests"))
}

// writeChatCompletionRateLimit 写入聊天接口兼容 OpenAI 的限速错误。
func writeChatCompletionRateLimit(w http.ResponseWriter, retryAfter time.Duration) {
	setRetryAfter(w, retryAfter)
	writeChatCompletionError(w, http.StatusTooManyRequests, "rate limit exceeded", "rate_limit_error", "", apierror.CodeRateLimitExceeded)
}

// writeResponseRateLimit 写入 Responses 接口兼容 OpenAI 的限速错误。
func writeResponseRateLimit(w http.ResponseWriter, retryAfter time.Duration) {
	setRetryAfter(w, retryAfter)
	writeResponseError(w, http.StatusTooManyRequests, "rate limit exceeded", "rate_limit_error", "", apierror.CodeRateLimitExceeded)
}

// writeChatCompletionConcurrencyLimit 写入聊天接口的并发拒绝错误。
func writeChatCompletionConcurrencyLimit(w http.ResponseWriter) {
	setRetryAfter(w, time.Second)
	writeChatCompletionError(w, http.StatusTooManyRequests, "concurrency limit exceeded", "rate_limit_error", "", apierror.CodeConcurrencyLimitExceeded)
}

// writeResponseConcurrencyLimit 写入 Responses 接口的并发拒绝错误。
func writeResponseConcurrencyLimit(w http.ResponseWriter) {
	setRetryAfter(w, time.Second)
	writeResponseError(w, http.StatusTooManyRequests, "concurrency limit exceeded", "rate_limit_error", "", apierror.CodeConcurrencyLimitExceeded)
}
