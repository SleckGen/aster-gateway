package gemini

import (
	"encoding/json"
	"math"
	"time"
)

// Gemini 流转换资源上限。
const (
	// maxStreamEventBytes 是单个 Gemini SSE data 正文的最大字节数。
	maxStreamEventBytes = 2 << 20
	// maxStreamContentParts 是单条流允许处理的最大内容 Part 数量。
	maxStreamContentParts = 4096
	// maxFunctionArgumentsBytes 是单个函数参数对象的最大字节数。
	maxFunctionArgumentsBytes = 8 << 20
	// maxTotalFunctionArgumentsBytes 是单条流全部函数参数的累计上限。
	maxTotalFunctionArgumentsBytes = 16 << 20
)

// openAIChunk 是转换后的 OpenAI Chat Completions 流式块。
type openAIChunk struct {
	// ID 沿用 Gemini 响应标识。
	ID string `json:"id"`
	// Object 固定为 chat.completion.chunk。
	Object string `json:"object"`
	// Created 是首事件生成的固定 Unix 秒数。
	Created int64 `json:"created"`
	// Model 是 Gemini 实际响应模型版本。
	Model string `json:"model"`
	// Choices 保存普通增量；用量块为空数组。
	Choices []openAIChunkChoice `json:"choices"`
	// Usage 仅在调用方请求时出现在最终用量块。
	Usage *openAIUsage `json:"usage,omitempty"`
}

// openAIChunkChoice 描述 OpenAI 流式响应中的一个候选增量。
type openAIChunkChoice struct {
	// Index 固定为零。
	Index int `json:"index"`
	// Delta 保存角色、文本或函数调用增量。
	Delta openAIChunkDelta `json:"delta"`
	// FinishReason 在普通增量中为 null，在终止块中为最终枚举。
	FinishReason *string `json:"finish_reason"`
}

// openAIChunkDelta 描述 OpenAI 候选增量字段。
type openAIChunkDelta struct {
	// Role 只在整条流的第一个下游候选块中为 assistant。
	Role string `json:"role,omitempty"`
	// Content 保存文本增量；指针保留显式空字符串。
	Content *string `json:"content,omitempty"`
	// ToolCalls 保存完整函数调用增量。
	ToolCalls []openAIToolCall `json:"tool_calls,omitempty"`
}

// cumulativeUsage 保存逐字段累计且已经校验单调性的令牌用量。
type cumulativeUsage struct {
	// prompt 保存最新提示令牌数。
	prompt int
	// completion 保存最新候选令牌数。
	completion int
	// total 保存最新总令牌数。
	total int
	// promptSeen 表示上游至少明确提供过一次提示令牌数。
	promptSeen bool
	// completionSeen 表示上游至少明确提供过一次候选令牌数。
	completionSeen bool
	// totalSeen 表示上游至少明确提供过一次总令牌数。
	totalSeen bool
}

// StreamConverter 把 Gemini GenerateContent SSE data 有状态转换为 OpenAI SSE 帧。
//
// StreamConverter 不是并发安全的；调用方必须按上游顺序串行调用 Convert，
// 并在底层 SSE 到达 EOF 时调用 Finish 生成用量块和 `[DONE]`。
type StreamConverter struct {
	// requestedModel 是下游请求中的已校验模型标识。
	requestedModel string
	// includeUsage 表示是否在终止标记前生成最终用量块。
	includeUsage bool
	// now 是生成 OpenAI created 字段的可注入时钟。
	now func() time.Time
	// identitySet 表示已经固定响应 ID、模型版本和创建时间。
	identitySet bool
	// responseID 是当前 Gemini 响应标识。
	responseID string
	// model 是当前 Gemini 实际响应模型版本。
	model string
	// created 是首事件确定的固定 Unix 秒数。
	created int64
	// roleSent 表示 assistant 角色已经出现在一个下游块中。
	roleSent bool
	// terminal 表示已经看到合法 finish reason 或 prompt block。
	terminal bool
	// finished 表示 Finish 已经成功生成 `[DONE]`。
	finished bool
	// generatedParts 统计已经处理的内容 Part。
	generatedParts int
	// toolCount 是下一个 OpenAI 函数调用稳定索引。
	toolCount int
	// toolArgumentBytes 是全部函数参数累计字节数。
	toolArgumentBytes int
	// toolIDs 用于拒绝重复函数调用标识。
	toolIDs map[string]struct{}
	// usage 保存跨事件逐字段更新的累计用量。
	usage cumulativeUsage
	// usageSeen 表示至少出现过一个 usageMetadata 对象。
	usageSeen bool
}

