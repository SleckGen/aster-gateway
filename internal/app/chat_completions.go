package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"time"

	"aster-gateway/internal/apitoken"
	"aster-gateway/internal/httpx"
	"aster-gateway/internal/provider"
	openaiupstream "aster-gateway/internal/upstream/openai"
)

// chatCompletionErrorEnvelope 是兼容 OpenAI 客户端的错误响应顶层结构。
type chatCompletionErrorEnvelope struct {
	// Error 保存稳定且经过脱敏的公开错误。
	Error chatCompletionErrorBody `json:"error"`
}

// chatCompletionErrorBody 定义公共模型接口的错误字段。
type chatCompletionErrorBody struct {
	// Message 是不包含内部实现、凭据或请求正文的公开说明。
	Message string `json:"message"`
	// Type 是兼容客户端用于错误分类的类型。
	Type string `json:"type"`
	// Param 是关联的请求参数；非字段错误编码为 null。
	Param *string `json:"param"`
	// Code 是供调用方稳定判断的网关错误码。
	Code string `json:"code"`
}

// registerChatCompletionRoutes 注册非流式和 SSE 流式 Chat Completions 公共接口。
func registerChatCompletionRoutes(
	mux *http.ServeMux,
	logger *slog.Logger,
	tokenService *apitoken.Service,
	channelService *provider.Service,
	openAIClient *openaiupstream.Client,
	streamWriteTimeout time.Duration,
) {
	// 单一路由自行处理方法错误，以保持公共模型接口的 OpenAI 错误形状。
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		// 1. 所有聊天成功和错误响应都禁止缓存。
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeChatCompletionError(
				w,
				http.StatusMethodNotAllowed,
				"method not allowed",
				"invalid_request_error",
				"",
				"method_not_allowed",
			)
			return
		}

		// 2. 关键依赖缺失时返回脱敏服务错误。
		if tokenService == nil || channelService == nil || openAIClient == nil {
			logger.Error("chat completion dependencies are unavailable")
			writeChatCompletionError(
				w,
				http.StatusServiceUnavailable,
				"gateway is unavailable",
				"api_error",
				"",
				"gateway_unavailable",
			)
			return
		}

		// 3. 严格提取并验证下游 API Token；无效令牌不会读取提示词正文。
		token, ok := bearerToken(r.Header.Get("Authorization"))
		if !ok {
			writeChatCompletionAuthenticationError(w)
			return
		}
		if _, err := tokenService.Verify(r.Context(), token); err != nil {
			if errors.Is(err, apitoken.ErrInvalidAPIToken) {
				writeChatCompletionAuthenticationError(w)
				return
			}
			logger.Error("chat completion API token verification failed", "error", err)
			writeChatCompletionError(
				w,
				http.StatusInternalServerError,
				"gateway request failed",
				"api_error",
				"",
				"internal_error",
			)
			return
		}

		// 4. 公共兼容接口只接收 JSON 媒体类型。
		mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mediaType != "application/json" {
			writeChatCompletionError(
				w,
				http.StatusUnsupportedMediaType,
				"content type must be application/json",
				"invalid_request_error",
				"",
				"unsupported_media_type",
			)
			return
		}

		// 5. 正文已经由最外层中间件设置硬上限，可以安全完整读取。
		body, err := io.ReadAll(r.Body)
		if err != nil {
			var maxBytesErr *http.MaxBytesError
			if errors.As(err, &maxBytesErr) {
				writeChatCompletionError(
					w,
					http.StatusRequestEntityTooLarge,
					"request body exceeds the allowed size",
					"invalid_request_error",
					"",
					"request_too_large",
				)
				return
			}
			writeChatCompletionError(
				w,
				http.StatusBadRequest,
				"invalid request body",
				"invalid_request_error",
				"",
				"invalid_request",
			)
			return
		}
		chatRequest, err := openaiupstream.ParseChatCompletionRequest(body)
		if err != nil {
			var validationErr *openaiupstream.ChatCompletionValidationError
			if errors.As(err, &validationErr) {
				writeChatCompletionError(
					w,
					http.StatusBadRequest,
					validationErr.Message,
					"invalid_request_error",
					validationErr.Param,
					validationErr.Code,
				)
				return
			}
			logger.Error("chat completion request parsing failed", "error", err)
			writeChatCompletionError(
				w,
				http.StatusBadRequest,
				"invalid request body",
				"invalid_request_error",
				"",
				"invalid_request",
			)
			return
		}

		// 6. 正式路由实现前只允许唯一启用的 OpenAI 渠道。
		channel, err := channelService.ResolveSoleActive(r.Context(), provider.KindOpenAI)
		if err != nil {
			writeChatCompletionChannelError(w, logger, err)
			return
		}

		// 7. 流式请求进入逐事件转发分支，并在该分支内管理完整连接生命周期。
		if chatRequest.Streaming() {
			relayChatCompletionStream(
				w,
				r,
				logger,
				openAIClient,
				channel,
				chatRequest,
				streamWriteTimeout,
			)
			return
		}

		// 8. 非流式客户端替换 Authorization 并只执行一次完整请求。
		response, err := openAIClient.CreateChatCompletion(r.Context(), channel, chatRequest)
		if err != nil {
			writeChatCompletionUpstreamError(w, logger, err)
			return
		}

		// 9. 非流式响应已经完整缓冲和校验，可以安全提交 200。
		httpx.WriteRawJSON(w, http.StatusOK, response)
	})
}

