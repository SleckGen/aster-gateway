package anthropic

import (
	"encoding/json"
	"strings"
	"time"
)

// 流转换限制防止跨大量小事件累积无界工具参数。
const (
	// maxStreamToolArgumentsBytes 是单个流式工具调用累计参数允许的最大字节数。
	maxStreamToolArgumentsBytes = 8 << 20
	// maxStreamTotalToolArgumentsBytes 是单条消息全部工具参数累计允许的最大字节数。
	maxStreamTotalToolArgumentsBytes = 16 << 20
	// maxStreamContentBlocks 是单条消息允许开始的最大内容块数量。
	maxStreamContentBlocks = 4096
)

// openAIChunk 是转换后的 OpenAI Chat Completions 流式块。
type openAIChunk struct {
	// ID 沿用 Anthropic 消息标识。
	ID string `json:"id"`
	// Object 固定为 chat.completion.chunk。
	Object string `json:"object"`
	// Created 是流开始时由注入时钟生成的 Unix 秒数。
	Created int64 `json:"created"`
	// Model 是 Anthropic 实际响应模型。
	Model string `json:"model"`
	// Choices 保存普通增量；用量块为空数组。
	Choices []openAIChunkChoice `json:"choices"`
	// Usage 仅在调用方请求 include_usage 时出现在最终用量块。
	Usage *openAIUsage `json:"usage,omitempty"`
}

// openAIChunkChoice 描述 OpenAI 流式响应中的一个候选增量。
type openAIChunkChoice struct {
	// Index 固定为零。
	Index int `json:"index"`
	// Delta 保存角色、文本或工具调用增量。
	Delta openAIChunkDelta `json:"delta"`
	// FinishReason 在普通增量中为 null，在 message_delta 中为最终枚举。
	FinishReason *string `json:"finish_reason"`
}

// openAIChunkDelta 描述 OpenAI 候选的增量字段。
type openAIChunkDelta struct {
	// Role 仅在 message_start 转换出的首块中为 assistant。
	Role string `json:"role,omitempty"`
	// Content 保存非空文本增量。
	Content string `json:"content,omitempty"`
	// ToolCalls 保存工具声明或参数增量。
	ToolCalls []openAIToolCall `json:"tool_calls,omitempty"`
}

// streamBlockState 保存一个已经开始的 Anthropic 内容块状态。
type streamBlockState struct {
	// kind 是 text 或 tool_use。
	kind string
	// stopped 表示已经收到对应 content_block_stop。
	stopped bool
	// toolIndex 是该工具调用在 OpenAI tool_calls 中的稳定索引。
	toolIndex int
	// arguments 保存工具参数的累计 JSON 文本。
	arguments strings.Builder
	// initialArguments 表示 content_block_start 已提供非空对象参数。
	initialArguments bool
}

// StreamConverter 把一条 Anthropic SSE 消息流有状态地转换为 OpenAI SSE 帧。
//
// StreamConverter 不是并发安全的；调用方必须按照上游事件顺序串行调用 Convert，
// 并在底层流到达 EOF 时调用 Finish 验证 message_stop。
type StreamConverter struct {
	// includeUsage 表示是否在终止标记前生成最终用量块。
	includeUsage bool
	// now 是生成 OpenAI created 字段的可注入时钟。
	now func() time.Time
	// started 表示已经处理 message_start。
	started bool
	// messageDeltaSeen 表示已经进入一个或多个 message_delta 组成的消息级阶段。
	messageDeltaSeen bool
	// finishReasonSeen 表示某个 message_delta 已经提供最终停止原因。
	finishReasonSeen bool
	// terminal 表示已经处理 message_stop 或 error。
	terminal bool
	// completed 表示流通过 message_stop 正常结束。
	completed bool
	// terminalErr 保存流内错误供 Finish 返回稳定分类。
	terminalErr error
	// id 是当前 Anthropic 消息标识。
	id string
	// model 是当前 Anthropic 响应模型。
	model string
	// created 是首事件生成的固定 Unix 秒数。
	created int64
	// usage 保存消息开始和消息级增量合并后的累计用量。
	usage cumulativeUsage
	// blocks 按 Anthropic 内容块索引保存生命周期状态。
	blocks map[int]*streamBlockState
	// toolIDs 用于拒绝重复 Anthropic 工具调用标识。
	toolIDs map[string]struct{}
	// nextToolIndex 是下一个 OpenAI 工具调用索引。
	nextToolIndex int
	// toolArgumentBytes 是所有工具参数当前累计占用的字节数。
	toolArgumentBytes int
}