// NewStreamConverter 创建一条独立 Gemini 响应流转换器。
func NewStreamConverter(
	requestedModel string,
	includeUsage bool,
	now func() time.Time,
) *StreamConverter {
	// 1. 创建时不调用时钟，避免无事件流消耗时间值。
	return &StreamConverter{
		requestedModel: requestedModel,
		includeUsage:   includeUsage,
		now:            now,
		toolIDs:        make(map[string]struct{}),
	}
}

// Convert 校验一个 Gemini SSE data 正文并生成零个或多个 OpenAI SSE 帧。
func (c *StreamConverter) Convert(payload []byte) ([]StreamEvent, error) {
	// 1. 空转换器、已完成流和超限事件都属于无效序列。
	if c == nil || c.finished ||
		len(payload) == 0 ||
		len(payload) > maxStreamEventBytes {
		return nil, invalidResponseError()
	}
	if !validModelName(c.requestedModel) {
		return nil, invalidResponseError()
	}

	// 2. 每个 data 正文必须是无重复字段的单个 JSON 对象。
	if _, err := decodeRawObject(payload); err != nil {
		return nil, invalidResponseError()
	}
	var response generateContentResponse
	if err := json.Unmarshal(payload, &response); err != nil {
		return nil, invalidResponseError()
	}
	if err := c.applyIdentity(response.ResponseID, response.ModelVersion); err != nil {
		return nil, err
	}

	// 3. 用量是累计快照，先完整校验再产生任何下游帧。
	if response.UsageMetadata != nil {
		if err := c.applyUsage(*response.UsageMetadata); err != nil {
			return nil, err
		}
		c.usageSeen = true
	}

	// 4. 合法 prompt block 是没有普通候选内容的独立终态。
	if response.PromptFeedback != nil &&
		response.PromptFeedback.BlockReason != "" {
		if c.terminal ||
			c.generatedParts != 0 ||
			!validPromptBlockReason(response.PromptFeedback.BlockReason) ||
			len(response.Candidates) > 1 ||
			validatePromptBlockCandidates(response.Candidates) != nil {
			return nil, invalidResponseError()
		}
		if len(response.Candidates) == 1 &&
			response.Candidates[0].Index != nil &&
			*response.Candidates[0].Index != 0 {
			return nil, invalidResponseError()
		}
		c.terminal = true
		reason := "content_filter"
		return c.marshalDelta(c.withInitialRole(openAIChunkDelta{}), &reason)
	}

	// 5. 终态之后只接受不含候选和 prompt block 的 usage-only 事件。
	if c.terminal {
		if len(response.Candidates) != 0 ||
			response.UsageMetadata == nil {
			return nil, invalidResponseError()
		}
		return nil, nil
	}

	// 6. 无候选的普通累计用量或未来元数据事件不会产生下游内容。
	if len(response.Candidates) == 0 {
		return nil, nil
	}
	if len(response.Candidates) != 1 ||
		(response.Candidates[0].Index != nil &&
			*response.Candidates[0].Index != 0) {
		return nil, invalidResponseError()
	}
	current := response.Candidates[0]
	events := make([]StreamEvent, 0)

	// 7. 候选内容存在时必须是 model 角色，并按 Part 顺序输出增量。
	if current.Content != nil {
		if current.Content.Role != "model" {
			return nil, invalidResponseError()
		}
		for _, rawPart := range current.Content.Parts {
			if c.generatedParts >= maxStreamContentParts {
				return nil, invalidResponseError()
			}
			partIndex := c.generatedParts
			text, toolCall, ignored, err := convertResponsePart(
				rawPart,
				c.responseID,
				partIndex,
			)
			if err != nil {
				return nil, err
			}
			c.generatedParts++
			if ignored {
				continue
			}
			if toolCall != nil {
				argumentsBytes := len(toolCall.Function.Arguments)
				if argumentsBytes > maxFunctionArgumentsBytes ||
					argumentsBytes >
						maxTotalFunctionArgumentsBytes-c.toolArgumentBytes {
					return nil, invalidResponseError()
				}
				if _, duplicate := c.toolIDs[toolCall.ID]; duplicate {
					return nil, invalidResponseError()
				}
				c.toolIDs[toolCall.ID] = struct{}{}
				c.toolArgumentBytes += argumentsBytes
				index := c.toolCount
				c.toolCount++
				toolCall.Index = &index
				partEvents, marshalErr := c.marshalDelta(
					c.withInitialRole(openAIChunkDelta{
						ToolCalls: []openAIToolCall{*toolCall},
					}),
					nil,
				)
				if marshalErr != nil {
					return nil, marshalErr
				}
				events = append(events, partEvents...)
				continue
			}
			if c.toolCount > 0 {
				return nil, invalidResponseError()
			}
			value := text
			partEvents, marshalErr := c.marshalDelta(
				c.withInitialRole(openAIChunkDelta{Content: &value}),
				nil,
			)
			if marshalErr != nil {
				return nil, marshalErr
			}
			events = append(events, partEvents...)
		}
	}

	// 8. finish-only candidate 合法；停止原因单独生成最终 choice 块。
	if current.FinishReason != "" {
		finishReason, err := mapFinishReason(current.FinishReason)
		if err != nil {
			return nil, err
		}
		if finishReason == "stop" && c.toolCount > 0 {
			finishReason = "tool_calls"
		}
		c.terminal = true
		finishEvents, marshalErr := c.marshalDelta(
			c.withInitialRole(openAIChunkDelta{}),
			&finishReason,
		)
		if marshalErr != nil {
			return nil, marshalErr
		}
		events = append(events, finishEvents...)
	}
	return events, nil
}

