package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"

	"aster-gateway/internal/provider"
)

// Responses 流式协议允许最终生命周期事件携带完整的受限 Response 对象。
const (
	// maxResponseStreamEventBytes 是单个完整 Responses SSE 事件允许的最大字节数。
	maxResponseStreamEventBytes = 16 << 20
)

// errInvalidResponseStreamEvent 表示事件不符合 Responses 语义事件最低契约。
var errInvalidResponseStreamEvent = errors.New("invalid response stream event")

// ResponseStreamEvent 是通用已校验 SSE 事件的 Responses 兼容名称。
type ResponseStreamEvent = StreamEvent

// ResponseStream 是通用 SSE 生命周期对象的 Responses 兼容名称。
type ResponseStream = EventStream

// CreateResponseStream 使用渠道 API Key 打开一次流式 Responses 创建请求。
func (c *Client) CreateResponseStream(
	ctx context.Context,
	channel provider.ResolvedChannel,
	requestBody ResponseRequest,
) (*ResponseStream, error) {
	// 1. Responses 流入口只接受由解析器构造且明确启用流式输出的请求。
	if len(requestBody.body) == 0 || !requestBody.Streaming() {
		return nil, &Error{Kind: ErrInvalidResponse}
	}

	// 2. 把固定路径、原始请求、事件上限和 Responses 校验器交给通用 SSE 内核。
	return c.openEventStream(ctx, channel, eventStreamSpec{
		relativePath:  "responses",
		requestBody:   requestBody.body,
		maxEventBytes: maxResponseStreamEventBytes,
		validateEvent: validateResponseStreamEvent,
	})
}

// validateResponseStreamEvent 校验 Responses 语义事件并保留完整原始字节。
func validateResponseStreamEvent(
	rawEvent []byte,
	dataLines [][]byte,
) (StreamEvent, error) {
	// 1. 没有 data 的注释或控制事件可以作为 SSE 心跳透明转发。
	if len(dataLines) == 0 {
		return StreamEvent{Bytes: rawEvent}, nil
	}

	// 2. 多个 data 行按照 SSE 规范使用换行拼接，负载必须是非空 JSON object。
	payload := bytes.Join(dataLines, []byte{'\n'})
	if len(bytes.TrimSpace(payload)) == 0 {
		return StreamEvent{}, errInvalidResponseStreamEvent
	}
	fields, err := decodeJSONObjectFields(payload)
	if err != nil {
		return StreamEvent{}, errInvalidResponseStreamEvent
	}

	// 3. type 必须是官方 error 或 Responses 命名空间事件。
	eventType, typeOK := requiredJSONString(fields, "type")
	if !typeOK ||
		strings.TrimSpace(eventType) == "" ||
		(eventType != "error" && !strings.HasPrefix(eventType, "response.")) {
		return StreamEvent{}, errInvalidResponseStreamEvent
	}

	// 4. SSE event 字段若存在且非空，必须与 JSON type 一致。
	sseEventType := responseSSEEventType(rawEvent)
	if sseEventType != "" && sseEventType != eventType {
		return StreamEvent{}, errInvalidResponseStreamEvent
	}

	// 5. sequence_number 若出现必须是非负整数。
	if rawSequence, exists := fields["sequence_number"]; exists {
		var sequenceNumber int64
		if err := json.Unmarshal(rawSequence, &sequenceNumber); err != nil ||
			sequenceNumber < 0 {
			return StreamEvent{}, errInvalidResponseStreamEvent
		}
	}

	// 6. 生命周期事件必须携带状态匹配的最低 Response 对象。
	if expectedStatus, lifecycle := responseLifecycleStatus(eventType); lifecycle {
		if err := validateResponseLifecyclePayload(fields, expectedStatus); err != nil {
			return StreamEvent{}, errInvalidResponseStreamEvent
		}
	}
	if eventType == "response.queued" {
		if err := validateQueuedResponsePayload(fields); err != nil {
			return StreamEvent{}, errInvalidResponseStreamEvent
		}
	}

	// 7. error 事件必须携带稳定机器码和公开消息字段。
	if eventType == "error" {
		code, codeOK := requiredJSONString(fields, "code")
		message, messageOK := requiredJSONString(fields, "message")
		if !codeOK ||
			strings.TrimSpace(code) == "" ||
			!messageOK ||
			strings.TrimSpace(message) == "" {
			return StreamEvent{}, errInvalidResponseStreamEvent
		}
	}

	// 8. Responses 以语义终止事件结束，不接受或等待 Chat Completions 的 [DONE]。
	done := eventType == "response.completed" ||
		eventType == "response.failed" ||
		eventType == "response.incomplete" ||
		eventType == "error"
	return StreamEvent{Bytes: rawEvent, Done: done}, nil
}

// responseSSEEventType 按 SSE 规则读取最后一个 event 字段的值。
func responseSSEEventType(rawEvent []byte) string {
	// 1. event 字段不会跨行拼接；重复字段按 SSE 规范由最后一个值覆盖。
	eventType := ""
	for _, rawLine := range bytes.Split(rawEvent, []byte{'\n'}) {
		line := bytes.TrimSuffix(rawLine, []byte{'\r'})
		if len(line) == 0 || line[0] == ':' {
			continue
		}
		fieldName, fieldValue := splitEventStreamField(line)
		if fieldName == "event" {
			eventType = string(fieldValue)
		}
	}
	return eventType
}

// responseLifecycleStatus 返回需要完整 Response 对象的事件及对应状态。
func responseLifecycleStatus(eventType string) (string, bool) {
	// 只校验当前官方稳定生命周期事件，未来 response.* 事件继续透明传输。
	switch eventType {
	case "response.created", "response.in_progress":
		return "in_progress", true
	case "response.completed":
		return "completed", true
	case "response.failed":
		return "failed", true
	case "response.incomplete":
		return "incomplete", true
	default:
		return "", false
	}
}

// validateResponseLifecyclePayload 校验生命周期事件中的 Response 对象和状态。
func validateResponseLifecyclePayload(
	eventFields map[string]json.RawMessage,
	expectedStatus string,
) error {
	// 1. response 字段必须存在并满足非流式共用的最低对象契约。
	rawResponse, exists := eventFields["response"]
	if !exists || validateResponseObject(rawResponse) != nil {
		return errInvalidResponseStreamEvent
	}

	// 2. 生命周期事件声明的状态必须与内嵌对象一致。
	responseFields, err := decodeJSONObjectFields(rawResponse)
	if err != nil {
		return errInvalidResponseStreamEvent
	}
	status, statusOK := requiredJSONString(responseFields, "status")
	if !statusOK || status != expectedStatus {
		return errInvalidResponseStreamEvent
	}
	return nil
}

// validateQueuedResponsePayload 校验官方结构较精简的排队事件。
func validateQueuedResponsePayload(eventFields map[string]json.RawMessage) error {
	// 1. queued 事件至少必须携带单个 response object。
	rawResponse, exists := eventFields["response"]
	if !exists {
		return errInvalidResponseStreamEvent
	}
	responseFields, err := decodeJSONObjectFields(rawResponse)
	if err != nil {
		return errInvalidResponseStreamEvent
	}

	// 2. 排队对象必须具有非空 ID 和固定 queued 状态，其余字段保持透明。
	id, idOK := requiredJSONString(responseFields, "id")
	status, statusOK := requiredJSONString(responseFields, "status")
	if !idOK || strings.TrimSpace(id) == "" || !statusOK || status != "queued" {
		return errInvalidResponseStreamEvent
	}
	return nil
}