// NewStreamConverter 创建一条独立 Anthropic 消息流的转换器。
func NewStreamConverter(
	includeUsage bool,
	now func() time.Time,
) *StreamConverter {
	// 1. 初始化所有映射，创建时不调用时钟，避免无事件流消耗时间值。
	return &StreamConverter{
		includeUsage: includeUsage,
		now:          now,
		blocks:       make(map[int]*streamBlockState),
		toolIDs:      make(map[string]struct{}),
	}
}

// Convert 校验一个 Anthropic SSE 事件并生成零个或多个完整 OpenAI SSE 帧。
func (c *StreamConverter) Convert(
	eventName string,
	payload []byte,
) ([]StreamEvent, error) {
	// 1. 转换器为空或已经终止时，任何后续事件都属于非法序列。
	if c == nil || c.terminal {
		return nil, invalidResponseError()
	}

	// 2. 所有事件先拒绝任意层级重复 JSON 字段和尾随内容。
	if err := validateJSONNoDuplicateFields(payload); err != nil {
		return nil, invalidResponseError()
	}

	// 3. SSE event 名称必须与 JSON type 完全一致。
	var envelope StreamEnvelope
	if err := json.Unmarshal(payload, &envelope); err != nil ||
		strings.TrimSpace(envelope.Type) == "" ||
		eventName != envelope.Type {
		return nil, invalidResponseError()
	}

	// 4. 已知事件交给专用状态转换，未知未来事件安全忽略。
	switch envelope.Type {
	case "message_start":
		return c.convertMessageStart(payload)
	case "content_block_start":
		return c.convertContentBlockStart(payload)
	case "content_block_delta":
		return c.convertContentBlockDelta(payload)
	case "content_block_stop":
		return c.convertContentBlockStop(payload)
	case "message_delta":
		return c.convertMessageDelta(payload)
	case "message_stop":
		return c.convertMessageStop(payload)
	case "ping":
		return c.convertPing(payload)
	case "error":
		return c.convertStreamError(payload)
	default:
		return nil, nil
	}
}

// Finish 验证底层 SSE 到达 EOF 前是否已经收到正常 message_stop。
func (c *StreamConverter) Finish() error {
	// 1. 空转换器或尚未收到终止事件表示上游提前断流。
	if c == nil || !c.terminal {
		return &Error{Kind: ErrUnavailable}
	}

	// 2. 正常 message_stop 可以安全结束，流内错误则保留其稳定分类。
	if c.completed {
		return nil
	}
	if c.terminalErr != nil {
		return c.terminalErr
	}
	return &Error{Kind: ErrUnavailable}
}

// convertMessageStart 转换 message_start 并建立消息级状态。
func (c *StreamConverter) convertMessageStart(payload []byte) ([]StreamEvent, error) {
	// 1. message_start 只能出现一次且必须是第一项已知业务事件。
	if c.started || c.messageDeltaSeen || len(c.blocks) != 0 {
		return nil, invalidResponseError()
	}
	var event MessageStartEvent
	if err := json.Unmarshal(payload, &event); err != nil ||
		event.Type != "message_start" ||
		event.Message.Type != "message" ||
		event.Message.Role != "assistant" ||
		strings.TrimSpace(event.Message.ID) == "" ||
		strings.TrimSpace(event.Message.Model) == "" ||
		event.Message.Content == nil ||
		len(event.Message.Content) != 0 ||
		event.Message.StopReason != nil ||
		event.Message.Usage == nil {
		return nil, invalidResponseError()
	}

	// 2. 校验起始用量并在首事件到达时冻结 created 时间。
	usage, err := convertUsage(*event.Message.Usage)
	if err != nil {
		return nil, err
	}
	created, err := unixNow(c.now)
	if err != nil {
		return nil, err
	}

	// 3. 保存消息身份、用量和生命周期状态。
	c.started = true
	c.id = event.Message.ID
	c.model = event.Message.Model
	c.created = created
	c.usage = cumulativeUsage{
		inputTokens:  usage.PromptTokens,
		outputTokens: usage.CompletionTokens,
		cacheCreationInputTokens: optionalUsageValue(
			event.Message.Usage.CacheCreationInputTokens,
		),
		cacheReadInputTokens: optionalUsageValue(
			event.Message.Usage.CacheReadInputTokens,
		),
	}

	// 4. OpenAI 首块只声明 assistant 角色，finish_reason 保持 null。
	chunk := c.baseChunk([]openAIChunkChoice{{
		Index: 0,
		Delta: openAIChunkDelta{Role: "assistant"},
	}})
	return marshalStreamChunk(chunk)
}

