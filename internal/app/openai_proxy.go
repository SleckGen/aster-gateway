package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"aster-gateway/internal/httpx"
	"aster-gateway/internal/provider"
	openaiupstream "aster-gateway/internal/upstream/openai"
)

// openAIStreamOpener 打开一次经过具体协议请求校验的上游事件流。
type openAIStreamOpener func(context.Context) (*openaiupstream.EventStream, error)

// openAIErrorEnvelope 是兼容 OpenAI 客户端的公开错误响应顶层结构。
type openAIErrorEnvelope struct {
	// Error 保存稳定且经过脱敏的公开错误。
	Error openAIErrorBody `json:"error"`
}

// openAIErrorBody 定义公共 OpenAI 兼容接口的错误字段。
type openAIErrorBody struct {
	// Message 是不包含内部实现、凭据或请求正文的公开说明。
	Message string `json:"message"`
	// Type 是兼容客户端用于错误分类的类型。
	Type string `json:"type"`
	// Param 是关联的请求参数；非字段错误编码为 null。
	Param *string `json:"param"`
	// Code 是供调用方稳定判断的网关错误码。
	Code string `json:"code"`
}

// relayOpenAIEventStream 预读首事件后逐事件刷新到下游客户端。
func relayOpenAIEventStream(
	w http.ResponseWriter,
	r *http.Request,
	logger *slog.Logger,
	operation string,
	openStream openAIStreamOpener,
	knownParam func(string) bool,
	streamWriteTimeout time.Duration,
) {
	// 1. 打开上游流；响应头、状态或媒体类型错误仍可返回标准 JSON。
	stream, err := openStream(r.Context())
	if err != nil {
		if errors.Is(err, context.Canceled) || r.Context().Err() != nil {
			return
		}
		writeOpenAIUpstreamError(w, logger, operation, err, knownParam)
		return
	}
	defer stream.Close()

	// 2. 在提交下游 200 前预读并校验首个完整事件。
	event, err := stream.Next()
	if err != nil {
		if errors.Is(err, context.Canceled) || r.Context().Err() != nil {
			return
		}
		writeOpenAIUpstreamError(w, logger, operation, err, knownParam)
		return
	}

	// 3. 只设置固定安全响应头，不复制任何上游响应头或 hop-by-hop 字段。
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("X-Accel-Buffering", "no")
	controller := http.NewResponseController(w)

	// 4. 首个事件写入并刷新后 HTTP 状态即固定为 200。
	if err := writeOpenAIStreamEvent(
		r.Context(),
		w,
		controller,
		event,
		streamWriteTimeout,
	); err != nil {
		logOpenAIStreamTermination(logger, r, operation, err)
		return
	}
	if event.Done {
		return
	}

	// 5. 后续事件只能继续 SSE 或结束连接，绝不在已提交响应中写入 JSON 错误。
	for {
		event, err = stream.Next()
		if err != nil {
			logOpenAIStreamTermination(logger, r, operation, err)
			return
		}
		if err := writeOpenAIStreamEvent(
			r.Context(),
			w,
			controller,
			event,
			streamWriteTimeout,
		); err != nil {
			logOpenAIStreamTermination(logger, r, operation, err)
			return
		}
		if event.Done {
			return
		}
	}
}

// writeOpenAIStreamEvent 写入一个完整事件并立即刷新连接。
func writeOpenAIStreamEvent(
	ctx context.Context,
	w http.ResponseWriter,
	controller *http.ResponseController,
	event openaiupstream.StreamEvent,
	writeTimeout time.Duration,
) error {
	// 1. 写入前重新确认下游连接仍然有效。
	if err := ctx.Err(); err != nil {
		return err
	}

	// 2. 每个事件单独设置写截止时间，避免慢客户端无限占用连接。
	deadlineManaged := false
	if writeTimeout > 0 {
		writeDeadline := time.Now().Add(writeTimeout)
		err := controller.SetWriteDeadline(writeDeadline)
		if err == nil {
			deadlineManaged = true
		} else if !errors.Is(err, http.ErrNotSupported) {
			return err
		}
	}
	// 事件刷新完成后立即清除绝对时限，使下一段合法空闲时间不继承本次写入期限。
	if deadlineManaged {
		defer func() {
			_ = controller.SetWriteDeadline(time.Time{})
		}()
	}

	// 3. 只写已经完成校验的完整事件，并识别异常短写。
	written, err := w.Write(event.Bytes)
	if err != nil {
		return err
	}
	if written != len(event.Bytes) {
		return io.ErrShortWrite
	}

	// 4. Flush 与正文写入共享同一时限，保证完整事件及时到达客户端。
	return controller.Flush()
}

