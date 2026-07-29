package modelapi

// ConversionErrorCode 是请求规范化阶段可稳定匹配的机器错误码。
type ConversionErrorCode string

// 请求转换错误码只描述固定失败类别，不包含请求原文。
const (
	// ConversionCodeInvalidRequest 表示请求不是单个合法 JSON 对象或包含重复字段。
	ConversionCodeInvalidRequest ConversionErrorCode = "invalid_request"
	// ConversionCodeInvalidType 表示已知字段的 JSON 类型不符合协议约束。
	ConversionCodeInvalidType ConversionErrorCode = "invalid_type"
	// ConversionCodeMissingRequired 表示缺少供应商转换所需的必填字段。
	ConversionCodeMissingRequired ConversionErrorCode = "missing_required"
	// ConversionCodeUnsupportedValue 表示字段值无法无损转换到目标供应商协议。
	ConversionCodeUnsupportedValue ConversionErrorCode = "unsupported_value"
	// ConversionCodeUnknownField 表示请求包含当前兼容边界之外的顶层字段。
	ConversionCodeUnknownField ConversionErrorCode = "unknown_field"
)

// ConversionError 描述可以安全交给未来路由层处理的请求转换错误。
type ConversionError struct {
	// Code 是调用方可以稳定分支判断的错误类别。
	Code ConversionErrorCode
	// Param 是固定协议字段名；未知调用方字段不会反射到这里。
	Param string
	// Message 是不包含请求正文、工具参数或字段值的固定说明。
	Message string
}

// Error 实现 error 接口并返回已经脱敏的固定说明。
func (e *ConversionError) Error() string {
	// 1. nil 接收者使用固定兜底文本，避免错误报告路径再次失败。
	if e == nil {
		return "request conversion failed"
	}
	// 2. Message 只能由包内固定协议分支构造，可以直接返回。
	return e.Message
}

// newConversionError 构造不包含调用方数据的稳定转换错误。
func newConversionError(
	code ConversionErrorCode,
	param string,
	message string,
) *ConversionError {
	// 1. 三个参数均来自包内固定协议分支，不拼接请求字段值。
	return &ConversionError{Code: code, Param: param, Message: message}
}
