package gemini

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// TestStreamConverterMapsTextToolsUsageAndDone 验证完整 Gemini 流转换顺序。
func TestStreamConverterMapsTextToolsUsageAndDone(t *testing.T) {
	// converter 请求在终止标记前输出累计用量。
	converter := NewStreamConverter(
		"gemini-3-pro",
		true,
		func() time.Time { return time.Unix(456, 0) },
	)
	payloads := [][]byte{
		[]byte(`{
			"responseId":"stream-response",
			"modelVersion":"gemini-3-pro",
			"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"Hel"}]}}],
			"usageMetadata":{"promptTokenCount":5,"totalTokenCount":5},
			"futureMetadata":{"accepted":true}
		}`),
		[]byte(`{
			"candidates":[{"index":0,"content":{"role":"model","parts":[
				{"text":"private","thought":true},
				{"text":"lo"},
				{"functionCall":{"id":"call-1","name":"lookup","args":{"q":"x"}},"thoughtSignature":"signed"}
			]}}],
			"usageMetadata":{"candidatesTokenCount":1}
		}`),
		[]byte(`{
			"usageMetadata":{"candidatesTokenCount":2,"totalTokenCount":7}
		}`),
		[]byte(`{
			"candidates":[{"index":0,"finishReason":"STOP"}]
		}`),
		[]byte(`{
			"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2,"totalTokenCount":8}
		}`),
	}

	// 1. 按上游顺序转换全部事件并收集公开帧。
	events := make([]StreamEvent, 0)
	for _, payload := range payloads {
		current, err := converter.Convert(payload)
		if err != nil {
			t.Fatalf("Convert() error = %v", err)
		}
		events = append(events, current...)
	}
	finishEvents, err := converter.Finish()
	if err != nil {
		t.Fatalf("Finish() error = %v", err)
	}
	events = append(events, finishEvents...)
	if len(events) != 6 {
		t.Fatalf("event count = %d", len(events))
	}

	// 2. 首个文本块携带唯一 assistant 角色，thought 内容不会出现。
	first := decodeStreamChunk(t, events[0])
	if first.Created != 456 ||
		first.ID != "stream-response" ||
		first.Model != "gemini-3-pro" ||
		first.Choices[0].Delta.Role != "assistant" ||
		first.Choices[0].Delta.Content == nil ||
		*first.Choices[0].Delta.Content != "Hel" {
		t.Fatalf("first chunk = %+v", first)
	}
	if strings.Contains(joinStreamEvents(events), "private") {
		t.Fatalf("thought content leaked: %s", joinStreamEvents(events))
	}

	// 3. 函数调用使用稳定索引并保留它自身的真实签名。
	toolChunk := decodeStreamChunk(t, events[2])
	call := toolChunk.Choices[0].Delta.ToolCalls[0]
	if call.Index == nil ||
		*call.Index != 0 ||
		call.ID != "call-1" ||
		call.Function.Arguments != `{"q":"x"}` ||
		call.ExtraContent == nil ||
		call.ExtraContent.Google.ThoughtSignature != "signed" {
		t.Fatalf("tool chunk = %+v", toolChunk)
	}

	// 4. STOP 在出现函数调用后映射为 tool_calls，随后是用量与 DONE。
	finishChunk := decodeStreamChunk(t, events[3])
	if finishChunk.Choices[0].FinishReason == nil ||
		*finishChunk.Choices[0].FinishReason != "tool_calls" {
		t.Fatalf("finish chunk = %+v", finishChunk)
	}
	usageChunk := decodeStreamChunk(t, events[4])
	if len(usageChunk.Choices) != 0 ||
		usageChunk.Usage == nil ||
		usageChunk.Usage.PromptTokens != 5 ||
		usageChunk.Usage.CompletionTokens != 2 ||
		usageChunk.Usage.TotalTokens != 8 {
		t.Fatalf("usage chunk = %+v", usageChunk)
	}
	if !events[5].Done || string(events[5].Bytes) != "data: [DONE]\n\n" {
		t.Fatalf("done event = %+v", events[5])
	}
}

