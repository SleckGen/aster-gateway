package usage

import (
	"errors"
	"testing"
)

// TestParseNonStreamingUsage 验证两个非流式协议的累计用量与守恒校验。
func TestParseNonStreamingUsage(t *testing.T) {
	// 1. Chat Completions 接受额外明细字段，但只读取三个累计计数。
	chat, err := ParseChatCompletion([]byte(`{
		"id":"chat-1",
		"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5,"cached_tokens":1}
	}`))
	if err != nil || chat != (Metrics{InputTokens: 3, OutputTokens: 2, TotalTokens: 5}) {
		t.Fatalf("ParseChatCompletion() = %+v, %v", chat, err)
	}
	// 2. Responses 使用 input/output 命名并产生同一领域模型。
	response, err := ParseResponse([]byte(`{
		"id":"resp-1",
		"usage":{"input_tokens":4,"output_tokens":6,"total_tokens":10}
	}`))
	if err != nil || response != (Metrics{InputTokens: 4, OutputTokens: 6, TotalTokens: 10}) {
		t.Fatalf("ParseResponse() = %+v, %v", response, err)
	}
}

// TestParseUsageRejectsAmbiguousOrInvalidCounters 验证重复字段、尾随数据和非守恒计数失败关闭。
func TestParseUsageRejectsAmbiguousOrInvalidCounters(t *testing.T) {
	// 每个输入都可能造成账本歧义，必须统一返回无效用量错误。
	for _, body := range []string{
		`{"usage":{"prompt_tokens":1,"prompt_tokens":2,"completion_tokens":1,"total_tokens":2}}`,
		`{"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":3}}`,
		`{"usage":{"prompt_tokens":1,"completion_tokens":-1,"total_tokens":0}}`,
		`{"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}} trailing`,
	} {
		if _, err := ParseChatCompletion([]byte(body)); !errors.Is(err, ErrInvalidMetrics) {
			t.Fatalf("ParseChatCompletion(%q) error = %v", body, err)
		}
	}
}

// TestParseStreamingUsage 验证聊天独立用量块与 Responses 终止事件提取。
func TestParseStreamingUsage(t *testing.T) {
	// 1. choices 为空的聊天用量事件会被标记为可隐藏内部事件。
	chat, err := ParseChatStreamEvent([]byte("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":2,\"completion_tokens\":3,\"total_tokens\":5}}\n\n"))
	if err != nil || !chat.UsageOnly || chat.Metrics == nil || chat.Metrics.OutputTokens != 3 {
		t.Fatalf("ParseChatStreamEvent() = %+v, %v", chat, err)
	}
	// 2. Responses 完成事件从嵌套对象同时提取用量和模型。
	response, err := ParseResponseStreamEvent([]byte("event: response.completed\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"model\":\"gpt-test\",\"usage\":{\"input_tokens\":2,\"output_tokens\":4,\"total_tokens\":6}}}\n\n"))
	if err != nil || !response.Terminal || response.Metrics == nil ||
		response.Metrics.OutputTokens != 4 || response.Model != "gpt-test" {
		t.Fatalf("ParseResponseStreamEvent() = %+v, %v", response, err)
	}
}
