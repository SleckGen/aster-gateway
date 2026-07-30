package routing

import (
	"context"
	"errors"
	"net/http"

	"aster-gateway/internal/modelapi"
	anthropicupstream "aster-gateway/internal/upstream/anthropic"
	geminiupstream "aster-gateway/internal/upstream/gemini"
	openaiupstream "aster-gateway/internal/upstream/openai"
)

// permitDisposition 描述适配器结果应如何终结熔断许可。
type permitDisposition uint8

// 许可处理动作与 Permit 的三个公开终结路径一一对应。
const (
	// dispositionAbandon 表示结果不代表渠道健康。
	dispositionAbandon permitDisposition = iota + 1
	// dispositionSuccess 表示渠道可达且应复位连续失败。
	dispositionSuccess
	// dispositionFailure 表示结果应按 failureKind 更新熔断状态。
	dispositionFailure
)

// classifiedFailure 保存一次适配器错误的统一安全决策。
type classifiedFailure struct {
	// err 是最终可返回给 HTTP 层的稳定错误。
	err error
	// retry 表示下游尚未提交时可以切换到另一个未尝试渠道。
	retry bool
	// disposition 决定当前熔断许可的终结路径。
	disposition permitDisposition
	// failureKind 仅在 dispositionFailure 时有效。
	failureKind FailureKind
}

// classifyAdapterError 把三种供应商错误映射为统一路由结果。
func classifyAdapterError(parent context.Context, err error) classifiedFailure {
	// 1. 父请求状态优先于适配器分类，避免把调用方取消误计为渠道故障。
	if parent != nil {
		switch {
		case errors.Is(parent.Err(), context.Canceled):
			return abandonedFailure(context.Canceled)
		case errors.Is(parent.Err(), context.DeadlineExceeded):
			return abandonedFailure(newError(ErrTimeout, ""))
		}
	}
	if errors.Is(err, context.Canceled) {
		return abandonedFailure(context.Canceled)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return healthFailure(ErrTimeout)
	}

	// 2. 路由层及严格模型解析错误属于本地请求问题。
	var routingErr *Error
	if errors.As(err, &routingErr) && routingErr != nil {
		return classifyRoutingError(routingErr)
	}
	var conversionErr *modelapi.ConversionError
	if errors.As(err, &conversionErr) {
		param := ""
		if conversionErr != nil {
			param = conversionErr.Param
		}
		return abandonedFailure(newError(ErrInvalidRequest, param))
	}

	// 3. 使用具体错误结构取得安全状态码和机器类型，禁止按文本判断。
	var openAIErr *openaiupstream.Error
	if errors.As(err, &openAIErr) && openAIErr != nil {
		return classifyOpenAIError(err, openAIErr)
	}
	var anthropicErr *anthropicupstream.Error
	if errors.As(err, &anthropicErr) && anthropicErr != nil {
		return classifyAnthropicError(err, anthropicErr)
	}
	var geminiErr *geminiupstream.Error
	if errors.As(err, &geminiErr) && geminiErr != nil {
		return classifyGeminiError(err, geminiErr)
	}

	// 4. 无法证明来自上游协议边界的未知错误按内部故障停止，避免盲目重复生成。
	return abandonedFailure(newError(ErrInternal, ""))
}

// classifyRoutingError 保留已经统一的路由错误语义。
func classifyRoutingError(err *Error) classifiedFailure {
	// 1. 路由服务公开错误默认来自解析、预算或内部依赖，不再次触发熔断。
	switch {
	case errors.Is(err, ErrInvalidRequest):
		return abandonedFailure(err)
	case errors.Is(err, ErrProviderRejected):
		return successfulFailure(err)
	case errors.Is(err, ErrAuthentication):
		return classifiedFailure{
			err:         err,
			retry:       true,
			disposition: dispositionFailure,
			failureKind: FailureAuthentication,
		}
	case errors.Is(err, ErrRateLimited):
		return classifiedFailure{
			err:         err,
			retry:       true,
			disposition: dispositionFailure,
			failureKind: FailureRateLimited,
		}
	case errors.Is(err, ErrTimeout):
		return healthFailure(ErrTimeout)
	case errors.Is(err, ErrNoAvailableChannel):
		return abandonedFailure(err)
	case errors.Is(err, ErrUnavailable):
		return healthFailure(ErrUnavailable)
	case errors.Is(err, ErrInvalidResponse):
		return healthFailure(ErrInvalidResponse)
	default:
		return abandonedFailure(newError(ErrInternal, ""))
	}
}

