package anthropic

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"
	"time"
)

// openAICompletion 是转换后的 OpenAI Chat Completions 非流式响应。
type openAICompletion struct {
	// ID 沿用 Anthropic 消息标识。
	ID string `json:"id"`
	// Object 固定为 chat.completion。
	Object string `json:"object"`
	// Created 是客户端时钟生成的 Unix 秒数。
	Created int64 `json:"created"`
	// Model 是 Anthropic 实际响应模型。
	Model string `json:"model"`
	// Choices 当前仅包含索引为零的单个候选。
	Choices []openAIChoice `json:"choices"`
	// Usage 保存转换后的令牌用量。
	Usage openAIUsage `json:"usage"`
}

// openAIChoice 描述一个 OpenAI 非流式候选。
type openAIChoice struct {
	// Index 固定为零。
	Index int `json:"index"`
	// Message 保存转换后的 assistant 消息。
	Message openAIMessage `json:"message"`
	// FinishReason 保存 OpenAI 兼容停止原因。
	FinishReason string `json:"finish_reason"`
}

// openAIMessage 描述转换后的 OpenAI assistant 消息。
type openAIMessage struct {
	// Role 固定为 assistant。
	Role string `json:"role"`
	// Content 保存拼接后的文本；仅工具响应时为 null。
	Content *string `json:"content"`
	// ToolCalls 按 Anthropic 内容块顺序保存工具调用。
	ToolCalls []openAIToolCall `json:"tool_calls,omitempty"`
}

// openAIToolCall 描述一个 OpenAI 函数工具调用。
type openAIToolCall struct {
	// Index 仅在流式增量中出现。
	Index *int `json:"index,omitempty"`
	// ID 沿用 Anthropic tool_use 标识。
	ID string `json:"id,omitempty"`
	// Type 固定为 function。
	Type string `json:"type,omitempty"`
	// Function 保存函数名与参数字符串。
	Function openAIFunction `json:"function"`
}

// openAIFunction 描述 OpenAI 函数调用负载。
type openAIFunction struct {
	// Name 是函数名；纯参数增量中省略。
	Name string `json:"name,omitempty"`
	// Arguments 是紧凑 JSON 或流式 JSON 增量。
	Arguments string `json:"arguments"`
}

// openAIUsage 描述 OpenAI 兼容令牌用量。
type openAIUsage struct {
	// PromptTokens 映射 Anthropic input_tokens。
	PromptTokens int `json:"prompt_tokens"`
	// CompletionTokens 映射 Anthropic output_tokens。
	CompletionTokens int `json:"completion_tokens"`
	// TotalTokens 是输入与输出令牌数之和。
	TotalTokens int `json:"total_tokens"`
}

// cumulativeUsage 保存已经完成存在性校验的累计令牌用量。
type cumulativeUsage struct {
	// inputTokens 是累计输入令牌数。
	inputTokens int
	// outputTokens 是累计输出令牌数。
	outputTokens int
	// cacheCreationInputTokens 是累计提示缓存写入令牌数。
	cacheCreationInputTokens int
	// cacheReadInputTokens 是累计提示缓存读取令牌数。
	cacheReadInputTokens int
}

// ConvertMessageResponse 把一条已解码的 Anthropic 消息转换为 OpenAI 兼容 JSON。
func ConvertMessageResponse(
	response MessageResponse,
	now func() time.Time,
) ([]byte, error) {
	// 1. 校验消息身份、角色、内容集合和可重复的创建时间。
	if response.Type != "message" ||
		response.Role != "assistant" ||
		strings.TrimSpace(response.ID) == "" ||
		strings.TrimSpace(response.Model) == "" ||
		response.Content == nil ||
		response.StopReason == nil ||
		response.Usage == nil {
		return nil, invalidResponseError()
	}
	created, err := unixNow(now)
	if err != nil {
		return nil, err
	}

	// 2. 按内容块顺序拼接文本并把工具输入编码为紧凑 JSON 字符串。
	var text strings.Builder
	hasText := false
	toolCalls := make([]openAIToolCall, 0)
	toolIDs := make(map[string]struct{})
	for _, block := range response.Content {
		switch block.Type {
		case "text":
			hasText = true
			text.WriteString(block.Text)
		case "tool_use":
			toolCall, convertErr := convertToolUseBlock(block)
			if convertErr != nil {
				return nil, convertErr
			}
			if _, exists := toolIDs[toolCall.ID]; exists {
				return nil, invalidResponseError()
			}
			toolIDs[toolCall.ID] = struct{}{}
			toolCalls = append(toolCalls, toolCall)
		default:
			return nil, invalidResponseError()
		}
	}

	// 3. 映射停止原因并验证其与工具调用内容的一致性。
	finishReason, err := mapStopReason(*response.StopReason)
	if err != nil {
		return nil, err
	}
	if finishReason == "tool_calls" && len(toolCalls) == 0 {
		return nil, invalidResponseError()
	}

	// 4. 校验用量并构造 OpenAI 消息，其中纯工具响应使用 null content。
	usage, err := convertUsage(*response.Usage)
	if err != nil {
		return nil, err
	}
	var content *string
	if hasText {
		value := text.String()
		content = &value
	}
	completion := openAICompletion{
		ID:      response.ID,
		Object:  "chat.completion",
		Created: created,
		Model:   response.Model,
		Choices: []openAIChoice{{
			Index: 0,
			Message: openAIMessage{
				Role:      "assistant",
				Content:   content,
				ToolCalls: toolCalls,
			},
			FinishReason: finishReason,
		}},
		Usage: usage,
	}

	// 5. 输出不带额外空白或尾随换行的稳定 JSON。
	encoded, err := json.Marshal(completion)
	if err != nil {
		return nil, invalidResponseError()
	}
	return encoded, nil
}

