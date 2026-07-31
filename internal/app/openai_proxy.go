package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"aster-gateway/internal/httpx"
	"aster-gateway/internal/routing"
)

// openAIStreamOpener 打开一次已经完成路由和首事件预读的兼容事件流。
type openAIStreamOpener func(context.Context) (*routing.Stream, error)

// openAIStreamObserver 在事件写入下游前执行内部计量等生命周期动作。
type openAIStreamObserver func(*routing.Stream, routing.StreamEvent) error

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
	observer openAIStreamObserver,
) {
	// 1. 打开上游流；响应头、状态或媒体类型错误仍可返回标准 JSON。
	stream, err := openStream(r.Context())
	if err != nil {
		if errors.Is(err, context.Canceled) || r.Context().Err() != nil {
			return
		}
		writeOpenAIRoutingError(w, logger, operation, err, knownParam)
		return
	}
	defer stream.Close()

	// 2. 只设置固定安全响应头，不复制任何上游响应头或 hop-by-hop 字段。
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("X-Accel-Buffering", "no")
	controller := http.NewResponseController(w)
	committed := false

	// 3. 每个事件先供内部观察；隐藏事件不提交响应，但仍参与累计用量结算。
	for {
		event, err := stream.Next()
		if err != nil {
			if !committed && !errors.Is(err, context.Canceled) && r.Context().Err() == nil {
				writeOpenAIRoutingError(w, logger, operation, err, knownParam)
				return
			}
			logOpenAIStreamTermination(logger, r, operation, err)
			return
		}
		if observer != nil {
			if err := observer(stream, event); err != nil {
				if !committed {
					writeOpenAIRoutingError(w, logger, operation, err, knownParam)
					return
				}
				logOpenAIStreamTermination(logger, r, operation, err)
				return
			}
		}
		if event.Suppress {
			continue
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
		committed = true
		if event.Done {
			// 4. 终止确认严格位于下游写入成功之后；写入失败由延迟 Close 中性放弃。
			stream.AcknowledgeTerminal()
			return
		}
	}
}

// writeOpenAIStreamEvent 写入一个完整事件并立即刷新连接。
func writeOpenAIStreamEvent(
	ctx context.Context,
	w http.ResponseWriter,
	controller *http.ResponseController,
	event routing.StreamEvent,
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

	// 2. 路由错误只记录稳定分类，不写入底层错误文本或 SSE 内容。
	switch {
	case errors.Is(err, routing.ErrTimeout):
		logger.Warn("model stream timed out", "operation", operation)
	case errors.Is(err, routing.ErrInvalidResponse):
		logger.Warn("model stream returned invalid response", "operation", operation)
	case errors.Is(err, routing.ErrUnavailable):
		logger.Warn("model stream became unavailable", "operation", operation)
	default:
		logger.Debug("model stream client connection closed", "operation", operation)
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

// writeOpenAIRoutingError 把路由失败映射为稳定的 OpenAI 兼容公共错误。
func writeOpenAIRoutingError(
	w http.ResponseWriter,
	logger *slog.Logger,
	operation string,
	err error,
	knownParam func(string) bool,
) {
	// 1. 仅从路由错误读取经过白名单约束的固定字段名。
	paramName := ""
	var routingErr *routing.Error
	if errors.As(err, &routingErr) {
		paramName = routingErr.Param
	}

	// 2. 每个稳定分类只使用固定状态、文案和日志，不转发底层错误或上游正文。
	switch {
	case errors.Is(err, routing.ErrInvalidRequest):
		logger.Debug("model request was rejected locally", "operation", operation)
		writeOpenAICompatibleError(
			w,
			http.StatusBadRequest,
			"invalid request body",
			"invalid_request_error",
			paramName,
			"invalid_request",
			knownParam,
		)
	case errors.Is(err, routing.ErrProviderRejected):
		logger.Warn("provider rejected public request", "operation", operation)
		writeOpenAICompatibleError(
			w,
			http.StatusBadRequest,
			"provider rejected the request",
			"invalid_request_error",
			paramName,
			"provider_rejected_request",
			knownParam,
		)
	case errors.Is(err, routing.ErrAuthentication):
		logger.Warn(
			"provider authentication failed",
			"operation",
			operation,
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
	case errors.Is(err, routing.ErrRateLimited):
		logger.Warn(
			"provider request was rate limited",
			"operation",
			operation,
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
	case errors.Is(err, routing.ErrTimeout):
		logger.Warn(
			"provider request timed out",
			"operation",
			operation,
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
	case errors.Is(err, routing.ErrNoAvailableChannel):
		logger.Warn(
			"provider has no available channel",
			"operation",
			operation,
		)
		writeOpenAICompatibleError(
			w,
			http.StatusServiceUnavailable,
			"provider is unavailable",
			"api_error",
			"",
			"provider_unavailable",
			knownParam,
		)
	case errors.Is(err, routing.ErrUnavailable):
		logger.Warn(
			"provider request is unavailable",
			"operation",
			operation,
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
	case errors.Is(err, routing.ErrInvalidResponse):
		logger.Warn(
			"provider returned an invalid response",
			"operation",
			operation,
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
		logger.Error("model routing request failed", "operation", operation)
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