// relayChatCompletionStream 预读首事件后逐事件刷新到下游客户端。
func relayChatCompletionStream(
	w http.ResponseWriter,
	r *http.Request,
	logger *slog.Logger,
	openAIClient *openaiupstream.Client,
	channel provider.ResolvedChannel,
	chatRequest openaiupstream.ChatCompletionRequest,
	streamWriteTimeout time.Duration,
) {
	// 1. 打开上游流；响应头、状态或媒体类型错误仍可返回标准 JSON。
	stream, err := openAIClient.CreateChatCompletionStream(r.Context(), channel, chatRequest)
	if err != nil {
		if errors.Is(err, context.Canceled) || r.Context().Err() != nil {
			return
		}
		writeChatCompletionUpstreamError(w, logger, err)
		return
	}
	defer stream.Close()

	// 2. 在提交下游 200 前预读并校验首个完整事件。
	event, err := stream.Next()
	if err != nil {
		if errors.Is(err, context.Canceled) || r.Context().Err() != nil {
			return
		}
		writeChatCompletionUpstreamError(w, logger, err)
		return
	}

	// 3. 只设置固定安全响应头，不复制任何上游响应头或 hop-by-hop 字段。
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("X-Accel-Buffering", "no")
	controller := http.NewResponseController(w)

	// 4. 首个事件写入并刷新后 HTTP 状态即固定为 200。
	if err := writeChatCompletionStreamEvent(
		r.Context(),
		w,
		controller,
		event,
		streamWriteTimeout,
	); err != nil {
		logChatCompletionStreamTermination(logger, r, err)
		return
	}
	if event.Done {
		return
	}

	// 5. 后续事件只能继续 SSE 或结束连接，绝不在已提交响应中写入 JSON 错误。
	for {
		event, err = stream.Next()
		if err != nil {
			logChatCompletionStreamTermination(logger, r, err)
			return
		}
		if err := writeChatCompletionStreamEvent(
			r.Context(),
			w,
			controller,
			event,
			streamWriteTimeout,
		); err != nil {
			logChatCompletionStreamTermination(logger, r, err)
			return
		}
		if event.Done {
			return
		}
	}
}

// writeChatCompletionStreamEvent 写入一个完整事件并立即刷新连接。
func writeChatCompletionStreamEvent(
	ctx context.Context,
	w http.ResponseWriter,
	controller *http.ResponseController,
	event openaiupstream.ChatCompletionStreamEvent,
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
	// 事件刷新完成后立即清除绝对时限，使下一段合法空闲时间不会继承本次写入期限。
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
	// 4. Flush 与前面的正文写入共享同一时限，保证完整事件及时到达客户端。
	return controller.Flush()
}