// Finish 验证正常终态并生成可选用量块和 `[DONE]`。
func (c *StreamConverter) Finish() ([]StreamEvent, error) {
	// 1. 未看到合法终态、未建立身份或重复完成都表示事件序列无效。
	if c == nil || !c.terminal || !c.identitySet || c.finished {
		return nil, invalidResponseError()
	}

	// 2. 只要见过用量对象，EOF 前都必须验证最终跨字段一致性。
	var finalUsage *openAIUsage
	if c.usageSeen {
		usage, err := c.currentUsage()
		if err != nil {
			return nil, err
		}
		finalUsage = &usage
	}

	// 3. includeUsage 只控制输出，不改变上游快照的验证强度。
	c.finished = true
	events := make([]StreamEvent, 0, 2)
	if c.includeUsage && finalUsage != nil {
		chunk := c.baseChunk([]openAIChunkChoice{})
		chunk.Usage = finalUsage
		usageEvents, err := marshalStreamChunk(chunk)
		if err != nil {
			c.finished = false
			return nil, err
		}
		events = append(events, usageEvents...)
	}

	// 4. `[DONE]` 是唯一 Done 为 true 的下游帧。
	events = append(events, StreamEvent{
		Bytes: []byte("data: [DONE]\n\n"),
		Done:  true,
	})
	return events, nil
}

// applyIdentity 固定并验证跨事件响应身份。
func (c *StreamConverter) applyIdentity(responseID string, modelVersion string) error {
	// 1. 首事件必须提供非空、无外围空白的身份字段。
	if !c.identitySet {
		if !validResponseIdentity(responseID, modelVersion) {
			return invalidResponseError()
		}
		created, err := unixNow(c.now)
		if err != nil {
			return err
		}
		c.responseID = responseID
		c.model = modelVersion
		c.created = created
		c.identitySet = true
		return nil
	}

	// 2. 后续事件可省略 protobuf 字段，但出现时必须保持完全一致。
	if (responseID != "" && responseID != c.responseID) ||
		(modelVersion != "" && modelVersion != c.model) {
		return invalidResponseError()
	}
	return nil
}

