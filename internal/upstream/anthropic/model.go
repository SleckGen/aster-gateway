// Package anthropic 实现 Anthropic Messages API 的原生协议模型与安全转换能力。
package anthropic

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
)

// Anthropic 上游请求的稳定错误分类不包含响应正文、凭据或工具参数。
var (
	// ErrInvalidRequest 表示本地请求无法安全转换或原生请求模型不合法。
	ErrInvalidRequest = errors.New("invalid upstream request")
	// ErrAuthentication 表示上游拒绝 API Key 或访问权限。
	ErrAuthentication = errors.New("upstream authentication failed")
	// ErrRateLimited 表示上游请求受到速率限制。
	ErrRateLimited = errors.New("upstream request was rate limited")
	// ErrOverloaded 表示上游明确报告服务过载。
	ErrOverloaded = errors.New("upstream service is overloaded")
	// ErrUnavailable 表示无法连接上游、服务端失败或流提前中断。
	ErrUnavailable = errors.New("upstream service is unavailable")
	// ErrTimeout 表示上游请求超过上下文或客户端时限。
	ErrTimeout = errors.New("upstream request timed out")
	// ErrInvalidResponse 表示成功响应或事件序列不符合协议契约。
	ErrInvalidResponse = errors.New("invalid upstream response")
	// ErrStreamError 表示上游通过 SSE error 事件终止生成。
	ErrStreamError = errors.New("upstream stream failed")
)

// Error 保存可以安全记录并支持 errors.Is 判断的上游失败元数据。
type Error struct {
	// Kind 是稳定错误分类。
	Kind error
	// StatusCode 是上游 HTTP 状态码；网络错误或流内错误时为零。
	StatusCode int
	// RequestID 是经过字符和长度约束的上游请求标识。
	RequestID string
	// Type 是经过字符和长度约束的上游机器可读错误类型。
	Type string
}