// logChatCompletionStreamTermination 记录不包含请求或事件内容的固定流结束分类。
func logChatCompletionStreamTermination(
	logger *slog.Logger,
	r *http.Request,
	err error,
) {
	// 客户端主动取消或写连接关闭属于正常生命周期，只保留 debug 诊断。
	if r.Context().Err() != nil || errors.Is(err, context.Canceled) {
		logger.Debug("chat completion stream client disconnected")
		return
	}
	// 上游错误只记录稳定分类，不写入底层错误文本或 SSE 内容。
	switch {
	case errors.Is(err, openaiupstream.ErrTimeout):
		logger.Warn("OpenAI chat completion stream timed out")
	case errors.Is(err, openaiupstream.ErrInvalidResponse):
		logger.Warn("OpenAI chat completion stream returned invalid response")
	case errors.Is(err, openaiupstream.ErrUnavailable):
		logger.Warn("OpenAI chat completion stream became unavailable")
	default:
		logger.Debug("chat completion stream client connection closed")
	}
}

// writeChatCompletionAuthenticationError 写入统一的下游 API Token 认证失败。
func writeChatCompletionAuthenticationError(w http.ResponseWriter) {
	// WWW-Authenticate 允许标准 HTTP 客户端识别 Bearer 认证挑战。
	w.Header().Set("WWW-Authenticate", "Bearer")
	writeChatCompletionError(
		w,
		http.StatusUnauthorized,
		"invalid API key",
		"invalid_request_error",
		"",
		"invalid_api_key",
	)
}

// writeChatCompletionChannelError 把唯一渠道选择错误映射为固定 503。
func writeChatCompletionChannelError(w http.ResponseWriter, logger *slog.Logger, err error) {
	// 没有渠道和多个渠道对调用方使用相同结果，歧义原因只进入服务端日志。
	switch {
	case errors.Is(err, provider.ErrNoActiveChannel):
		logger.Warn("chat completion has no active OpenAI channel")
	case errors.Is(err, provider.ErrAmbiguousActiveChannels):
		logger.Warn("chat completion has multiple active OpenAI channels")
	default:
		logger.Error("chat completion channel resolution failed", "error", err)
	}
	writeChatCompletionError(
		w,
		http.StatusServiceUnavailable,
		"provider is unavailable",
		"api_error",
		"",
		"provider_unavailable",
	)
}

