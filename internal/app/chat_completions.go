package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"time"

	"aster-gateway/internal/abuse"
	"aster-gateway/internal/apitoken"
	"aster-gateway/internal/httpx"
	"aster-gateway/internal/modelapi"
	"aster-gateway/internal/routing"
	openaiupstream "aster-gateway/internal/upstream/openai"
	"aster-gateway/internal/usage"
)

// chatCompletionErrorEnvelope 保留聊天契约测试使用的公共错误顶层类型名称。
type chatCompletionErrorEnvelope = openAIErrorEnvelope

// chatCompletionErrorBody 保留聊天契约测试使用的公共错误正文字段类型名称。
type chatCompletionErrorBody = openAIErrorBody

// registerChatCompletionRoutes 注册非流式和 SSE 流式 Chat Completions 公共接口。
func registerChatCompletionRoutes(
	mux *http.ServeMux,
	logger *slog.Logger,
	tokenService *apitoken.Service,
	usageService *usage.Service,
	router *routing.Service,
	controls *abuse.Controls,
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
		if tokenService == nil || usageService == nil || router == nil {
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
		// 3. 来源限速在令牌验证前生效，降低无效令牌枚举成本。
		if controls != nil {
			decision := controls.AllowModelIP(requestSourceIP(r))
			if !decision.Allowed {
				writeChatCompletionRateLimit(w, decision.RetryAfter)
				return
			}
		}

		// 4. 严格提取并验证下游 API Token；无效令牌不会读取提示词正文。
		token, ok := bearerToken(r.Header.Get("Authorization"))
		if !ok {
			writeChatCompletionAuthenticationError(w)
			return
		}
		principal, err := tokenService.Verify(r.Context(), token)
		if err != nil {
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
		setAuditAPIToken(r, principal.TokenID, principal.UserID)
		// 有效令牌限速与并发许可均在读取正文和建立额度预留前完成。
		if controls != nil {
			decision := controls.AllowModelToken(principal.TokenID)
			if !decision.Allowed {
				writeChatCompletionRateLimit(w, decision.RetryAfter)
				return
			}
			release, allowed := controls.AcquireModel(principal.TokenID)
			if !allowed {
				writeChatCompletionConcurrencyLimit(w)
				return
			}
			defer release()
		}

		// 5. 公共兼容接口只接收 JSON 媒体类型。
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
		chatRequest, err := routing.ParseChatRequest(body)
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
			var conversionErr *modelapi.ConversionError
			if errors.As(err, &conversionErr) {
				writeChatCompletionError(
					w,
					http.StatusBadRequest,
					conversionErr.Message,
					"invalid_request_error",
					conversionErr.Param,
					string(conversionErr.Code),
				)
				return
			}
			var routingErr *routing.Error
			if errors.As(err, &routingErr) {
				writeChatCompletionRoutingError(w, logger, routingErr)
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
		// 6. 在任何上游尝试前原子预留本次请求声明的最大输出额度。
		accounting, err := newUsageLifecycle(
			r.Context(),
			usageService,
			principal,
			usage.OperationChatCompletions,
			chatRequest.MaxOutputTokens(),
		)
		if err != nil {
			writeUsageReservationError(
				w,
				logger,
				err,
				"max_completion_tokens",
				writeChatCompletionError,
			)
			return
		}
		defer accounting.releaseDeferred(logger)

		// 7. 流式请求交给路由服务完成候选选择、累计用量结算和逐事件写入。
		if chatRequest.Streaming() {
			relayChatCompletionStream(
				w,
				r,
				logger,
				router,
				chatRequest,
				streamWriteTimeout,
				accounting,
			)
			return
		}

		// 8. 非流式请求只接受同时通过协议和累计用量校验的最终成功结果。
		result, err := router.CreateChatCompletionResult(r.Context(), chatRequest)
		if err != nil {
			if errors.Is(err, context.Canceled) || r.Context().Err() != nil {
				return
			}
			writeChatCompletionRoutingError(w, logger, err)
			return
		}
		if err := accounting.settle(r.Context(), result); err != nil {
			logger.Error("chat completion usage settlement failed", "error", err)
			writeChatCompletionError(w, http.StatusInternalServerError, "gateway request failed", "api_error", "", "internal_error")
			return
		}

		// 9. 响应在用量提交成功后才写出，避免成功结果脱离额度账本。
		httpx.WriteRawJSON(w, http.StatusOK, result.Body)
	})
}

// relayChatCompletionStream 预读首事件后逐事件刷新到下游客户端。
func relayChatCompletionStream(
	w http.ResponseWriter,
	r *http.Request,
	logger *slog.Logger,
	router *routing.Service,
	chatRequest routing.ChatRequest,
	streamWriteTimeout time.Duration,
	accounting *usageLifecycle,
) {
	// 1. 复用公共 SSE 转发流程，并通过闭包绑定已经完成命名空间解析的请求。
	relayOpenAIEventStream(
		w,
		r,
		logger,
		"chat_completions",
		func(ctx context.Context) (*routing.Stream, error) {
			// 2. 路由服务只在下游提交前切换候选，返回后固定使用选中的唯一上游流。
			return router.CreateChatCompletionStream(ctx, chatRequest)
		},
		knownChatCompletionErrorParam,
		streamWriteTimeout,
		accounting.observeStream,
	)
}

// writeChatCompletionStreamEvent 写入一个完整事件并立即刷新连接。
func writeChatCompletionStreamEvent(
	ctx context.Context,
	w http.ResponseWriter,
	controller *http.ResponseController,
	event openaiupstream.ChatCompletionStreamEvent,
	writeTimeout time.Duration,
) error {
	// 1. 保留既有测试入口，并把 OpenAI 名义事件转换为公共路由事件。
	return writeOpenAIStreamEvent(
		ctx,
		w,
		controller,
		routing.StreamEvent{Bytes: event.Bytes, Done: event.Done},
		writeTimeout,
	)
}

// logChatCompletionStreamTermination 记录不包含请求或事件内容的固定流结束分类。
func logChatCompletionStreamTermination(
	logger *slog.Logger,
	r *http.Request,
	err error,
) {
	// 保留既有聊天入口名称并使用固定操作标签。
	logOpenAIStreamTermination(logger, r, "chat_completions", err)
}

// writeChatCompletionAuthenticationError 写入统一的下游 API Token 认证失败。
func writeChatCompletionAuthenticationError(w http.ResponseWriter) {
	// 复用公共 OpenAI 错误写入器，并应用聊天字段白名单。
	writeOpenAIAuthenticationError(w, knownChatCompletionErrorParam)
}

// writeChatCompletionRoutingError 把路由和上游失败映射为稳定公共错误。
func writeChatCompletionRoutingError(w http.ResponseWriter, logger *slog.Logger, err error) {
	// 1. 复用公共路由分类，并使用固定操作名区分日志来源。
	writeOpenAIRoutingError(
		w,
		logger,
		"chat_completions",
		err,
		knownChatCompletionErrorParam,
	)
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
	// 保留既有聊天入口名称并应用聊天字段白名单。
	writeOpenAICompatibleError(
		w,
		status,
		message,
		errorType,
		paramName,
		code,
		knownChatCompletionErrorParam,
	)
}

// prepareOpenAIModelRequest 清除模型路由的请求级写时限并限制请求正文。
func prepareOpenAIModelRequest(next http.Handler) http.Handler {
	// 返回闭包以便连接控制器和 MaxBytesReader 看到原始 net/http ResponseWriter。
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 只处理精确公共模型路径；管理接口继续使用服务器级时限和各自解码边界。
		isModelRequest := r.URL.Path == "/v1/chat/completions" ||
			r.URL.Path == "/v1/responses"
		if isModelRequest && r.Body != nil {
			// 1. 在服务器绝对 WriteTimeout 到期前立即清除，后续只限制每次实际写入。
			_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
			// 2. 根据精确端点选择协议自己的正文上限，避免未来调整时相互耦合。
			maxRequestBytes := openaiupstream.MaxChatCompletionRequestBytes
			if r.URL.Path == "/v1/responses" {
				maxRequestBytes = openaiupstream.MaxResponseRequestBytes
			}
			r.Body = http.MaxBytesReader(
				w,
				r.Body,
				maxRequestBytes,
			)
		}
		next.ServeHTTP(w, r)
	})
}

// knownChatCompletionErrorParam 判断字段名是否可以安全公开。
func knownChatCompletionErrorParam(name string) bool {
	// 1. 白名单覆盖 OpenAI 最低校验与 modelapi 严格转换会返回的固定顶层字段。
	switch name {
	case "model",
		"messages",
		"max_completion_tokens",
		"max_tokens",
		"stream",
		"stream_options",
		"temperature",
		"top_p",
		"stop",
		"n",
		"tools",
		"tool_choice",
		"parallel_tool_calls",
		"metadata",
		"logprobs",
		"top_logprobs",
		"audio",
		"modalities",
		"response_format",
		"prediction",
		"web_search_options",
		"service_tier":
		return true
	default:
		// 2. 未知字段名仍编码为 null，不能把调用方控制的键名反射到响应。
		return false
	}
}