// logOpenAIStreamTermination 记录不包含请求或事件内容的固定流结束分类。
func logOpenAIStreamTermination(
	logger *slog.Logger,
	r *http.Request,
	operation string,
	err error,
) {
	// 1. 客户端主动取消或写连接关闭属于正常生命周期，只保留 debug 诊断。
	if r.Context().Err() != nil || errors.Is(err, context.Canceled) {
		logger.Debug("OpenAI stream client disconnected", "operation", operation)
		return
	}

	// 2. 上游错误只记录稳定分类，不写入底层错误文本或 SSE 内容。
	switch {
	case errors.Is(err, openaiupstream.ErrTimeout):
		logger.Warn("OpenAI stream timed out", "operation", operation)
	case errors.Is(err, openaiupstream.ErrInvalidResponse):
		logger.Warn("OpenAI stream returned invalid response", "operation", operation)
	case errors.Is(err, openaiupstream.ErrUnavailable):
		logger.Warn("OpenAI stream became unavailable", "operation", operation)
	default:
		logger.Debug("OpenAI stream client connection closed", "operation", operation)
	}
}

// writeOpenAIAuthenticationError 写入统一的下游 API Token 认证失败。
func writeOpenAIAuthenticationError(
	w http.ResponseWriter,
	knownParam func(string) bool,
) {
	// 1. WWW-Authenticate 允许标准 HTTP 客户端识别 Bearer 认证挑战。
	w.Header().Set("WWW-Authenticate", "Bearer")
	// 2. 认证错误不关联请求字段，并使用固定公开文案。
	writeOpenAICompatibleError(
		w,
		http.StatusUnauthorized,
		"invalid API key",
		"invalid_request_error",
		"",
		"invalid_api_key",
		knownParam,
	)
}

// writeOpenAIChannelError 把唯一渠道选择错误映射为固定 503。
func writeOpenAIChannelError(
	w http.ResponseWriter,
	logger *slog.Logger,
	operation string,
	err error,
	knownParam func(string) bool,
) {
	// 1. 没有渠道和多个渠道对调用方使用相同结果，具体原因只进入固定服务端日志。
	switch {
	case errors.Is(err, provider.ErrNoActiveChannel):
		logger.Warn("OpenAI request has no active channel", "operation", operation)
	case errors.Is(err, provider.ErrAmbiguousActiveChannels):
		logger.Warn("OpenAI request has multiple active channels", "operation", operation)
	default:
		logger.Error("OpenAI channel resolution failed", "operation", operation, "error", err)
	}
	// 2. 公开响应不暴露渠道数量、名称、地址或凭据状态。
	writeOpenAICompatibleError(
		w,
		http.StatusServiceUnavailable,
		"provider is unavailable",
		"api_error",
		"",
		"provider_unavailable",
		knownParam,
	)
}