// writeChatCompletionUpstreamError 把上游失败映射为稳定公共错误。
func writeChatCompletionUpstreamError(w http.ResponseWriter, logger *slog.Logger, err error) {
	// upstreamErr 只包含经过字符和长度限制的安全诊断字段。
	var upstreamErr *openaiupstream.Error
	_ = errors.As(err, &upstreamErr)

	// 先识别除认证和限流外的上游 4xx，因为它们表示模型或参数被拒绝。
	if upstreamErr != nil &&
		upstreamErr.StatusCode >= http.StatusBadRequest &&
		upstreamErr.StatusCode < http.StatusInternalServerError &&
		upstreamErr.StatusCode != http.StatusUnauthorized &&
		upstreamErr.StatusCode != http.StatusForbidden &&
		upstreamErr.StatusCode != http.StatusTooManyRequests {
		logger.Warn("OpenAI rejected chat completion request", "status", upstreamErr.StatusCode)
		writeChatCompletionError(
			w,
			http.StatusBadRequest,
			"provider rejected the request",
			"invalid_request_error",
			"",
			"provider_rejected_request",
		)
		return
	}

	// 其余稳定分类使用固定状态和文案，不转发上游错误正文。
	switch {
	case errors.Is(err, openaiupstream.ErrAuthentication):
		logger.Warn("OpenAI chat completion authentication failed", "status", chatCompletionUpstreamStatus(upstreamErr))
		writeChatCompletionError(
			w,
			http.StatusBadGateway,
			"provider authentication failed",
			"api_error",
			"",
			"provider_authentication_failed",
		)
	case errors.Is(err, openaiupstream.ErrRateLimited):
		logger.Warn("OpenAI chat completion rate limited", "status", chatCompletionUpstreamStatus(upstreamErr))
		writeChatCompletionError(
			w,
			http.StatusTooManyRequests,
			"provider rate limited the request",
			"rate_limit_error",
			"",
			"provider_rate_limited",
		)
	case errors.Is(err, openaiupstream.ErrTimeout):
		logger.Warn("OpenAI chat completion timed out", "status", chatCompletionUpstreamStatus(upstreamErr))
		writeChatCompletionError(
			w,
			http.StatusGatewayTimeout,
			"provider request timed out",
			"api_error",
			"",
			"provider_timeout",
		)
	case errors.Is(err, openaiupstream.ErrUnavailable):
		logger.Warn("OpenAI chat completion unavailable", "status", chatCompletionUpstreamStatus(upstreamErr))
		writeChatCompletionError(
			w,
			http.StatusBadGateway,
			"provider is unavailable",
			"api_error",
			"",
			"provider_unavailable",
		)
	case errors.Is(err, openaiupstream.ErrInvalidResponse):
		logger.Warn("OpenAI chat completion returned invalid response", "status", chatCompletionUpstreamStatus(upstreamErr))
		writeChatCompletionError(
			w,
			http.StatusBadGateway,
			"provider returned an invalid response",
			"api_error",
			"",
			"provider_invalid_response",
		)
	default:
		logger.Error("OpenAI chat completion failed")
		writeChatCompletionError(
			w,
			http.StatusInternalServerError,
			"gateway request failed",
			"api_error",
			"",
			"internal_error",
		)
	}
}

// chatCompletionUpstreamStatus 返回可以安全记录的上游 HTTP 状态。
func chatCompletionUpstreamStatus(upstreamErr *openaiupstream.Error) int {
	// 网络错误没有上游状态，统一记录为零。
	if upstreamErr == nil {
		return 0
	}
	return upstreamErr.StatusCode
}

// writeChatCompletionError 写入 OpenAI 形状的脱敏错误对象。
func writeChatCompletionError(
	w http.ResponseWriter,
	status int,
	message string,
	errorType string,
	paramName string,
	code string,
) {
	// param 仅在字段错误时指向固定字段名，其他错误编码为 JSON null。
	var param *string
	if knownChatCompletionErrorParam(paramName) {
		param = &paramName
	}
	httpx.WriteJSON(w, status, chatCompletionErrorEnvelope{
		Error: chatCompletionErrorBody{
			Message: message,
			Type:    errorType,
			Param:   param,
			Code:    code,
		},
	})
}

// prepareChatCompletionRequest 清除聊天路由的请求级写时限并限制请求正文。
func prepareChatCompletionRequest(next http.Handler) http.Handler {
	// 返回闭包以便连接控制器和 MaxBytesReader 看到原始 net/http ResponseWriter。
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 只处理精确公共路径；其他管理接口继续使用服务器级时限和各自解码边界。
		if r.URL.Path == "/v1/chat/completions" && r.Body != nil {
			// 1. 在服务器绝对 WriteTimeout 到期前立即清除，后续只限制每次实际写入。
			_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
			// 2. 无论流式或非流式，请求正文都使用相同的 16 MiB 硬上限。
			r.Body = http.MaxBytesReader(
				w,
				r.Body,
				openaiupstream.MaxChatCompletionRequestBytes,
			)
		}
		next.ServeHTTP(w, r)
	})
}

// knownChatCompletionErrorParam 判断字段名是否可以安全公开。
func knownChatCompletionErrorParam(name string) bool {
	// 双重白名单防止未来调用方把请求控制的任意字段名反射到响应。
	switch name {
	case "model", "messages", "stream", "stream_options":
		return true
	default:
		return false
	}
}