// applyUsage 合并一次累计用量快照并拒绝字段回退。
func (c *StreamConverter) applyUsage(metadata UsageMetadata) error {
	// 1. 每个出现字段必须有效且不小于此前观察值。
	if metadata.PromptTokenCount != nil {
		value, err := optionalUsageCount(metadata.PromptTokenCount)
		if err != nil || (c.usage.promptSeen && value < c.usage.prompt) {
			return invalidResponseError()
		}
		c.usage.prompt = value
		c.usage.promptSeen = true
	}
	if metadata.CandidatesTokenCount != nil {
		value, err := optionalUsageCount(metadata.CandidatesTokenCount)
		if err != nil || (c.usage.completionSeen && value < c.usage.completion) {
			return invalidResponseError()
		}
		c.usage.completion = value
		c.usage.completionSeen = true
	}
	if metadata.TotalTokenCount != nil {
		value, err := optionalUsageCount(metadata.TotalTokenCount)
		if err != nil || (c.usage.totalSeen && value < c.usage.total) {
			return invalidResponseError()
		}
		c.usage.total = value
		c.usage.totalSeen = true
	}

	// 2. 本事件更新 total 时校验完整快照；跨事件临时缺口留待后续更新或 Finish。
	if metadata.TotalTokenCount != nil &&
		(c.usage.prompt > math.MaxInt-c.usage.completion ||
			c.usage.total < c.usage.prompt+c.usage.completion) {
		return invalidResponseError()
	}
	return nil
}

// currentUsage 把当前累计状态转换为 OpenAI 用量。
func (c *StreamConverter) currentUsage() (openAIUsage, error) {
	// 1. 未出现字段按 protobuf 标量零值处理。
	metadata := UsageMetadata{}
	prompt := int64(c.usage.prompt)
	completion := int64(c.usage.completion)
	total := int64(c.usage.total)
	if c.usage.promptSeen {
		metadata.PromptTokenCount = &prompt
	}
	if c.usage.completionSeen {
		metadata.CandidatesTokenCount = &completion
	}
	if c.usage.totalSeen {
		metadata.TotalTokenCount = &total
	}
	return convertUsageSnapshot(metadata)
}

// withInitialRole 把 assistant 角色放入第一条候选块。
func (c *StreamConverter) withInitialRole(delta openAIChunkDelta) openAIChunkDelta {
	// 1. 角色只发送一次，并可与首个文本、函数或终止增量合并。
	if !c.roleSent {
		delta.Role = "assistant"
		c.roleSent = true
	}
	return delta
}

// baseChunk 使用当前响应身份构造 OpenAI 流式块。
func (c *StreamConverter) baseChunk(
	choices []openAIChunkChoice,
) openAIChunk {
	// 1. 身份和 created 在首事件后保持不变。
	return openAIChunk{
		ID:      c.responseID,
		Object:  "chat.completion.chunk",
		Created: c.created,
		Model:   c.model,
		Choices: choices,
	}
}

// marshalDelta 把一个候选增量编码为完整 SSE 帧。
func (c *StreamConverter) marshalDelta(
	delta openAIChunkDelta,
	finishReason *string,
) ([]StreamEvent, error) {
	// 1. Gemini 只映射索引为零的单候选 OpenAI 流。
	chunk := c.baseChunk([]openAIChunkChoice{{
		Index:        0,
		Delta:        delta,
		FinishReason: finishReason,
	}})
	return marshalStreamChunk(chunk)
}

// marshalStreamChunk 把 OpenAI 流式块编码为完整 data SSE 帧。
func marshalStreamChunk(chunk openAIChunk) ([]StreamEvent, error) {
	// 1. JSON 编码失败统一视为无效响应，不返回部分帧。
	encoded, err := json.Marshal(chunk)
	if err != nil {
		return nil, invalidResponseError()
	}

	// 2. 每个业务块使用一个 data 行和一个结尾空行。
	frame := make([]byte, 0, len(encoded)+8)
	frame = append(frame, "data: "...)
	frame = append(frame, encoded...)
	frame = append(frame, '\n', '\n')
	return []StreamEvent{{Bytes: frame}}, nil
}