// convertContentBlockStart 转换文本或工具调用内容块的开始事件。
func (c *StreamConverter) convertContentBlockStart(payload []byte) ([]StreamEvent, error) {
	// 1. 内容块只能在 message_start 之后、message_delta 之前首次开始。
	if !c.started || c.messageDeltaSeen {
		return nil, invalidResponseError()
	}
	var event ContentBlockStartEvent
	if err := json.Unmarshal(payload, &event); err != nil ||
		event.Type != "content_block_start" ||
		event.Index == nil ||
		*event.Index < 0 {
		return nil, invalidResponseError()
	}
	if _, exists := c.blocks[*event.Index]; exists {
		return nil, invalidResponseError()
	}
	if len(c.blocks) >= maxStreamContentBlocks {
		return nil, invalidResponseError()
	}

	// 2. 文本块保存生命周期状态，并仅为非空起始文本生成增量。
	if event.ContentBlock.Type == "text" {
		c.blocks[*event.Index] = &streamBlockState{kind: "text"}
		if event.ContentBlock.Text == "" {
			return nil, nil
		}
		return c.marshalDelta(openAIChunkDelta{Content: event.ContentBlock.Text}, nil)
	}

	// 3. 工具块校验身份、对象参数和唯一 ID，并按首次出现顺序分配索引。
	if event.ContentBlock.Type != "tool_use" ||
		strings.TrimSpace(event.ContentBlock.ID) == "" ||
		strings.TrimSpace(event.ContentBlock.Name) == "" {
		return nil, invalidResponseError()
	}
	if _, exists := c.toolIDs[event.ContentBlock.ID]; exists {
		return nil, invalidResponseError()
	}
	arguments, err := compactJSONObject(event.ContentBlock.Input)
	if err != nil {
		return nil, err
	}
	toolIndex := c.nextToolIndex
	c.nextToolIndex++
	c.toolIDs[event.ContentBlock.ID] = struct{}{}

	// 4. Anthropic 的空起始对象不立即输出，避免与后续 partial_json 重复拼接。
	state := &streamBlockState{
		kind:      "tool_use",
		toolIndex: toolIndex,
	}
	outputArguments := ""
	if arguments != "{}" {
		// 非空初始参数同时受单工具上限和整条消息累计上限约束。
		if len(arguments) > maxStreamToolArgumentsBytes ||
			len(arguments) > maxStreamTotalToolArgumentsBytes-c.toolArgumentBytes {
			return nil, invalidResponseError()
		}
		state.initialArguments = true
		state.arguments.WriteString(arguments)
		c.toolArgumentBytes += len(arguments)
		outputArguments = arguments
	}
	c.blocks[*event.Index] = state

	// 5. 首个工具增量完整声明索引、ID、类型、函数名和可用初始参数。
	index := toolIndex
	return c.marshalDelta(openAIChunkDelta{
		ToolCalls: []openAIToolCall{{
			Index: &index,
			ID:    event.ContentBlock.ID,
			Type:  "function",
			Function: openAIFunction{
				Name:      event.ContentBlock.Name,
				Arguments: outputArguments,
			},
		}},
	}, nil)
}

// convertContentBlockDelta 转换文本或工具 JSON 参数增量。
func (c *StreamConverter) convertContentBlockDelta(payload []byte) ([]StreamEvent, error) {
	// 1. 增量只能作用于尚未停止的已知内容块。
	if !c.started || c.messageDeltaSeen {
		return nil, invalidResponseError()
	}
	var event ContentBlockDeltaEvent
	if err := json.Unmarshal(payload, &event); err != nil ||
		event.Type != "content_block_delta" ||
		event.Index == nil ||
		*event.Index < 0 {
		return nil, invalidResponseError()
	}
	state, exists := c.blocks[*event.Index]
	if !exists || state.stopped {
		return nil, invalidResponseError()
	}

	// 2. text_delta 只能追加到文本块，空增量不产生下游事件。
	if event.Delta.Type == "text_delta" {
		if state.kind != "text" {
			return nil, invalidResponseError()
		}
		if event.Delta.Text == "" {
			return nil, nil
		}
		return c.marshalDelta(openAIChunkDelta{Content: event.Delta.Text}, nil)
	}

	// 3. input_json_delta 只能追加到未携带非空初始参数的工具块。
	if event.Delta.Type != "input_json_delta" ||
		state.kind != "tool_use" ||
		state.initialArguments {
		return nil, invalidResponseError()
	}
	if event.Delta.PartialJSON == "" {
		return nil, nil
	}
	if state.arguments.Len()+len(event.Delta.PartialJSON) > maxStreamToolArgumentsBytes {
		return nil, invalidResponseError()
	}
	if len(event.Delta.PartialJSON) >
		maxStreamTotalToolArgumentsBytes-c.toolArgumentBytes {
		return nil, invalidResponseError()
	}
	state.arguments.WriteString(event.Delta.PartialJSON)
	c.toolArgumentBytes += len(event.Delta.PartialJSON)

	// 4. 参数增量仅携带稳定工具索引和原始 partial_json 字符串。
	index := state.toolIndex
	return c.marshalDelta(openAIChunkDelta{
		ToolCalls: []openAIToolCall{{
			Index: &index,
			Function: openAIFunction{
				Arguments: event.Delta.PartialJSON,
			},
		}},
	}, nil)
}

