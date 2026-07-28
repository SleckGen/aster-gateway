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

// responseOperation 是公共错误和日志使用的固定 Responses 操作标识。
const responseOperation = "responses"

// registerResponseRoutes 注册非流式和 SSE 流式 Responses 创建接口。
func registerResponseRoutes(
	mux *http.ServeMux,
	logger *slog.Logger,
	tokenService *apitoken.Service,
	channelService *provider.Service,
	openAIClient *openaiupstream.Client,
	streamWriteTimeout time.Duration,
) {
	// 单一路由自行处理方法错误，以保持公共接口的 OpenAI 错误形状。
	mux.HandleFunc("/v1/responses", func(w http.ResponseWriter, r *http.Request) {
		// 1. 所有 Responses 成功和错误响应都禁止缓存。
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeResponseError(
				w,
				http.StatusMethodNotAllowed,
				"method not allowed",
				"invalid_request_error",
				"",
				"method_not_allowed",
			)
			return
		}

		// 2. 关键依赖缺失时返回不暴露内部装配信息的固定错误。
		if tokenService == nil || channelService == nil || openAIClient == nil {
			logger.Error("response dependencies are unavailable")
			writeResponseError(
				w,
				http.StatusServiceUnavailable,
				"gateway is unavailable",
				"api_error",
				"",
				"gateway_unavailable",
			)
			return
		}

		// 3. 严格提取并验证下游 API Token；无效令牌不会读取模型输入。
		token, ok := bearerToken(r.Header.Get("Authorization"))
		if !ok {
			writeResponseAuthenticationError(w)
			return
		}
		if _, err := tokenService.Verify(r.Context(), token); err != nil {
			if errors.Is(err, apitoken.ErrInvalidAPIToken) {
				writeResponseAuthenticationError(w)
				return
			}
			logger.Error("response API token verification failed", "error", err)
			writeResponseError(
				w,
				http.StatusInternalServerError,
				"gateway request failed",
				"api_error",
				"",
				"internal_error",
			)
			return
		}

		// 4. 公共兼容接口只接受 JSON 媒体类型。
		mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mediaType != "application/json" {
			writeResponseError(
				w,
				http.StatusUnsupportedMediaType,
				"content type must be application/json",
				"invalid_request_error",
				"",
				"unsupported_media_type",
			)
			return
		}

		// 5. 正文已经由最外层准备器设置硬上限，可以安全完整读取。
		body, err := io.ReadAll(r.Body)
		if err != nil {
			var maxBytesErr *http.MaxBytesError
			if errors.As(err, &maxBytesErr) {
				writeResponseError(
					w,
					http.StatusRequestEntityTooLarge,
					"request body exceeds the allowed size",
					"invalid_request_error",
					"",
					"request_too_large",
				)
				return
			}
			writeResponseError(
				w,
				http.StatusBadRequest,
				"invalid request body",
				"invalid_request_error",
				"",
				"invalid_request",
			)
			return
		}
		responseRequest, err := openaiupstream.ParseResponseRequest(body)
		if err != nil {
			var validationErr *openaiupstream.ResponseValidationError
			if errors.As(err, &validationErr) {
				writeResponseError(
					w,
					http.StatusBadRequest,
					validationErr.Message,
					"invalid_request_error",
					validationErr.Param,
					validationErr.Code,
				)
				return
			}
			logger.Error("response request parsing failed", "error", err)
			writeResponseError(
				w,
				http.StatusBadRequest,
				"invalid request body",
				"invalid_request_error",
				"",
				"invalid_request",
			)
			return
		}

		// 6. 智能路由策略接入前只允许唯一启用的 OpenAI 渠道。
		channel, err := channelService.ResolveSoleActive(r.Context(), provider.KindOpenAI)
		if err != nil {
			writeResponseChannelError(w, logger, err)
			return
		}

		// 7. 流式请求进入语义事件转发分支并管理完整连接生命周期。
		if responseRequest.Streaming() {
			relayResponseStream(
				w,
				r,
				logger,
				openAIClient,
				channel,
				responseRequest,
				streamWriteTimeout,
			)
			return
		}

		// 8. 非流式客户端替换 Authorization 并只执行一次完整上游请求。
		response, err := openAIClient.CreateResponse(r.Context(), channel, responseRequest)
		if err != nil {
			writeResponseUpstreamError(w, logger, err)
			return
		}

		// 9. 非流式响应已经完整缓冲和校验，可以安全提交 200。
		httpx.WriteRawJSON(w, http.StatusOK, response)
	})
}

// relayResponseStream 把 Responses 语义事件流交给公共逐事件转发流程。
func relayResponseStream(
	w http.ResponseWriter,
	r *http.Request,
	logger *slog.Logger,
	openAIClient *openaiupstream.Client,
	channel provider.ResolvedChannel,
	responseRequest openaiupstream.ResponseRequest,
	streamWriteTimeout time.Duration,
) {
	// 1. 使用闭包绑定已经验证的请求与唯一渠道，并打开固定 Responses 上游路径。
	openStream := func(ctx context.Context) (*openaiupstream.EventStream, error) {
		return openAIClient.CreateResponseStream(ctx, channel, responseRequest)
	}
	// 2. 公共流程负责首事件提交边界、逐事件刷新、取消和脱敏结束日志。
	relayOpenAIEventStream(
		w,
		r,
		logger,
		responseOperation,
		openStream,
		knownResponseErrorParam,
		streamWriteTimeout,
	)
}

// writeResponseAuthenticationError 写入 Responses 路由的下游令牌认证失败。
func writeResponseAuthenticationError(w http.ResponseWriter) {
	// 复用公共认证错误并应用 Responses 字段白名单。
	writeOpenAIAuthenticationError(w, knownResponseErrorParam)
}

// writeResponseChannelError 把 Responses 唯一渠道选择错误映射为固定 503。
func writeResponseChannelError(w http.ResponseWriter, logger *slog.Logger, err error) {
	// 使用固定操作名复用公共渠道错误映射。
	writeOpenAIChannelError(
		w,
		logger,
		responseOperation,
		err,
		knownResponseErrorParam,
	)
}

// writeResponseUpstreamError 把 Responses 上游失败映射为稳定公共错误。
func writeResponseUpstreamError(w http.ResponseWriter, logger *slog.Logger, err error) {
	// 使用固定操作名复用公共上游错误映射。
	writeOpenAIUpstreamError(
		w,
		logger,
		responseOperation,
		err,
		knownResponseErrorParam,
	)
}

// writeResponseError 写入 Responses 路由的 OpenAI 形状错误对象。
func writeResponseError(
	w http.ResponseWriter,
	status int,
	message string,
	errorType string,
	paramName string,
	code string,
) {
	// 所有字段都由固定错误分支构造，并经过 Responses 参数白名单过滤。
	writeOpenAICompatibleError(
		w,
		status,
		message,
		errorType,
		paramName,
		code,
		knownResponseErrorParam,
	)
}

// knownResponseErrorParam 判断字段名是否可以安全公开。
func knownResponseErrorParam(name string) bool {
	// 双重白名单阻止请求控制的未知字段名被反射到公开响应。
	switch name {
	case "model", "input", "stream", "stream_options":
		return true
	default:
		return false
	}
}