// writeOpenAIUpstreamError 把上游失败映射为稳定公共错误。
func writeOpenAIUpstreamError(
	w http.ResponseWriter,
	logger *slog.Logger,
	operation string,
	err error,
	knownParam func(string) bool,
) {
	// 1. upstreamErr 只包含经过字符和长度限制的安全诊断字段。
	var upstreamErr *openaiupstream.Error
	_ = errors.As(err, &upstreamErr)

	// 2. 除认证和限流外的上游 4xx 表示模型或请求参数被拒绝。
	if upstreamErr != nil &&
		upstreamErr.StatusCode >= http.StatusBadRequest &&
		upstreamErr.StatusCode < http.StatusInternalServerError &&
		upstreamErr.StatusCode != http.StatusUnauthorized &&
		upstreamErr.StatusCode != http.StatusForbidden &&
		upstreamErr.StatusCode != http.StatusTooManyRequests {
		logger.Warn(
			"OpenAI rejected public request",
			"operation",
			operation,
			"status",
			upstreamErr.StatusCode,
		)
		writeOpenAICompatibleError(
			w,
			http.StatusBadRequest,
			"provider rejected the request",
			"invalid_request_error",
			"",
			"provider_rejected_request",
			knownParam,
		)
		return
	}

	// 3. 其余稳定分类使用固定状态和文案，不转发上游错误正文。
	switch {
	case errors.Is(err, openaiupstream.ErrAuthentication):
		logger.Warn(
			"OpenAI authentication failed",
			"operation",
			operation,
			"status",
			openAIUpstreamStatus(upstreamErr),
		)
		writeOpenAICompatibleError(
			w,
			http.StatusBadGateway,
			"provider authentication failed",
			"api_error",
			"",
			"provider_authentication_failed",
			knownParam,
		)
	case errors.Is(err, openaiupstream.ErrRateLimited):
		logger.Warn(
			"OpenAI request was rate limited",
			"operation",
			operation,
			"status",
			openAIUpstreamStatus(upstreamErr),
		)
		writeOpenAICompatibleError(
			w,
			http.StatusTooManyRequests,
			"provider rate limited the request",
			"rate_limit_error",
			"",
			"provider_rate_limited",
			knownParam,
		)
	case errors.Is(err, openaiupstream.ErrTimeout):
		logger.Warn(
			"OpenAI request timed out",
			"operation",
			operation,
			"status",
			openAIUpstreamStatus(upstreamErr),
		)
		writeOpenAICompatibleError(
			w,
			http.StatusGatewayTimeout,
			"provider request timed out",
			"api_error",
			"",
			"provider_timeout",
			knownParam,
		)
	case errors.Is(err, openaiupstream.ErrUnavailable):
		logger.Warn(
			"OpenAI request is unavailable",
			"operation",
			operation,
			"status",
			openAIUpstreamStatus(upstreamErr),
		)
		writeOpenAICompatibleError(
			w,
			http.StatusBadGateway,
			"provider is unavailable",
			"api_error",
			"",
			"provider_unavailable",
			knownParam,
		)
	case errors.Is(err, openaiupstream.ErrInvalidResponse):
		logger.Warn(
			"OpenAI returned an invalid response",
			"operation",
			operation,
			"status",
			openAIUpstreamStatus(upstreamErr),
		)
		writeOpenAICompatibleError(
			w,
			http.StatusBadGateway,
			"provider returned an invalid response",
			"api_error",
			"",
			"provider_invalid_response",
			knownParam,
		)
	default:
		logger.Error("OpenAI public request failed", "operation", operation)
		writeOpenAICompatibleError(
			w,
			http.StatusInternalServerError,
			"gateway request failed",
			"api_error",
			"",
			"internal_error",
			knownParam,
		)
	}
}

// openAIUpstreamStatus 返回可以安全记录的上游 HTTP 状态。
func openAIUpstreamStatus(upstreamErr *openaiupstream.Error) int {
	// 网络错误没有上游状态，统一记录为零。
	if upstreamErr == nil {
		return 0
	}
	return upstreamErr.StatusCode
}

// writeOpenAICompatibleError 写入 OpenAI 形状的脱敏公共错误对象。
func writeOpenAICompatibleError(
	w http.ResponseWriter,
	status int,
	message string,
	errorType string,
	paramName string,
	code string,
	knownParam func(string) bool,
) {
	// 1. param 只在端点白名单确认字段名称安全时设置。
	var param *string
	if knownParam != nil && knownParam(paramName) {
		param = &paramName
	}
	// 2. 使用统一 JSON 写入器提交固定公开结构。
	httpx.WriteJSON(w, status, openAIErrorEnvelope{
		Error: openAIErrorBody{
			Message: message,
			Type:    errorType,
			Param:   param,
			Code:    code,
		},
	})
}