// classifyOpenAIError 映射 OpenAI 状态与稳定错误种类。
func classifyOpenAIError(err error, upstreamErr *openaiupstream.Error) classifiedFailure {
	// 1. HTTP 408 与 504 无论旧适配器种类如何都统一视为超时。
	if upstreamErr.StatusCode == http.StatusRequestTimeout ||
		upstreamErr.StatusCode == http.StatusGatewayTimeout {
		return healthFailure(ErrTimeout)
	}
	// 2. 普通 4xx 请求拒绝证明渠道可达，但认证和限流使用专用策略。
	if isOrdinaryProviderRejection(upstreamErr.StatusCode) {
		return successfulFailure(newError(ErrProviderRejected, ""))
	}
	switch {
	case errors.Is(err, openaiupstream.ErrAuthentication):
		return authenticationFailure()
	case errors.Is(err, openaiupstream.ErrRateLimited):
		return rateLimitFailure()
	case errors.Is(err, openaiupstream.ErrTimeout):
		return healthFailure(ErrTimeout)
	case errors.Is(err, openaiupstream.ErrUnavailable):
		return healthFailure(ErrUnavailable)
	case errors.Is(err, openaiupstream.ErrInvalidResponse):
		return healthFailure(ErrInvalidResponse)
	default:
		return abandonedFailure(newError(ErrInternal, ""))
	}
}

// classifyAnthropicError 映射 Anthropic HTTP、转换和流内错误。
func classifyAnthropicError(
	err error,
	upstreamErr *anthropicupstream.Error,
) classifiedFailure {
	// 1. HTTP 408 与 504 统一归入超时，普通 4xx 归入不可切换请求拒绝。
	if upstreamErr.StatusCode == http.StatusRequestTimeout ||
		upstreamErr.StatusCode == http.StatusGatewayTimeout {
		return healthFailure(ErrTimeout)
	}
	if upstreamErr.StatusCode == 529 {
		return healthFailure(ErrUnavailable)
	}
	if isOrdinaryProviderRejection(upstreamErr.StatusCode) {
		return successfulFailure(newError(ErrProviderRejected, ""))
	}

	// 2. Anthropic 流内 error 依据受限机器类型细分；未知类型按协议健康故障处理。
	if errors.Is(err, anthropicupstream.ErrStreamError) {
		switch upstreamErr.Type {
		case "authentication_error", "permission_error":
			return authenticationFailure()
		case "rate_limit_error":
			return rateLimitFailure()
		case "overloaded_error", "api_error":
			return healthFailure(ErrUnavailable)
		case "invalid_request_error":
			return successfulFailure(newError(ErrProviderRejected, ""))
		default:
			return healthFailure(ErrInvalidResponse)
		}
	}

	// 3. 本地请求错误没有 HTTP 状态，不切换渠道或影响熔断。
	switch {
	case errors.Is(err, anthropicupstream.ErrInvalidRequest):
		return abandonedFailure(newError(ErrInvalidRequest, ""))
	case errors.Is(err, anthropicupstream.ErrAuthentication):
		return authenticationFailure()
	case errors.Is(err, anthropicupstream.ErrRateLimited):
		return rateLimitFailure()
	case errors.Is(err, anthropicupstream.ErrOverloaded):
		return healthFailure(ErrUnavailable)
	case errors.Is(err, anthropicupstream.ErrTimeout):
		return healthFailure(ErrTimeout)
	case errors.Is(err, anthropicupstream.ErrUnavailable):
		return healthFailure(ErrUnavailable)
	case errors.Is(err, anthropicupstream.ErrInvalidResponse):
		return healthFailure(ErrInvalidResponse)
	default:
		return abandonedFailure(newError(ErrInternal, ""))
	}
}

