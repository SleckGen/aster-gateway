package openai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"

	"aster-gateway/internal/provider"
)

// Chat Completions 流式协议限制单个事件内存。
const (
	// maxChatCompletionStreamEventBytes 是单个完整 Chat Completions SSE 事件允许的最大字节数。
	maxChatCompletionStreamEventBytes = 2 << 20
	// chatCompletionStreamReaderBytes 是通用 SSE 读取器缓冲区大小的兼容名称。
	chatCompletionStreamReaderBytes = eventStreamReaderBytes
)

// Chat Completions 流式协议哨兵错误只用于内部兼容和校验。
var (
	// errInvalidChatCompletionStreamEvent 表示事件不符合 Chat Completions 契约。
	errInvalidChatCompletionStreamEvent = errors.New("invalid chat completion stream event")
	// errChatCompletionStreamEventTooLarge 是通用单事件超限错误的兼容名称。
	errChatCompletionStreamEventTooLarge = errEventStreamEventTooLarge
	// errChatCompletionStreamEnded 是通用流缺失终止事件错误的兼容名称。
	errChatCompletionStreamEnded = errEventStreamEnded
)

// ChatCompletionStreamEvent 是通用已校验 SSE 事件的兼容名称。
type ChatCompletionStreamEvent = StreamEvent

// ChatCompletionStream 是通用 SSE 生命周期对象的兼容名称。
type ChatCompletionStream = EventStream

// CreateChatCompletionStream 使用渠道 API Key 打开一次流式聊天生成请求。
func (c *Client) CreateChatCompletionStream(
	ctx context.Context,
	channel provider.ResolvedChannel,
	requestBody ChatCompletionRequest,
) (*ChatCompletionStream, error) {
	// 1. Chat Completions 入口只接受由解析器构造且明确启用流式输出的请求。
	if len(requestBody.body) == 0 || !requestBody.Streaming() {
		return nil, &Error{Kind: ErrInvalidResponse}
	}

	// 2. 把固定路径、原始请求、事件上限和协议校验器交给通用 SSE 内核。
	return c.openEventStream(ctx, channel, eventStreamSpec{
		relativePath:  "chat/completions",
		requestBody:   requestBody.body,
		maxEventBytes: maxChatCompletionStreamEventBytes,
		validateEvent: validateChatCompletionStreamEvent,
	})
}

// readChatCompletionStreamEvent 读取并校验一个完整 Chat Completions SSE 事件。
func readChatCompletionStreamEvent(reader *bufio.Reader) (ChatCompletionStreamEvent, error) {
	// 1. 兼容入口把 Chat Completions 固定上限和校验器交给通用分帧器。
	event, err := readEventStreamEvent(
		reader,
		maxChatCompletionStreamEventBytes,
		validateChatCompletionStreamEvent,
	)
	// 2. 直接调用方继续获得既有 Chat Completions 协议哨兵错误。
	if errors.Is(err, errInvalidChatCompletionStreamEvent) {
		return ChatCompletionStreamEvent{}, errInvalidChatCompletionStreamEvent
	}
	return event, err
}

// validateChatCompletionStreamEvent 校验数据负载并保留完整原始事件。
func validateChatCompletionStreamEvent(
	rawEvent []byte,
	dataLines [][]byte,
) (StreamEvent, error) {
	// 1. 没有 data 的注释或控制事件可以作为 SSE 心跳透明转发。
	if len(dataLines) == 0 {
		return StreamEvent{Bytes: rawEvent}, nil
	}

	// 2. 多个 data 行按照 SSE 规范使用换行拼接，并识别官方终止标记。
	payload := bytes.Join(dataLines, []byte{'\n'})
	if len(dataLines) == 1 && strings.TrimSpace(string(dataLines[0])) == "[DONE]" {
		return StreamEvent{Bytes: rawEvent, Done: true}, nil
	}
	if len(bytes.TrimSpace(payload)) == 0 {
		return StreamEvent{}, errInvalidChatCompletionStreamEvent
	}

	// 3. 普通数据事件必须是合法 chat.completion.chunk。
	if err := validateChatCompletionStreamChunk(payload); err != nil {
		return StreamEvent{}, errInvalidChatCompletionStreamEvent
	}
	return StreamEvent{Bytes: rawEvent}, nil
}

// validateChatCompletionStreamChunk 校验官方流式块的最低结构。
func validateChatCompletionStreamChunk(payload []byte) error {
	// 1. 事件负载必须是无重复字段和尾随 JSON 的单个对象。
	fields, err := decodeJSONObjectFields(payload)
	if err != nil {
		return err
	}

	// 2. 核心身份字段必须存在且满足官方固定类型。
	id, idOK := requiredJSONString(fields, "id")
	object, objectOK := requiredJSONString(fields, "object")
	model, modelOK := requiredJSONString(fields, "model")
	if !idOK ||
		strings.TrimSpace(id) == "" ||
		!objectOK ||
		object != "chat.completion.chunk" ||
		!modelOK ||
		strings.TrimSpace(model) == "" {
		return errInvalidChatCompletionStreamEvent
	}

	// 3. created 必须是非负整数。
	rawCreated, createdExists := fields["created"]
	var created int64
	if !createdExists || json.Unmarshal(rawCreated, &created) != nil || created < 0 {
		return errInvalidChatCompletionStreamEvent
	}

	// 4. choices 必须是数组，但 include_usage 最终块允许空数组。
	rawChoices, choicesExist := fields["choices"]
	if !choicesExist || len(bytes.TrimSpace(rawChoices)) == 0 ||
		bytes.TrimSpace(rawChoices)[0] != '[' {
		return errInvalidChatCompletionStreamEvent
	}
	var choices []json.RawMessage
	if err := json.Unmarshal(rawChoices, &choices); err != nil {
		return errInvalidChatCompletionStreamEvent
	}
	return nil
}