// Error 实现 error 接口并只组合固定分类与受限诊断字段。
func (e *Error) Error() string {
	// 1. 空接收者或空分类使用稳定的不可用错误，避免格式化期间再次失败。
	if e == nil {
		return ErrUnavailable.Error()
	}
	kind := e.Kind
	if kind == nil {
		kind = ErrUnavailable
	}

	// 2. 所有可变诊断值先经过字符白名单与长度限制。
	requestID := safeDiagnosticToken(e.RequestID, 128)
	errorType := safeDiagnosticToken(e.Type, 64)
	details := make([]string, 0, 3)
	if e.StatusCode != 0 {
		details = append(details, "status "+strconv.Itoa(e.StatusCode))
	}
	if requestID != "" {
		details = append(details, "request_id "+requestID)
	}
	if errorType != "" {
		details = append(details, "type "+errorType)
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
	// 1. 空值、非正上限、超长值和外围空白会使整个诊断不可安全使用。
	if value == "" ||
		limit <= 0 ||
		len(value) > limit ||
		strings.TrimSpace(value) != value {
		return ""
	}

	// 2. 任意非 ASCII 或非白名单字符都会拒绝整个值，避免过滤后残留敏感片段。
	for _, current := range strings.TrimSpace(value) {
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

// MessagesRequest 描述发送到 Anthropic `/messages` 的原生请求。
type MessagesRequest struct {
	// Model 是 Anthropic 模型标识。
	Model string `json:"model"`
	// MaxTokens 是本次生成允许的最大输出令牌数。
	MaxTokens int `json:"max_tokens"`
	// Messages 按调用方顺序保存 user 与 assistant 消息。
	Messages []MessageRequest `json:"messages"`
	// System 保存从开头 system 与 developer 消息提升得到的内容块。
	System []ContentBlock `json:"system,omitempty"`
	// Stream 表示是否请求 Anthropic SSE 响应。
	Stream bool `json:"stream,omitempty"`
	// Temperature 是范围为零到一的采样温度。
	Temperature *float64 `json:"temperature,omitempty"`
	// TopP 是范围为零到一的核采样阈值。
	TopP *float64 `json:"top_p,omitempty"`
	// StopSequences 保存上游停止序列。
	StopSequences []string `json:"stop_sequences,omitempty"`
	// Tools 保存允许模型调用的函数工具。
	Tools []Tool `json:"tools,omitempty"`
	// ToolChoice 保存工具选择策略。
	ToolChoice *ToolChoice `json:"tool_choice,omitempty"`
}

// MessageRequest 描述 Anthropic 对话中的一条原生消息。
type MessageRequest struct {
	// Role 是 user 或 assistant。
	Role string `json:"role"`
	// Content 保存文本、图片、工具调用或工具结果内容块。
	Content []ContentBlock `json:"content"`
}

// ContentBlock 描述 Anthropic 请求或响应中的一个强类型内容块。
type ContentBlock struct {
	// Type 是 text、image、tool_use 或 tool_result。
	Type string `json:"type"`
	// Text 保存 text 内容块的文本。
	Text string `json:"text,omitempty"`
	// Source 保存 image 内容块的图片来源。
	Source *ImageSource `json:"source,omitempty"`
	// ID 保存 tool_use 内容块的调用标识。
	ID string `json:"id,omitempty"`
	// Name 保存 tool_use 内容块的函数名。
	Name string `json:"name,omitempty"`
	// Input 保存 tool_use 内容块的 JSON 对象参数。
	Input json.RawMessage `json:"input,omitempty"`
	// ToolUseID 保存 tool_result 对应的工具调用标识。
	ToolUseID string `json:"tool_use_id,omitempty"`
	// Content 保存 tool_result 的原生 JSON 内容。
	Content json.RawMessage `json:"content,omitempty"`
	// IsError 表示 tool_result 是否描述工具执行失败。
	IsError bool `json:"is_error,omitempty"`
}

// ImageSource 描述 Anthropic image 内容块的 URL 或 base64 来源。
type ImageSource struct {
	// Type 是 url 或 base64。
	Type string `json:"type"`
	// URL 保存远程图片地址。
	URL string `json:"url,omitempty"`
	// MediaType 保存 base64 图片的媒体类型。
	MediaType string `json:"media_type,omitempty"`
	// Data 保存不带 data URL 前缀的 base64 数据。
	Data string `json:"data,omitempty"`
}

// Tool 描述一个 Anthropic 函数工具。
type Tool struct {
	// Name 是工具的唯一函数名。
	Name string `json:"name"`
	// Description 是工具用途说明。
	Description string `json:"description,omitempty"`
	// InputSchema 是 JSON 对象形式的函数参数模式。
	InputSchema json.RawMessage `json:"input_schema"`
}

// ToolChoice 描述 Anthropic 工具选择策略。
type ToolChoice struct {
	// Type 是 auto、any 或 tool。
	Type string `json:"type"`
	// Name 在 Type 为 tool 时指定函数名。
	Name string `json:"name,omitempty"`
	// DisableParallelToolUse 表示最多允许一次工具调用。
	DisableParallelToolUse bool `json:"disable_parallel_tool_use,omitempty"`
}

// Usage 描述 Anthropic 返回的累计令牌用量。
type Usage struct {
	// InputTokens 是必填输入令牌数，指针用于区分缺失、null 和零。
	InputTokens *int `json:"input_tokens"`
	// OutputTokens 是必填输出令牌数，指针用于区分缺失、null 和零。
	OutputTokens *int `json:"output_tokens"`
	// CacheCreationInputTokens 是可选提示缓存写入令牌数。
	CacheCreationInputTokens *int `json:"cache_creation_input_tokens"`
	// CacheReadInputTokens 是可选提示缓存读取令牌数。
	CacheReadInputTokens *int `json:"cache_read_input_tokens"`
}

// MessageResponse 描述 Anthropic 非流式消息响应或 message_start 中的消息快照。
type MessageResponse struct {
	// ID 是 Anthropic 消息标识。
	ID string `json:"id"`
	// Type 必须为 message。
	Type string `json:"type"`
	// Role 必须为 assistant。
	Role string `json:"role"`
	// Content 保存按上游顺序返回的内容块。
	Content []ContentBlock `json:"content"`
	// Model 是实际生成响应的模型标识。
	Model string `json:"model"`
	// StopReason 是 Anthropic 的停止原因；流开始时允许为 null。
	StopReason *string `json:"stop_reason"`
	// StopSequence 是触发停止的序列；未由序列停止时为 null。
	StopSequence *string `json:"stop_sequence"`
	// Usage 保存当前累计令牌用量。
	Usage *Usage `json:"usage"`
}

// StreamEnvelope 是所有 Anthropic SSE JSON 负载共享的最小结构。
type StreamEnvelope struct {
	// Type 必须与 SSE event 字段完全一致。
	Type string `json:"type"`
}

// MessageStartEvent 描述 Anthropic message_start 事件。
type MessageStartEvent struct {
	// Type 必须为 message_start。
	Type string `json:"type"`
	// Message 是流开始时的消息快照。
	Message MessageResponse `json:"message"`
}

// ContentBlockStartEvent 描述 Anthropic content_block_start 事件。
type ContentBlockStartEvent struct {
	// Type 必须为 content_block_start。
	Type string `json:"type"`
	// Index 是该内容块在 Anthropic 消息中的非负索引。
	Index *int `json:"index"`
	// ContentBlock 是新开始的文本或工具调用内容块。
	ContentBlock ContentBlock `json:"content_block"`
}

// ContentBlockDeltaEvent 描述 Anthropic content_block_delta 事件。
type ContentBlockDeltaEvent struct {
	// Type 必须为 content_block_delta。
	Type string `json:"type"`
	// Index 是正在追加内容的块索引。
	Index *int `json:"index"`
	// Delta 是文本或工具参数增量。
	Delta ContentBlockDelta `json:"delta"`
}

// ContentBlockDelta 描述 Anthropic 内容块的增量负载。
type ContentBlockDelta struct {
	// Type 是 text_delta 或 input_json_delta。
	Type string `json:"type"`
	// Text 保存文本增量。
	Text string `json:"text,omitempty"`
	// PartialJSON 保存工具参数 JSON 的原始字符串增量。
	PartialJSON string `json:"partial_json,omitempty"`
}

// ContentBlockStopEvent 描述 Anthropic content_block_stop 事件。
type ContentBlockStopEvent struct {
	// Type 必须为 content_block_stop。
	Type string `json:"type"`
	// Index 是已经结束的内容块索引。
	Index *int `json:"index"`
}

// MessageDeltaEvent 描述 Anthropic message_delta 事件。
type MessageDeltaEvent struct {
	// Type 必须为 message_delta。
	Type string `json:"type"`
	// Delta 保存当前消息级字段变化，停止原因可能晚于用量变化出现。
	Delta MessageDelta `json:"delta"`
	// Usage 保存本次事件提供的可选累计用量字段。
	Usage *UsageDelta `json:"usage"`
}

// MessageDelta 描述 Anthropic 消息级增量。
type MessageDelta struct {
	// StopReason 是最终停止原因。
	StopReason *string `json:"stop_reason"`
	// StopSequence 是触发停止的序列；未由序列停止时为 null。
	StopSequence *string `json:"stop_sequence"`
}

// UsageDelta 描述 message_delta 中可以独立出现的累计用量字段。
type UsageDelta struct {
	// InputTokens 是可选累计输入令牌数。
	InputTokens *int `json:"input_tokens"`
	// OutputTokens 是可选累计输出令牌数。
	OutputTokens *int `json:"output_tokens"`
	// CacheCreationInputTokens 是可选累计提示缓存写入令牌数。
	CacheCreationInputTokens *int `json:"cache_creation_input_tokens"`
	// CacheReadInputTokens 是可选累计提示缓存读取令牌数。
	CacheReadInputTokens *int `json:"cache_read_input_tokens"`
}

// MessageStopEvent 描述 Anthropic message_stop 事件。
type MessageStopEvent struct {
	// Type 必须为 message_stop。
	Type string `json:"type"`
}

// PingEvent 描述 Anthropic ping 心跳事件。
type PingEvent struct {
	// Type 必须为 ping。
	Type string `json:"type"`
}

// StreamErrorEvent 描述 Anthropic 流内 error 事件。
type StreamErrorEvent struct {
	// Type 必须为 error。
	Type string `json:"type"`
	// Error 保存上游错误分类；消息不会进入公共错误。
	Error StreamErrorDetail `json:"error"`
}

// StreamErrorDetail 描述 Anthropic error 事件中的原生错误对象。
type StreamErrorDetail struct {
	// Type 是上游机器可读错误类型。
	Type string `json:"type"`
	// Message 是仅用于完成 JSON 解码的上游文本，不得记录或返回。
	Message string `json:"message"`
}

// StreamEvent 保存一个已经转换完成的 OpenAI 兼容 SSE 帧。
type StreamEvent struct {
	// Bytes 是包括 data 前缀和结尾空行的完整 SSE 帧。
	Bytes []byte
	// Done 仅在 Bytes 为 `[DONE]` 终止帧时为 true。
	Done bool
}