// classifyGeminiError 映射 Gemini HTTP 与 Google RPC 细化后的稳定种类。
func classifyGeminiError(err error, upstreamErr *geminiupstream.Error) classifiedFailure {
	// 1. 状态码边界先统一处理超时与普通请求拒绝；RPC 已在适配器中细化 Kind。
	if upstreamErr.StatusCode == http.StatusRequestTimeout ||
		upstreamErr.StatusCode == http.StatusGatewayTimeout {
		return healthFailure(ErrTimeout)
	}
	if isOrdinaryProviderRejection(upstreamErr.StatusCode) &&
		!errors.Is(err, geminiupstream.ErrAuthentication) &&
		!errors.Is(err, geminiupstream.ErrRateLimited) &&
		!errors.Is(err, geminiupstream.ErrTimeout) &&
		!errors.Is(err, geminiupstream.ErrUnavailable) {
		return successfulFailure(newError(ErrProviderRejected, ""))
	}

	// 2. 识别适配器已经应用 RPC 覆盖后的最终分类。
	switch {
	case errors.Is(err, geminiupstream.ErrInvalidRequest):
		if upstreamErr.StatusCode == 0 {
			return abandonedFailure(newError(ErrInvalidRequest, ""))
		}
		return successfulFailure(newError(ErrProviderRejected, ""))
	case errors.Is(err, geminiupstream.ErrAuthentication):
		return authenticationFailure()
	case errors.Is(err, geminiupstream.ErrRateLimited):
		return rateLimitFailure()
	case errors.Is(err, geminiupstream.ErrTimeout):
		return healthFailure(ErrTimeout)
	case errors.Is(err, geminiupstream.ErrUnavailable):
		return healthFailure(ErrUnavailable)
	case errors.Is(err, geminiupstream.ErrInvalidResponse):
		return healthFailure(ErrInvalidResponse)
	default:
		return abandonedFailure(newError(ErrInternal, ""))
	}
}

// isOrdinaryProviderRejection 判断状态是否为认证、限流和超时以外的普通 4xx。
func isOrdinaryProviderRejection(statusCode int) bool {
	// 1. 零状态表示本地或传输错误，不能当作上游请求拒绝。
	return statusCode >= http.StatusBadRequest &&
		statusCode < http.StatusInternalServerError &&
		statusCode != http.StatusUnauthorized &&
		statusCode != http.StatusForbidden &&
		statusCode != http.StatusRequestTimeout &&
		statusCode != http.StatusTooManyRequests
}

// abandonedFailure 构造不会切换或改变渠道健康的结果。
func abandonedFailure(err error) classifiedFailure {
	// 1. 错误已经经过固定分类或上下文哨兵约束。
	return classifiedFailure{err: err, disposition: dispositionAbandon}
}

// successfulFailure 构造证明渠道可达但请求失败的结果。
func successfulFailure(err error) classifiedFailure {
	// 1. 普通上游 4xx 不切换，并通过 Success 复位连续健康失败。
	return classifiedFailure{err: err, disposition: dispositionSuccess}
}

// authenticationFailure 构造认证失败的立即隔离结果。
func authenticationFailure() classifiedFailure {
	// 1. 认证失败可以切换其他渠道，并立即打开当前渠道。
	return classifiedFailure{
		err:         newError(ErrAuthentication, ""),
		retry:       true,
		disposition: dispositionFailure,
		failureKind: FailureAuthentication,
	}
}

// rateLimitFailure 构造独立冷却的限流结果。
func rateLimitFailure() classifiedFailure {
	// 1. 限流可以切换其他渠道，但不增加普通连续失败计数。
	return classifiedFailure{
		err:         newError(ErrRateLimited, ""),
		retry:       true,
		disposition: dispositionFailure,
		failureKind: FailureRateLimited,
	}
}

// healthFailure 构造可切换并计入渠道健康的失败。
func healthFailure(kind error) classifiedFailure {
	// 1. kind 必须是路由层稳定的超时、不可用或非法响应分类。
	return classifiedFailure{
		err:         newError(kind, ""),
		retry:       true,
		disposition: dispositionFailure,
		failureKind: FailureHealth,
	}
}
