package app

import (
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"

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

// registerChatCompletionRoutes 注册非流式 Chat Completions 公共接口。
func registerChatCompletionRoutes(
	mux *http.ServeMux,
	logger *slog.Logger,
	tokenService *apitoken.Service,
	channelService *provider.Service,
	openAIClient *openaiupstream.Client,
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

		// 7. 上游客户端替换 Authorization 并只执行一次非流式请求。
		response, err := openAIClient.CreateChatCompletion(r.Context(), channel, chatRequest)
		if err != nil {
			writeChatCompletionUpstreamError(w, logger, err)
			return
		}

		// 8. 响应已经完整缓冲和校验，可以安全提交 200。
		httpx.WriteRawJSON(w, http.StatusOK, response)
	})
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

// limitChatCompletionBody 在访问日志包装前限制公共聊天请求正文。
func limitChatCompletionBody(next http.Handler) http.Handler {
	// 返回闭包以便 MaxBytesReader 看到原始 net/http ResponseWriter。
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 只限制精确公共路径；其他管理接口继续使用各自的严格解码边界。
		if r.URL.Path == "/v1/chat/completions" && r.Body != nil {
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