// convertContentBlockStop 校验内容块完整性并结束其生命周期。
func (c *StreamConverter) convertContentBlockStop(payload []byte) ([]StreamEvent, error) {
	// 1. 停止事件必须对应尚未结束的已知内容块。
	if !c.started || c.messageDeltaSeen {
		return nil, invalidResponseError()
	}
	var event ContentBlockStopEvent
	if err := json.Unmarshal(payload, &event); err != nil ||
		event.Type != "content_block_stop" ||
		event.Index == nil ||
		*event.Index < 0 {
		return nil, invalidResponseError()
	}
	state, exists := c.blocks[*event.Index]
	if !exists || state.stopped {
		return nil, invalidResponseError()
	}

	// 2. 文本块无需额外负载即可结束。
	if state.kind == "text" {
		state.stopped = true
		return nil, nil
	}

	// 3. 工具参数必须在块停止时组成完整 JSON 对象。
	arguments := state.arguments.String()
	if arguments == "" {
		arguments = "{}"
	}
	if _, err := compactJSONObject([]byte(arguments)); err != nil {
		return nil, err
	}
	state.stopped = true

	// 4. 没有任何 partial_json 时补发空对象，保证最终 arguments 是合法 JSON。
	if state.arguments.Len() != 0 {
		return nil, nil
	}
	index := state.toolIndex
	return c.marshalDelta(openAIChunkDelta{
		ToolCalls: []openAIToolCall{{
			Index: &index,
			Function: openAIFunction{
				Arguments: "{}",
			},
		}},
	}, nil)
}

// convertMessageDelta 转换最终停止原因并更新累计用量。
func (c *StreamConverter) convertMessageDelta(payload []byte) ([]StreamEvent, error) {
	// 1. 一个或多个 message_delta 只能在所有内容块停止后出现。
	if !c.started || !c.allBlocksStopped() {
		return nil, invalidResponseError()
	}
	var event MessageDeltaEvent
	if err := json.Unmarshal(payload, &event); err != nil ||
		event.Type != "message_delta" {
		return nil, invalidResponseError()
	}
	c.messageDeltaSeen = true

	// 2. usage 可以独立出现多次，每个出现字段都必须保持累计值单调不减。
	if event.Usage != nil {
		if err := c.applyUsageDelta(*event.Usage); err != nil {
			return nil, err
		}
	}

	// 3. 没有停止原因的消息级更新不产生 OpenAI 事件，等待后续 message_delta。
	if event.Delta.StopReason == nil {
		return nil, nil
	}

	// 4. 最终停止原因只能出现一次，并且必须与是否存在工具调用保持一致。
	if c.finishReasonSeen {
		return nil, invalidResponseError()
	}
	finishReason, err := mapStopReason(*event.Delta.StopReason)
	if err != nil {
		return nil, err
	}
	if finishReason == "tool_calls" && c.nextToolIndex == 0 {
		return nil, invalidResponseError()
	}
	c.finishReasonSeen = true

	// 5. OpenAI 结束块包含空 delta 和已映射的 finish_reason。
	return c.marshalDelta(openAIChunkDelta{}, &finishReason)
}

// applyUsageDelta 合并 message_delta 提供的可选累计用量字段。
func (c *StreamConverter) applyUsageDelta(delta UsageDelta) error {
	// 1. 每个出现字段都必须为非负数且不能小于已经观察到的累计值。
	if delta.InputTokens != nil {
		if *delta.InputTokens < c.usage.inputTokens {
			return invalidResponseError()
		}
		c.usage.inputTokens = *delta.InputTokens
	}
	if delta.OutputTokens != nil {
		if *delta.OutputTokens < c.usage.outputTokens {
			return invalidResponseError()
		}
		c.usage.outputTokens = *delta.OutputTokens
	}
	if delta.CacheCreationInputTokens != nil {
		if *delta.CacheCreationInputTokens <
			c.usage.cacheCreationInputTokens {
			return invalidResponseError()
		}
		c.usage.cacheCreationInputTokens = *delta.CacheCreationInputTokens
	}
	if delta.CacheReadInputTokens != nil {
		if *delta.CacheReadInputTokens < c.usage.cacheReadInputTokens {
			return invalidResponseError()
		}
		c.usage.cacheReadInputTokens = *delta.CacheReadInputTokens
	}

	// 2. 统一复用完整用量校验，防止字段和总量计算出现负数或溢出前置状态。
	if _, err := convertCumulativeUsage(c.usage); err != nil {
		return err
	}
	return nil
}