// TestStreamConverterHandlesPromptBlockWithoutCandidate 验证 prompt block 是独立合法终态。
func TestStreamConverterHandlesPromptBlockWithoutCandidate(t *testing.T) {
	// converter 允许真实 Google prompt block 中缺失 candidatesTokenCount。
	converter := NewStreamConverter("gemini-2.5-flash", true, fixedTime)
	events, err := converter.Convert([]byte(`{
		"responseId":"blocked",
		"modelVersion":"gemini-2.5-flash",
		"promptFeedback":{"blockReason":"OTHER"},
		"usageMetadata":{"promptTokenCount":10,"totalTokenCount":10}
	}`))
	if err != nil {
		t.Fatalf("Convert() error = %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("events = %+v", events)
	}
	chunk := decodeStreamChunk(t, events[0])
	if chunk.Choices[0].Delta.Role != "assistant" ||
		chunk.Choices[0].FinishReason == nil ||
		*chunk.Choices[0].FinishReason != "content_filter" {
		t.Fatalf("block chunk = %+v", chunk)
	}

	// 1. 正常 EOF 生成候选为空的用量块和 DONE。
	finished, err := converter.Finish()
	if err != nil {
		t.Fatalf("Finish() error = %v", err)
	}
	if len(finished) != 2 ||
		decodeStreamChunk(t, finished[0]).Usage.CompletionTokens != 0 ||
		!finished[1].Done {
		t.Fatalf("finished events = %+v", finished)
	}
}

// TestStreamConverterAllowsPartialUsageUpdates 验证逐字段累计更新不会被旧 total 误拒绝。
func TestStreamConverterAllowsPartialUsageUpdates(t *testing.T) {
	// converter 依次收到初始 total、单独 completion 和更新后的 total。
	converter := NewStreamConverter("gemini-3", true, fixedTime)
	payloads := []string{
		`{
			"responseId":"r","modelVersion":"gemini-3",
			"usageMetadata":{"promptTokenCount":5,"totalTokenCount":5}
		}`,
		`{"usageMetadata":{"candidatesTokenCount":2}}`,
		`{"usageMetadata":{"totalTokenCount":8}}`,
		`{"candidates":[{"finishReason":"STOP"}]}`,
	}
	for _, payload := range payloads {
		if _, err := converter.Convert([]byte(payload)); err != nil {
			t.Fatalf("Convert(%s) error = %v", payload, err)
		}
	}

	// 1. Finish 对最终累计快照统一校验并输出上游 total。
	events, err := converter.Finish()
	if err != nil {
		t.Fatalf("Finish() error = %v", err)
	}
	usage := decodeStreamChunk(t, events[0]).Usage
	if usage == nil ||
		usage.PromptTokens != 5 ||
		usage.CompletionTokens != 2 ||
		usage.TotalTokens != 8 {
		t.Fatalf("usage = %+v", usage)
	}
}

// TestStreamConverterRejectsUsageRollbackAndIncompleteFinalSnapshot 验证累计用量单调与最终一致性。
func TestStreamConverterRejectsUsageRollbackAndIncompleteFinalSnapshot(t *testing.T) {
	// 1. 任意出现字段小于历史值都应立即拒绝。
	rollback := NewStreamConverter("gemini-3", false, fixedTime)
	if _, err := rollback.Convert([]byte(`{
		"responseId":"r","modelVersion":"gemini-3",
		"usageMetadata":{"promptTokenCount":5,"totalTokenCount":5}
	}`)); err != nil {
		t.Fatalf("initial usage error = %v", err)
	}
	_, err := rollback.Convert([]byte(`{
		"usageMetadata":{"promptTokenCount":4}
	}`))
	if !errors.Is(err, ErrInvalidResponse) {
		t.Fatalf("rollback error = %v", err)
	}

	// 2. 跨事件临时缺口允许存在，但 EOF 前未补齐 total 必须失败。
	incomplete := NewStreamConverter("gemini-3", true, fixedTime)
	for _, payload := range []string{
		`{
			"responseId":"r","modelVersion":"gemini-3",
			"usageMetadata":{"promptTokenCount":5,"totalTokenCount":5}
		}`,
		`{"usageMetadata":{"candidatesTokenCount":2}}`,
		`{"candidates":[{"finishReason":"STOP"}]}`,
	} {
		if _, err := incomplete.Convert([]byte(payload)); err != nil {
			t.Fatalf("Convert() error = %v", err)
		}
	}
	if _, err := incomplete.Finish(); !errors.Is(err, ErrInvalidResponse) {
		t.Fatalf("Finish() error = %v", err)
	}

	// 3. includeUsage=false 只隐藏下游用量块，不能跳过最终一致性校验。
	hiddenUsage := NewStreamConverter("gemini-3", false, fixedTime)
	for _, payload := range []string{
		`{
			"responseId":"r","modelVersion":"gemini-3",
			"usageMetadata":{"promptTokenCount":10,"totalTokenCount":10}
		}`,
		`{"usageMetadata":{"candidatesTokenCount":5}}`,
		`{"candidates":[{"finishReason":"STOP"}]}`,
	} {
		if _, err := hiddenUsage.Convert([]byte(payload)); err != nil {
			t.Fatalf("hidden usage Convert() error = %v", err)
		}
	}
	if _, err := hiddenUsage.Finish(); !errors.Is(err, ErrInvalidResponse) {
		t.Fatalf("hidden usage Finish() error = %v", err)
	}
}

// TestStreamConverterRejectsInvalidSequences 验证提前 EOF、身份变化和终止后内容。
func TestStreamConverterRejectsInvalidSequences(t *testing.T) {
	// 1. 尚未看到合法终态的 EOF 是 invalid_response。
	early := NewStreamConverter("gemini-3", false, fixedTime)
	if _, err := early.Convert([]byte(`{
		"responseId":"r","modelVersion":"gemini-3",
		"candidates":[{"content":{"role":"model","parts":[{"text":"x"}]}}]
	}`)); err != nil {
		t.Fatalf("initial event error = %v", err)
	}
	if _, err := early.Finish(); !errors.Is(err, ErrInvalidResponse) {
		t.Fatalf("early Finish() error = %v", err)
	}

	// 2. 响应 ID 或模型版本变化必须拒绝。
	identity := NewStreamConverter("gemini-3", false, fixedTime)
	if _, err := identity.Convert([]byte(`{
		"responseId":"r","modelVersion":"gemini-3"
	}`)); err != nil {
		t.Fatalf("identity start error = %v", err)
	}
	if _, err := identity.Convert([]byte(`{
		"responseId":"other","modelVersion":"gemini-3"
	}`)); !errors.Is(err, ErrInvalidResponse) {
		t.Fatalf("identity change error = %v", err)
	}

	// 3. 终态后只允许 usage-only 事件，候选内容和重复终止都失败。
	terminal := NewStreamConverter("gemini-3", false, fixedTime)
	if _, err := terminal.Convert([]byte(`{
		"responseId":"r","modelVersion":"gemini-3",
		"candidates":[{"finishReason":"STOP"}]
	}`)); err != nil {
		t.Fatalf("terminal event error = %v", err)
	}
	if _, err := terminal.Convert([]byte(`{
		"candidates":[{"content":{"role":"model","parts":[{"text":"late"}]}}]
	}`)); !errors.Is(err, ErrInvalidResponse) {
		t.Fatalf("post-terminal error = %v", err)
	}
}

// TestStreamConverterRejectsMalformedEventsAndLimits 验证 JSON 与资源上限。
func TestStreamConverterRejectsMalformedEventsAndLimits(t *testing.T) {
	// cases 覆盖重复字段、非零候选和非法 prompt block 内容。
	cases := []string{
		`{
			"responseId":"r","responseId":"r2","modelVersion":"gemini-3"
		}`,
		`{
			"responseId":"r","modelVersion":"gemini-3",
			"candidates":[{"index":1,"finishReason":"STOP"}]
		}`,
		`{
			"responseId":"r","modelVersion":"gemini-3",
			"promptFeedback":{"blockReason":"SAFETY"},
			"candidates":[{"content":{"role":"model","parts":[{"text":"x"}]}}]
		}`,
	}
	for _, payload := range cases {
		converter := NewStreamConverter("gemini-3", false, fixedTime)
		_, err := converter.Convert([]byte(payload))
		if !errors.Is(err, ErrInvalidResponse) {
			t.Fatalf("payload %s error = %v", payload, err)
		}
	}

	// 1. 单事件超过 2 MiB 时无需尝试 JSON 解码。
	oversized := make([]byte, maxStreamEventBytes+1)
	for index := range oversized {
		oversized[index] = ' '
	}
	converter := NewStreamConverter("gemini-3", false, fixedTime)
	if _, err := converter.Convert(oversized); !errors.Is(err, ErrInvalidResponse) {
		t.Fatalf("oversized error = %v", err)
	}

	// 2. 超过 4096 个 thought Part 即使不公开也必须触发累计上限。
	parts := make([]json.RawMessage, maxStreamContentParts+1)
	for index := range parts {
		parts[index] = json.RawMessage(`{"text":"x","thought":true}`)
	}
	payload, err := json.Marshal(map[string]any{
		"responseId":   "r",
		"modelVersion": "gemini-3",
		"candidates": []any{map[string]any{
			"content": map[string]any{
				"role":  "model",
				"parts": parts,
			},
		}},
	})
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	converter = NewStreamConverter("gemini-3", false, fixedTime)
	if _, err := converter.Convert(payload); !errors.Is(err, ErrInvalidResponse) {
		t.Fatalf("part limit error = %v", err)
	}

	// 3. 累计函数参数即将超限时，下一个调用必须在输出前失败。
	converter = NewStreamConverter("gemini-3", false, fixedTime)
	if _, err := converter.Convert([]byte(`{
		"responseId":"r","modelVersion":"gemini-3"
	}`)); err != nil {
		t.Fatalf("identity event error = %v", err)
	}
	converter.toolArgumentBytes = maxTotalFunctionArgumentsBytes - 1
	_, err = converter.Convert([]byte(`{
		"candidates":[{"content":{"role":"model","parts":[
			{"functionCall":{"id":"call-1","name":"lookup","args":{}}}
		]}}]
	}`))
	if !errors.Is(err, ErrInvalidResponse) {
		t.Fatalf("argument limit error = %v", err)
	}
}

// TestStreamConverterRejectsTextAfterFunctionCall 验证流式 Part 顺序不会跨字段重排。
func TestStreamConverterRejectsTextAfterFunctionCall(t *testing.T) {
	// sameEventCases 覆盖同一事件内函数后文本的两种排列。
	sameEventCases := []string{
		`[
			{"functionCall":{"id":"call-1","name":"lookup","args":{}}},
			{"text":"late"}
		]`,
		`[
			{"text":"before"},
			{"functionCall":{"id":"call-1","name":"lookup","args":{}}},
			{"text":"after"}
		]`,
	}
	for _, parts := range sameEventCases {
		converter := NewStreamConverter("gemini-3", false, fixedTime)
		payload := []byte(`{
			"responseId":"r",
			"modelVersion":"gemini-3",
			"candidates":[{"content":{"role":"model","parts":` + parts + `}}]
		}`)

		// 1. 同事件中首个函数调用后的普通文本必须拒绝。
		_, err := converter.Convert(payload)
		if !errors.Is(err, ErrInvalidResponse) {
			t.Fatalf("same-event parts %s error = %v", parts, err)
		}
	}

	// 2. 函数调用状态跨事件保留，后续事件普通文本同样必须拒绝。
	converter := NewStreamConverter("gemini-3", false, fixedTime)
	if _, err := converter.Convert([]byte(`{
		"responseId":"r",
		"modelVersion":"gemini-3",
		"candidates":[{"content":{"role":"model","parts":[
			{"functionCall":{"id":"call-1","name":"lookup","args":{}}}
		]}}]
	}`)); err != nil {
		t.Fatalf("function event error = %v", err)
	}
	_, err := converter.Convert([]byte(`{
		"candidates":[{"content":{"role":"model","parts":[{"text":"late"}]}}]
	}`))
	if !errors.Is(err, ErrInvalidResponse) {
		t.Fatalf("cross-event text error = %v", err)
	}
}

// TestStreamConverterRejectsIdentityAmplification 验证多 Part 输出前限制重复身份字段。
func TestStreamConverterRejectsIdentityAmplification(t *testing.T) {
	// cases 使用多个小文本 Part，分别搭配超长响应 ID 与模型版本。
	cases := []string{
		`{
			"responseId":"` + strings.Repeat("r", maxResponseIDBytes+1) + `",
			"modelVersion":"gemini-3",
			"candidates":[{"content":{"role":"model","parts":[
				{"text":"a"},{"text":"b"},{"text":"c"}
			]}}]
		}`,
		`{
			"responseId":"r",
			"modelVersion":"` + strings.Repeat("m", maxModelVersionBytes+1) + `",
			"candidates":[{"content":{"role":"model","parts":[
				{"text":"a"},{"text":"b"},{"text":"c"}
			]}}]
		}`,
	}
	for _, payload := range cases {
		converter := NewStreamConverter("gemini-3", false, fixedTime)

		// 1. 身份校验先于 Part 遍历，不能产生任何重复放大的部分帧。
		events, err := converter.Convert([]byte(payload))
		if len(events) != 0 || !errors.Is(err, ErrInvalidResponse) {
			t.Fatalf("events = %+v, error = %v", events, err)
		}
	}
}

// decodeStreamChunk 解码一个非 DONE SSE 帧。
func decodeStreamChunk(t *testing.T, event StreamEvent) openAIChunk {
	// 1. 测试辅助函数严格检查固定 data 前缀和结尾空行。
	t.Helper()
	if event.Done {
		t.Fatal("expected business event, got DONE")
	}
	text := string(event.Bytes)
	if !strings.HasPrefix(text, "data: ") || !strings.HasSuffix(text, "\n\n") {
		t.Fatalf("invalid SSE frame = %q", text)
	}
	var chunk openAIChunk
	if err := json.Unmarshal(
		[]byte(strings.TrimSuffix(strings.TrimPrefix(text, "data: "), "\n\n")),
		&chunk,
	); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	return chunk
}

// joinStreamEvents 合并事件字节用于敏感内容泄漏断言。
func joinStreamEvents(events []StreamEvent) string {
	// 1. strings.Builder 避免测试中反复分配完整流。
	var joined strings.Builder
	for _, event := range events {
		joined.Write(event.Bytes)
	}
	return joined.String()
}
