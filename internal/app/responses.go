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
	"aster-gateway/internal/routing"
	openaiupstream "aster-gateway/internal/upstream/openai"
	"aster-gateway/internal/usage"
)

// responseOperation 是公共错误和日志使用的固定 Responses 操作标识。
const responseOperation = "responses"

// registerResponseRoutes 注册非流式和 SSE 流式 Responses 创建接口。
func registerResponseRoutes(
	mux *http.ServeMux,
	logger *slog.Logger,
	tokenService *apitoken.Service,
	usageService *usage.Service,
	router *routing.Service,
	controls *abuse.Controls,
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
		if tokenService == nil || usageService == nil || router == nil {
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
		// 3. 来源限速在令牌验证前生效，降低无效令牌枚举成本。
		if controls != nil {
			decision := controls.AllowModelIP(requestSourceIP(r))
			if !decision.Allowed {
				writeResponseRateLimit(w, decision.RetryAfter)
				return
			}
		}

		// 4. 严格提取并验证下游 API Token；无效令牌不会读取模型输入。
		token, ok := bearerToken(r.Header.Get("Authorization"))
		if !ok {
			writeResponseAuthenticationError(w)
			return
		}
		principal, err := tokenService.Verify(r.Context(), token)
		if err != nil {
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
		setAuditAPIToken(r, principal.TokenID, principal.UserID)
		// 有效令牌限速与并发许可均在读取正文和建立额度预留前完成。
		if controls != nil {
			decision := controls.AllowModelToken(principal.TokenID)
			if !decision.Allowed {
				writeResponseRateLimit(w, decision.RetryAfter)
				return
			}
			release, allowed := controls.AcquireModel(principal.TokenID)
			if !allowed {
				writeResponseConcurrencyLimit(w)
				return
			}
			defer release()
		}

		// 5. 公共兼容接口只接受 JSON 媒体类型。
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
		// 6. 在任何上游尝试前原子预留 Responses 声明的最大输出额度。
		accounting, err := newUsageLifecycle(
			r.Context(),
			usageService,
			principal,
			usage.OperationResponses,
			responseRequest.MaxOutputTokens(),
		)
		if err != nil {
			writeUsageReservationError(
				w,
				logger,
				err,
				"max_output_tokens",
				writeResponseError,
			)
			return
		}
		defer accounting.releaseDeferred(logger)

		// 7. Responses 保持 OpenAI 专属，但由路由服务在同协议渠道间选择和故障转移。
		if responseRequest.Streaming() {
			relayResponseStream(
				w,
				r,
				logger,
				router,
				responseRequest,
				streamWriteTimeout,
				accounting,
			)
			return
		}

		// 8. 非流式调用只返回已经通过累计用量校验的最终成功响应。
		result, err := router.CreateResponseResult(r.Context(), responseRequest)
		if err != nil {
			if errors.Is(err, context.Canceled) || r.Context().Err() != nil {
				return
			}
			writeResponseRoutingError(w, logger, err)
			return
		}
		if err := accounting.settle(r.Context(), result); err != nil {
			logger.Error("response usage settlement failed", "error", err)
			writeResponseError(w, http.StatusInternalServerError, "gateway request failed", "api_error", "", "internal_error")
			return
		}

		// 9. 只有结算提交成功后才向调用方提交 200 响应。
		httpx.WriteRawJSON(w, http.StatusOK, result.Body)
	})
}

// relayResponseStream 把 Responses 语义事件流交给公共逐事件转发流程。
func relayResponseStream(
	w http.ResponseWriter,
	r *http.Request,
	logger *slog.Logger,
	router *routing.Service,
	responseRequest openaiupstream.ResponseRequest,
	streamWriteTimeout time.Duration,
	accounting *usageLifecycle,
) {
	// 1. 使用闭包绑定已经验证的请求，并由路由服务打开选中的 Responses 上游。
	openStream := func(ctx context.Context) (*routing.Stream, error) {
		return router.CreateResponseStream(ctx, responseRequest)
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
		accounting.observeStream,
	)
}

// writeResponseAuthenticationError 写入 Responses 路由的下游令牌认证失败。
func writeResponseAuthenticationError(w http.ResponseWriter) {
	// 复用公共认证错误并应用 Responses 字段白名单。
	writeOpenAIAuthenticationError(w, knownResponseErrorParam)
}

// writeResponseRoutingError 把 Responses 路由失败映射为稳定公共错误。
func writeResponseRoutingError(w http.ResponseWriter, logger *slog.Logger, err error) {
	// 1. 使用固定操作名复用公共路由错误映射。
	writeOpenAIRoutingError(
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
	case "model", "input", "max_output_tokens", "stream", "stream_options":
		return true
	default:
		return false
	}
}