// convertMessageStop 转换唯一正常终止事件及可选最终用量块。
func (c *StreamConverter) convertMessageStop(payload []byte) ([]StreamEvent, error) {
	// 1. message_stop 必须位于至少一个 message_delta 和最终停止原因之后。
	if !c.started ||
		!c.messageDeltaSeen ||
		!c.finishReasonSeen ||
		!c.allBlocksStopped() {
		return nil, invalidResponseError()
	}
	var event MessageStopEvent
	if err := json.Unmarshal(payload, &event); err != nil || event.Type != "message_stop" {
		return nil, invalidResponseError()
	}

	// 2. 先标记正常终止，确保之后的任何事件都被拒绝。
	c.terminal = true
	c.completed = true
	events := make([]StreamEvent, 0, 2)

	// 3. include_usage 启用时，在终止标记前生成 choices 为空的累计用量块。
	if c.includeUsage {
		usage, err := convertCumulativeUsage(c.usage)
		if err != nil {
			c.completed = false
			c.terminalErr = err
			return nil, err
		}
		chunk := c.baseChunk([]openAIChunkChoice{})
		chunk.Usage = &usage
		usageEvents, err := marshalStreamChunk(chunk)
		if err != nil {
			c.completed = false
			c.terminalErr = err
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

// convertPing 校验 ping 负载并保持下游业务流静默。
func (c *StreamConverter) convertPing(payload []byte) ([]StreamEvent, error) {
	// 1. ping 可以在 message_stop 之前任意出现，但负载类型必须正确。
	var event PingEvent
	if err := json.Unmarshal(payload, &event); err != nil || event.Type != "ping" {
		return nil, invalidResponseError()
	}
	return nil, nil
}

// convertStreamError 把 Anthropic error 事件转换为稳定且脱敏的流错误。
func (c *StreamConverter) convertStreamError(payload []byte) ([]StreamEvent, error) {
	// 1. error 对象必须包含机器可读类型，但其 message 永不进入返回错误。
	var event StreamErrorEvent
	if err := json.Unmarshal(payload, &event); err != nil ||
		event.Type != "error" ||
		strings.TrimSpace(event.Error.Type) == "" {
		return nil, invalidResponseError()
	}

	// 2. 流内错误是终止事件，后续 Convert 调用必须失败。
	streamErr := &Error{
		Kind: ErrStreamError,
		Type: safeDiagnosticToken(event.Error.Type, 64),
	}
	c.terminal = true
	c.terminalErr = streamErr
	return nil, streamErr
}

// allBlocksStopped 判断所有已开始内容块是否都已正常结束。
func (c *StreamConverter) allBlocksStopped() bool {
	// 1. 空内容消息没有活动块，可以直接进入 message_delta。
	for _, block := range c.blocks {
		if block == nil || !block.stopped {
			return false
		}
	}
	return true
}

// baseChunk 使用当前消息身份构造 OpenAI 流式块。
func (c *StreamConverter) baseChunk(choices []openAIChunkChoice) openAIChunk {
	// 1. 消息身份和 created 在 message_start 后保持不变。
	return openAIChunk{
		ID:      c.id,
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
	// 1. 所有 Anthropic 消息只映射为索引为零的单候选 OpenAI 流。
	chunk := c.baseChunk([]openAIChunkChoice{{
		Index:        0,
		Delta:        delta,
		FinishReason: finishReason,
	}})
	return marshalStreamChunk(chunk)
}

// marshalStreamChunk 把 OpenAI 流式块编码为完整 data SSE 帧。
func marshalStreamChunk(chunk openAIChunk) ([]StreamEvent, error) {
	// 1. JSON 编码失败统一视为无效上游响应，不返回部分帧。
	encoded, err := json.Marshal(chunk)
	if err != nil {
		return nil, invalidResponseError()
	}

	// 2. 每个业务块严格使用一个 data 行和一个结尾空行。
	frame := make([]byte, 0, len(encoded)+8)
	frame = append(frame, "data: "...)
	frame = append(frame, encoded...)
	frame = append(frame, '\n', '\n')
	return []StreamEvent{{Bytes: frame}}, nil
}