// unixNow 调用注入时钟并返回可用于 OpenAI created 字段的 Unix 秒数。
func unixNow(now func() time.Time) (int64, error) {
	// 1. 未注入时钟时使用标准库当前时间。
	if now == nil {
		now = time.Now
	}

	// 2. OpenAI created 字段不接受 Unix 纪元之前的时间。
	created := now().Unix()
	if created < 0 {
		return 0, invalidResponseError()
	}
	return created, nil
}

// convertToolUseBlock 把 Anthropic tool_use 块转换为 OpenAI 函数调用。
func convertToolUseBlock(block ContentBlock) (openAIToolCall, error) {
	// 1. 工具调用标识、函数名和输入对象都必须存在且合法。
	if strings.TrimSpace(block.ID) == "" || strings.TrimSpace(block.Name) == "" {
		return openAIToolCall{}, invalidResponseError()
	}
	arguments, err := compactJSONObject(block.Input)
	if err != nil {
		return openAIToolCall{}, err
	}

	// 2. 非流式工具调用不携带流式 index 字段。
	return openAIToolCall{
		ID:   block.ID,
		Type: "function",
		Function: openAIFunction{
			Name:      block.Name,
			Arguments: arguments,
		},
	}, nil
}

// compactJSONObject 校验原始 JSON 必须为对象并返回紧凑编码。
func compactJSONObject(raw json.RawMessage) (string, error) {
	// 1. 空值、null、数组和标量都不是合法的工具输入对象。
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return "", invalidResponseError()
	}
	if err := validateJSONNoDuplicateFields(trimmed); err != nil {
		return "", invalidResponseError()
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &object); err != nil || object == nil {
		return "", invalidResponseError()
	}

	// 2. json.Compact 保留对象成员顺序并移除无意义空白。
	var compact bytes.Buffer
	if err := json.Compact(&compact, trimmed); err != nil {
		return "", invalidResponseError()
	}
	return compact.String(), nil
}

// mapStopReason 把受支持的 Anthropic 停止原因映射为 OpenAI 枚举。
func mapStopReason(reason string) (string, error) {
	// 1. 仅设计文档明确支持的停止原因可以进入公共响应。
	switch reason {
	case "end_turn", "stop_sequence":
		return "stop", nil
	case "max_tokens", "model_context_window_exceeded":
		return "length", nil
	case "tool_use":
		return "tool_calls", nil
	case "refusal":
		return "content_filter", nil
	default:
		return "", invalidResponseError()
	}
}

// convertUsage 校验 Anthropic 用量并转换为 OpenAI 用量。
func convertUsage(usage Usage) (openAIUsage, error) {
	// 1. input_tokens 与 output_tokens 必须明确存在，null 和缺失都不能冒充零。
	if usage.InputTokens == nil || usage.OutputTokens == nil {
		return openAIUsage{}, invalidResponseError()
	}
	cumulative := cumulativeUsage{
		inputTokens:  *usage.InputTokens,
		outputTokens: *usage.OutputTokens,
		cacheCreationInputTokens: optionalUsageValue(
			usage.CacheCreationInputTokens,
		),
		cacheReadInputTokens: optionalUsageValue(usage.CacheReadInputTokens),
	}
	return convertCumulativeUsage(cumulative)
}

// convertCumulativeUsage 校验累计用量并生成 OpenAI 用量。
func convertCumulativeUsage(usage cumulativeUsage) (openAIUsage, error) {
	// 1. 所有公开及缓存用量都不得为负数。
	if usage.inputTokens < 0 ||
		usage.outputTokens < 0 ||
		usage.cacheCreationInputTokens < 0 ||
		usage.cacheReadInputTokens < 0 {
		return openAIUsage{}, invalidResponseError()
	}

	// 2. 加法前检查平台 int 上限，避免恶意上游生成负 total_tokens。
	if usage.inputTokens > math.MaxInt-usage.outputTokens {
		return openAIUsage{}, invalidResponseError()
	}

	// 3. 按协议约定仅以 input_tokens 与 output_tokens 计算 OpenAI 总量。
	return openAIUsage{
		PromptTokens:     usage.inputTokens,
		CompletionTokens: usage.outputTokens,
		TotalTokens:      usage.inputTokens + usage.outputTokens,
	}, nil
}

// optionalUsageValue 把缺失的可选缓存用量规范化为零。
func optionalUsageValue(value *int) int {
	// 1. Anthropic 省略未启用的缓存字段时与显式零语义相同。
	if value == nil {
		return 0
	}
	return *value
}

// invalidResponseError 构造不携带上游内容的稳定响应错误。
func invalidResponseError() error {
	// 1. 每次返回独立错误值，供调用方附加未来安全元数据。
	return &Error{Kind: ErrInvalidResponse}
}
