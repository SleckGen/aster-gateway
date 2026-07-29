// Package gemini 实现 Gemini GenerateContent API 的原生协议模型与安全转换能力。
package gemini

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
)

// Gemini 上游请求的稳定错误分类不包含响应正文、凭据或函数参数。
var (
	// ErrInvalidRequest 表示本地请求无法安全转换为 Gemini 协议。
	ErrInvalidRequest = errors.New("invalid upstream request")
	// ErrAuthentication 表示 Gemini 拒绝 API Key 或访问权限。
	ErrAuthentication = errors.New("upstream authentication failed")
	// ErrRateLimited 表示 Gemini 对请求执行了速率限制。
	ErrRateLimited = errors.New("upstream request was rate limited")
	// ErrUnavailable 表示无法连接 Gemini、服务端失败或流提前中断。
	ErrUnavailable = errors.New("upstream service is unavailable")
	// ErrTimeout 表示 Gemini 请求超过上下文或客户端时限。
	ErrTimeout = errors.New("upstream request timed out")
	// ErrInvalidResponse 表示成功响应或事件序列不符合协议契约。
	ErrInvalidResponse = errors.New("invalid upstream response")
)

// Error 保存可安全记录并支持 errors.Is 判断的 Gemini 失败元数据。
type Error struct {
	// Kind 是稳定错误分类。
	Kind error
	// StatusCode 是上游 HTTP 状态码；网络错误时为零。
	StatusCode int
	// RequestID 是经过字符和长度约束的上游请求标识。
	RequestID string
	// RPCStatus 是经过字符和长度约束的 Google RPC 状态。
	RPCStatus string
}

// Error 实现 error 接口并只组合固定分类与受限诊断字段。
func (e *Error) Error() string {
	// 1. 空接收者或空分类使用稳定的不可用错误。
	if e == nil {
		return ErrUnavailable.Error()
	}
	kind := e.Kind
	if kind == nil {
		kind = ErrUnavailable
	}

	// 2. 所有可变诊断值先经过字符白名单与长度限制。
	requestID := safeDiagnosticToken(e.RequestID, 128)
	rpcStatus := safeDiagnosticToken(e.RPCStatus, 64)
	details := make([]string, 0, 3)
	if e.StatusCode != 0 {
		details = append(details, "status "+strconv.Itoa(e.StatusCode))
	}
	if requestID != "" {
		details = append(details, "request_id "+requestID)
	}
	if rpcStatus != "" {
		details = append(details, "rpc_status "+rpcStatus)
	}

	// 3. 没有诊断字段时仅返回稳定分类文本。
	if len(details) == 0 {
		return kind.Error()
	}
	return kind.Error() + " (" + strings.Join(details, ", ") + ")"
}

// Unwrap 返回稳定分类供 errors.Is 匹配。
func (e *Error) Unwrap() error {
	// 1. 空接收者或空分类统一回退为不可用错误。
	if e == nil || e.Kind == nil {
		return ErrUnavailable
	}
	return e.Kind
}

// safeDiagnosticToken 只接受完整满足白名单和长度限制的机器诊断标识。
func safeDiagnosticToken(value string, limit int) string {
	// 1. 空值、超长值和外围空白会使整个诊断不可安全使用。
	if value == "" || limit <= 0 || len(value) > limit ||
		strings.TrimSpace(value) != value {
		return ""
	}

	// 2. 任意非 ASCII 或非白名单字符都会拒绝整个值。
	for _, current := range value {
		if !((current >= 'a' && current <= 'z') ||
			(current >= 'A' && current <= 'Z') ||
			(current >= '0' && current <= '9') ||
			current == '-' ||
			current == '_' ||
			current == '.' ||
			current == ':') {
			return ""
		}
	}
	return value
}

// GenerateContentRequest 描述一次 Gemini GenerateContent 原生请求。
type GenerateContentRequest struct {
	// Model 是进入 URL 路径且已经通过白名单校验的模型标识。
	Model string `json:"-"`
	// Stream 表示客户端应选择流式端点。
	Stream bool `json:"-"`
	// IncludeUsage 表示网关是否应在流结束前输出独立用量块。
	IncludeUsage bool `json:"-"`
	// SystemInstruction 保存从开头系统类消息提升的纯文本指令。
	SystemInstruction *Content `json:"systemInstruction,omitempty"`
	// Contents 按轮次保存 user 与 model 内容。
	Contents []Content `json:"contents"`
	// GenerationConfig 保存最小且可无损转换的生成参数。
	GenerationConfig *GenerationConfig `json:"generationConfig,omitempty"`
	// Tools 保存本次允许模型调用的函数声明。
	Tools []Tool `json:"tools,omitempty"`
	// ToolConfig 保存 Gemini 函数调用选择策略。
	ToolConfig *ToolConfig `json:"toolConfig,omitempty"`
}

