package routing

import (
	"errors"
	"strings"
)

// 路由层稳定错误分类不包含渠道名称、地址、凭据、请求正文或上游错误消息。
var (
	// ErrInvalidRequest 表示下游请求无法通过解析或供应商转换边界。
	ErrInvalidRequest = errors.New("invalid routing request")
	// ErrProviderRejected 表示上游通过普通 4xx 明确拒绝了请求。
	ErrProviderRejected = errors.New("provider rejected request")
	// ErrAuthentication 表示上游渠道凭据或权限无效。
	ErrAuthentication = errors.New("provider authentication failed")
	// ErrRateLimited 表示上游渠道处于限流状态。
	ErrRateLimited = errors.New("provider rate limited request")
	// ErrTimeout 表示上游尝试或路由总预算超时。
	ErrTimeout = errors.New("provider request timed out")
	// ErrNoAvailableChannel 表示没有可取得许可并完成解析的渠道。
	ErrNoAvailableChannel = errors.New("no provider channel is available")
	// ErrUnavailable 表示已经调用的上游服务不可用。
	ErrUnavailable = errors.New("provider is unavailable")
	// ErrInvalidResponse 表示上游成功响应或流事件不符合协议。
	ErrInvalidResponse = errors.New("provider returned invalid response")
	// ErrInternal 表示候选读取、随机选择或渠道解析发生内部故障。
	ErrInternal = errors.New("routing operation failed")
)

// Error 保存供 HTTP 层稳定映射的脱敏路由错误。
type Error struct {
	// Kind 是上方定义的固定错误分类。
	Kind error
	// Param 是已知协议字段名；未知调用方字段不会进入该值。
	Param string
}

// Error 实现 error 接口并只返回固定分类文本。
func (e *Error) Error() string {
	// 1. 空接收者或空分类统一使用内部错误，避免错误路径再次失败。
	if e == nil || e.Kind == nil {
		return ErrInternal.Error()
	}
	return e.Kind.Error()
}

// Unwrap 返回固定分类供 errors.Is 匹配。
func (e *Error) Unwrap() error {
	// 1. 空接收者或空分类保持与 Error 相同的内部错误兜底。
	if e == nil || e.Kind == nil {
		return ErrInternal
	}
	return e.Kind
}

// newError 构造只包含固定分类与安全参数名的路由错误。
func newError(kind error, param string) *Error {
	// 1. 参数名只允许当前公共请求会使用的固定字段集合。
	if !knownErrorParam(param) {
		param = ""
	}
	if kind == nil {
		kind = ErrInternal
	}
	return &Error{Kind: kind, Param: param}
}

// knownErrorParam 判断字段名是否允许进入统一错误。
func knownErrorParam(param string) bool {
	// 1. 空值表示错误关联整个请求，可以安全保留。
	if strings.TrimSpace(param) == "" {
		return param == ""
	}
	// 2. 白名单覆盖当前两个公开模型接口的固定顶层字段。
	switch param {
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
		"input",
		"max_output_tokens":
		return true
	default:
		return false
	}
}
