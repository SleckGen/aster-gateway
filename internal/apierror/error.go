// Package apierror 定义 HTTP API 对外稳定、对内可追踪的错误模型。
package apierror

import (
	"errors"
	"net/http"
)

// 稳定错误码常量用于客户端分支判断，不应随提示文案变化。
const (
	// CodeEmailConflict 表示邮箱已经被其他用户占用。
	CodeEmailConflict = "email_conflict"
	// CodeChannelNameConflict 表示服务商渠道名称已经存在。
	CodeChannelNameConflict = "channel_name_conflict"
	// CodeChannelNotFound 表示指定的服务商渠道不存在。
	CodeChannelNotFound = "channel_not_found"
	// CodeChannelDisabled 表示服务商渠道当前未启用。
	CodeChannelDisabled = "channel_disabled"
	// CodeConcurrencyLimitExceeded 表示模型接口在途请求数已达到安全上限。
	CodeConcurrencyLimitExceeded = "concurrency_limit_exceeded"
	// CodeForbidden 表示当前身份没有执行操作所需的角色权限。
	CodeForbidden = "forbidden"
	// CodeInternal 表示不应向客户端暴露细节的内部错误。
	CodeInternal = "internal_error"
	// CodeInvalidCredentials 表示登录凭据无法通过验证。
	CodeInvalidCredentials = "invalid_credentials"
	// CodeInvalidRequest 表示请求体或业务输入不符合约束。
	CodeInvalidRequest = "invalid_request"
	// CodeMethodNotAllowed 表示资源存在但不支持当前 HTTP 方法。
	CodeMethodNotAllowed = "method_not_allowed"
	// CodeNotReady 表示服务依赖尚未达到可用状态。
	CodeNotReady = "service_not_ready"
	// CodeRouteNotFound 表示请求路径不存在。
	CodeRouteNotFound = "route_not_found"
	// CodeProviderAuthenticationFailed 表示上游拒绝渠道凭据。
	CodeProviderAuthenticationFailed = "provider_authentication_failed"
	// CodeProviderInvalidResponse 表示上游响应不符合协议契约。
	CodeProviderInvalidResponse = "provider_invalid_response"
	// CodeProviderOperationUnsupported 表示渠道协议不支持当前管理操作。
	CodeProviderOperationUnsupported = "provider_operation_unsupported"
	// CodeProviderRateLimited 表示上游模型发现受到限流。
	CodeProviderRateLimited = "provider_rate_limited"
	// CodeProviderTimeout 表示上游调用超过请求时限。
	CodeProviderTimeout = "provider_timeout"
	// CodeProviderUnavailable 表示上游连接或服务暂时不可用。
	CodeProviderUnavailable = "provider_unavailable"
	// CodeRateLimitExceeded 表示请求频率已经超过入口安全上限。
	CodeRateLimitExceeded = "rate_limit_exceeded"
	// CodeRequestTooLarge 表示请求正文超过接口允许的硬上限。
	CodeRequestTooLarge = "request_too_large"
	// CodeTokenNotFound 表示指定的下游 API 令牌不存在。
	CodeTokenNotFound = "api_token_not_found"
	// CodeTokenOwnerUnavailable 表示令牌所属用户不存在或已被禁用。
	CodeTokenOwnerUnavailable = "token_owner_unavailable"
	// CodeTokenQuotaConflict 表示新额度低于令牌当前已用量与活动预留量。
	CodeTokenQuotaConflict = "token_quota_conflict"
	// CodeUserNotFound 表示指定的后台用户不存在。
	CodeUserNotFound = "user_not_found"
	// CodeCannotDisableCurrentUser 表示管理员试图停用自己的当前会话身份。
	CodeCannotDisableCurrentUser = "cannot_disable_current_user"
	// CodeUnauthorized 表示请求没有提供有效的后台身份。
	CodeUnauthorized = "unauthorized"
	// CodeUnsupportedMediaType 表示请求正文没有使用接口要求的媒体类型。
	CodeUnsupportedMediaType = "unsupported_media_type"
)

// Error 保存 HTTP 状态码、稳定错误码、公开消息以及可选的内部原因。
type Error struct {
	// Status 是写入 HTTP 响应的状态码。
	Status int
	// Code 是客户端可以稳定判断的机器可读错误码。
	Code string
	// Message 是允许暴露给客户端的人类可读消息。
	Message string
	// cause 保存仅供服务端错误链追踪的底层原因。
	cause error
}

// New 根据 HTTP 状态码、错误码和公开消息创建一个无底层原因的 API 错误。
func New(status int, code, message string) *Error {
	// 构造值时不设置 cause，避免无意义的错误链层级。
	return &Error{Status: status, Code: code, Message: message}
}

// Wrap 创建 API 错误并保留底层原因，以便服务端通过 errors.Is 和 errors.As 追踪。
func Wrap(cause error, status int, code, message string) *Error {
	// 公开字段与内部原因分开保存，序列化时只会使用公开字段。
	return &Error{Status: status, Code: code, Message: message, cause: cause}
}

// Error 实现 error 接口，并在服务端错误文本中附加底层原因。
func (e *Error) Error() string {
	// 只有存在底层原因时才扩展错误链文本。
	if e.cause != nil {
		return e.Message + ": " + e.cause.Error()
	}
	return e.Message
}

// Unwrap 返回底层原因，使标准库错误链函数能够继续匹配。
func (e *Error) Unwrap() error {
	// cause 可以为 nil，符合 errors.Unwrap 的约定。
	return e.cause
}

// Public 提取可安全响应的状态码、错误码和消息，并对未知错误统一脱敏。
func Public(err error) (status int, code, message string) {
	// 1. 优先识别显式构造的 API 错误及其包装链。
	var apiErr *Error
	if errors.As(err, &apiErr) {
		return apiErr.Status, apiErr.Code, apiErr.Message
	}
	// 2. 未知错误只返回固定的内部错误契约，绝不暴露原始文本。
	return http.StatusInternalServerError, CodeInternal, "internal server error"
}
