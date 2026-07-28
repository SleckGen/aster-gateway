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

// chatCompletionErrorEnvelope 保留聊天契约测试使用的公共错误顶层类型名称。
type chatCompletionErrorEnvelope = openAIErrorEnvelope

// chatCompletionErrorBody 保留聊天契约测试使用的公共错误正文字段类型名称。
type chatCompletionErrorBody = openAIErrorBody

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
	// 复用公共 SSE 转发流程，并通过闭包绑定聊天请求和渠道。
	relayOpenAIEventStream(
		w,
		r,
		logger,
		"chat_completions",
		func(ctx context.Context) (*openaiupstream.EventStream, error) {
			// 具体协议入口负责验证 Chat Completions 请求并打开固定上游路径。
			return openAIClient.CreateChatCompletionStream(ctx, channel, chatRequest)
		},
		knownChatCompletionErrorParam,
		streamWriteTimeout,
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
	// 保留既有测试入口并委托给公共 OpenAI SSE 写入器。
	return writeOpenAIStreamEvent(ctx, w, controller, event, writeTimeout)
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

// writeChatCompletionChannelError 把唯一渠道选择错误映射为固定 503。
func writeChatCompletionChannelError(w http.ResponseWriter, logger *slog.Logger, err error) {
	// 复用公共渠道映射，并使用固定操作名区分日志来源。
	writeOpenAIChannelError(
		w,
		logger,
		"chat_completions",
		err,
		knownChatCompletionErrorParam,
	)
}

// writeChatCompletionUpstreamError 把上游失败映射为稳定公共错误。
func writeChatCompletionUpstreamError(w http.ResponseWriter, logger *slog.Logger, err error) {
	// 复用公共上游分类，并使用固定操作名区分日志来源。
	writeOpenAIUpstreamError(
		w,
		logger,
		"chat_completions",
		err,
		knownChatCompletionErrorParam,
	)
}

// chatCompletionUpstreamStatus 返回可以安全记录的上游 HTTP 状态。
func chatCompletionUpstreamStatus(upstreamErr *openaiupstream.Error) int {
	// 保留既有测试辅助名称并委托给公共实现。
	return openAIUpstreamStatus(upstreamErr)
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
	// 双重白名单防止未来调用方把请求控制的任意字段名反射到响应。
	switch name {
	case "model", "messages", "stream", "stream_options":
		return true
	default:
		return false
	}
}
