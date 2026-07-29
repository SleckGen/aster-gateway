// Package modelapi 定义供应商无关的模型调用请求及其严格规范化边界。
package modelapi

import "encoding/json"

// MessageRole 标识一条规范化聊天消息的语义角色。
type MessageRole string

// OpenAI Chat Completions 当前支持转换的消息角色。
const (
	// RoleSystem 表示只能位于对话开头的系统指令。
	RoleSystem MessageRole = "system"
	// RoleDeveloper 表示只能位于对话开头的开发者指令。
	RoleDeveloper MessageRole = "developer"
	// RoleUser 表示最终用户输入。
	RoleUser MessageRole = "user"
	// RoleAssistant 表示模型历史输出。
	RoleAssistant MessageRole = "assistant"
	// RoleTool 表示某次工具调用的执行结果。
	RoleTool MessageRole = "tool"
)

// ContentPartKind 标识规范化消息内容块的语义类型。
type ContentPartKind string

// 当前兼容边界支持的消息内容块类型。
const (
	// ContentPartText 表示普通文本内容。
	ContentPartText ContentPartKind = "text"
	// ContentPartImage 表示 URL 或 base64 图片内容。
	ContentPartImage ContentPartKind = "image"
)

// ImageSourceKind 标识图片内容的来源形式。
type ImageSourceKind string

// 当前兼容边界支持的图片来源形式。
const (
	// ImageSourceURL 表示由上游服务商读取的 HTTP(S) 图片地址。
	ImageSourceURL ImageSourceKind = "url"
	// ImageSourceBase64 表示已经从 data URL 规范化的 base64 图片。
	ImageSourceBase64 ImageSourceKind = "base64"
)

// ImageSource 保存已经完成结构和媒体类型校验的图片来源。
type ImageSource struct {
	// Kind 区分远程 URL 与内联 base64 数据。
	Kind ImageSourceKind
	// URL 是 Kind 为 ImageSourceURL 时的绝对 HTTP(S) 地址。
	URL string
	// MediaType 是 Kind 为 ImageSourceBase64 时的受支持图片 MIME 类型。
	MediaType string
	// Data 是 Kind 为 ImageSourceBase64 时使用标准编码规范化的数据。
	Data string
}

// ContentPart 保存一段规范化文本或图片内容。
type ContentPart struct {
	// Kind 决定 Text 和 Image 中哪一个字段有效。
	Kind ContentPartKind
	// Text 是 Kind 为 ContentPartText 时的文本。
	Text string
	// Image 是 Kind 为 ContentPartImage 时的图片来源。
	Image ImageSource
}

// ToolCall 保存 assistant 消息中一次已经验证的函数调用。
type ToolCall struct {
	// ID 是后续 tool 消息引用的调用标识。
	ID string
	// Name 是待调用函数名称。
	Name string
	// Arguments 是经过严格校验且顶层为对象的原始 JSON。
	Arguments json.RawMessage
	// ThoughtSignature 保存 Google OpenAI 兼容扩展中的原始思考签名。
	ThoughtSignature string
}

// Message 保存一条不依赖具体上游供应商的聊天消息。
type Message struct {
	// Role 是消息的语义角色。
	Role MessageRole
	// Content 按调用方顺序保存文本与图片内容块。
	Content []ContentPart
	// ToolCalls 仅在 Role 为 RoleAssistant 时保存函数调用。
	ToolCalls []ToolCall
	// ToolCallID 仅在 Role 为 RoleTool 时引用先前的函数调用。
	ToolCallID string
}

// Tool 保存一个经过验证的函数工具定义。
type Tool struct {
	// Name 是供应商请求中使用的唯一函数名称。
	Name string
	// Description 是可选的函数用途说明。
	Description string
	// InputSchema 是经过严格重复字段检查的 JSON Schema 对象。
	InputSchema json.RawMessage
}

// ToolChoiceKind 标识规范化后的工具选择策略。
type ToolChoiceKind string

// 供应商无关的工具选择策略。
const (
	// ToolChoiceAuto 允许模型自行决定是否调用工具。
	ToolChoiceAuto ToolChoiceKind = "auto"
	// ToolChoiceRequired 要求模型至少调用一个工具。
	ToolChoiceRequired ToolChoiceKind = "required"
	// ToolChoiceNone 禁止本次请求向模型提供工具。
	ToolChoiceNone ToolChoiceKind = "none"
	// ToolChoiceNamed 要求模型调用指定名称的工具。
	ToolChoiceNamed ToolChoiceKind = "named"
)

// ToolChoice 保存规范化后的工具选择策略。
type ToolChoice struct {
	// Kind 是 auto、required、none 或 named 之一。
	Kind ToolChoiceKind
	// Name 仅在 Kind 为 ToolChoiceNamed 时保存指定函数名。
	Name string
}

// ChatRequest 保存可以转换给不同上游供应商的聊天请求。
type ChatRequest struct {
	// Model 是去除首尾空白后的模型标识。
	Model string
	// Messages 按调用方原始顺序保存规范化消息。
	Messages []Message
	// MaxTokens 是来自 max_completion_tokens 或 max_tokens 的正整数上限。
	MaxTokens int64
	// Stream 表示调用方是否请求 SSE 流式响应。
	Stream bool
	// IncludeUsage 表示流结束前是否应生成独立用量事件。
	IncludeUsage bool
	// Temperature 保存可选的零到一采样温度。
	Temperature *float64
	// TopP 保存可选的零到一 nucleus sampling 参数。
	TopP *float64
	// StopSequences 保存一个或多个非空停止序列。
	StopSequences []string
	// Tools 保存经过验证且名称唯一的函数工具。
	Tools []Tool
	// ToolChoice 保存已经应用默认语义的工具选择策略。
	ToolChoice ToolChoice
	// ParallelToolCalls 保存可选的并行工具调用开关。
	ParallelToolCalls *bool
}