// Content 描述 Gemini 对话中的一个角色轮次或系统指令。
type Content struct {
	// Role 是 user 或 model；系统指令中省略。
	Role string `json:"role,omitempty"`
	// Parts 按原始顺序保存文本、图片和函数相关内容。
	Parts []Part `json:"parts"`
}

// Part 描述 Gemini 请求或响应中的一个强类型内容单元。
type Part struct {
	// Text 保存普通文本；指针用于保留显式空字符串。
	Text *string `json:"text,omitempty"`
	// InlineData 保存请求中的内联图片。
	InlineData *InlineData `json:"inlineData,omitempty"`
	// FunctionCall 保存模型请求执行的函数调用。
	FunctionCall *FunctionCall `json:"functionCall,omitempty"`
	// FunctionResponse 保存调用方返回的函数执行结果。
	FunctionResponse *FunctionResponse `json:"functionResponse,omitempty"`
	// Thought 标识只供模型内部推理使用且不向下游公开的 Part。
	Thought bool `json:"thought,omitempty"`
	// ThoughtSignature 保存与当前 Part 同级的 Google 思考签名。
	ThoughtSignature string `json:"thoughtSignature,omitempty"`
}

// InlineData 描述不带 data URL 前缀的内联二进制数据。
type InlineData struct {
	// MIMEType 是经过白名单校验的图片媒体类型。
	MIMEType string `json:"mimeType"`
	// Data 是使用标准 base64 编码的图片数据。
	Data string `json:"data"`
}

// FunctionCall 描述 Gemini 模型生成或历史还原的函数调用。
type FunctionCall struct {
	// ID 是可选的上游调用标识。
	ID string `json:"id,omitempty"`
	// Name 是经过白名单校验的函数名称。
	Name string `json:"name"`
	// Args 是经过严格重复字段检查的 JSON 对象参数。
	Args json.RawMessage `json:"args"`
}

// FunctionResponse 描述调用方返回给 Gemini 的函数执行结果。
type FunctionResponse struct {
	// ID 是原始函数调用标识。
	ID string `json:"id"`
	// Name 是原始函数调用名称。
	Name string `json:"name"`
	// Response 始终是只含 result 字段的 JSON 对象。
	Response json.RawMessage `json:"response"`
}

// GenerationConfig 描述 Gemini 当前允许发送的最小生成配置。
type GenerationConfig struct {
	// MaxOutputTokens 是正的 32 位有符号整数输出上限。
	MaxOutputTokens int `json:"maxOutputTokens,omitempty"`
	// StopSequences 保存最多五个非空停止序列。
	StopSequences []string `json:"stopSequences,omitempty"`
}

// Tool 描述一组 Gemini 函数声明。
type Tool struct {
	// FunctionDeclarations 按调用方顺序保存函数声明。
	FunctionDeclarations []FunctionDeclaration `json:"functionDeclarations"`
}

// FunctionDeclaration 描述一个可供 Gemini 调用的函数。
type FunctionDeclaration struct {
	// Name 是函数的唯一名称。
	Name string `json:"name"`
	// Description 是 Gemini 要求的非空函数用途说明。
	Description string `json:"description"`
	// ParametersJSONSchema 是经过严格检查的 JSON Schema 对象。
	ParametersJSONSchema json.RawMessage `json:"parametersJsonSchema"`
}

// ToolConfig 描述 Gemini 工具调用配置。
type ToolConfig struct {
	// FunctionCallingConfig 保存函数选择策略。
	FunctionCallingConfig FunctionCallingConfig `json:"functionCallingConfig"`
}

// FunctionCallingConfig 描述 Gemini 函数调用模式与可选名称白名单。
type FunctionCallingConfig struct {
	// Mode 是 AUTO、ANY 或 NONE。
	Mode string `json:"mode"`
	// AllowedFunctionNames 在指定函数时只包含一个名称。
	AllowedFunctionNames []string `json:"allowedFunctionNames,omitempty"`
}

// UsageMetadata 描述 Gemini 返回的累计令牌用量。
type UsageMetadata struct {
	// PromptTokenCount 是可选累计提示令牌数。
	PromptTokenCount *int64 `json:"promptTokenCount"`
	// CandidatesTokenCount 是可选累计候选令牌数。
	CandidatesTokenCount *int64 `json:"candidatesTokenCount"`
	// TotalTokenCount 是可选累计总令牌数。
	TotalTokenCount *int64 `json:"totalTokenCount"`
}

// StreamEvent 保存一个已经转换完成的 OpenAI 兼容 SSE 帧。
type StreamEvent struct {
	// Bytes 是包括 data 前缀和结尾空行的完整 SSE 帧。
	Bytes []byte
	// Done 仅在 Bytes 为 `[DONE]` 终止帧时为 true。
	Done bool
}
