package anthropic

import (
	"errors"
	"math"
	"strings"
	"testing"
	"time"
)

// TestConvertMessageResponseText 验证多文本块、停止原因、用量和注入时间的转换结果。
func TestConvertMessageResponseText(t *testing.T) {
	// 1. 构造包含两个文本块的确定性 Anthropic 响应。
	response := validMessageResponse()
	response.Content = []ContentBlock{
		{Type: "text", Text: "你好，"},
		{Type: "text", Text: "世界"},
	}
	now := func() time.Time {
		// 1. 固定时间使 created 字段可以精确断言。
		return time.Unix(1_700_000_000, 0)
	}

	// 2. 转换结果必须是紧凑且结构稳定的 OpenAI JSON。
	encoded, err := ConvertMessageResponse(response, now)
	if err != nil {
		t.Fatalf("ConvertMessageResponse() error = %v", err)
	}
	want := `{"id":"msg_1","object":"chat.completion","created":1700000000,"model":"claude-test","choices":[{"index":0,"message":{"role":"assistant","content":"你好，世界"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`
	if string(encoded) != want {
		t.Fatalf("ConvertMessageResponse() = %s, want %s", encoded, want)
	}
}

// TestConvertMessageResponseToolUse 验证工具输入紧凑编码、顺序和 null content。
func TestConvertMessageResponseToolUse(t *testing.T) {
	// 1. 构造两个具有不同 JSON 空白的工具调用。
	response := validMessageResponse()
	stopReason := "tool_use"
	response.StopReason = &stopReason
	response.Content = []ContentBlock{
		{
			Type:  "tool_use",
			ID:    "toolu_1",
			Name:  "weather",
			Input: []byte(`{ "city": "上海", "days": 2 }`),
		},
		{
			Type:  "tool_use",
			ID:    "toolu_2",
			Name:  "clock",
			Input: []byte(`{"zone":"Asia/Shanghai"}`),
		},
	}

	// 2. 纯工具响应的 content 必须为 null，工具顺序与输入顺序一致。
	encoded, err := ConvertMessageResponse(
		response,
		func() time.Time {
			// 1. 固定 Unix 秒数供精确断言使用。
			return time.Unix(5, 0)
		},
	)
	if err != nil {
		t.Fatalf("ConvertMessageResponse() error = %v", err)
	}
	want := `{"id":"msg_1","object":"chat.completion","created":5,"model":"claude-test","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"toolu_1","type":"function","function":{"name":"weather","arguments":"{\"city\":\"上海\",\"days\":2}"}},{"id":"toolu_2","type":"function","function":{"name":"clock","arguments":"{\"zone\":\"Asia/Shanghai\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`
	if string(encoded) != want {
		t.Fatalf("ConvertMessageResponse() = %s, want %s", encoded, want)
	}
}

// TestConvertMessageResponseStopReasons 验证所有设计支持的停止原因映射。
func TestConvertMessageResponseStopReasons(t *testing.T) {
	// 1. 为每个 Anthropic 停止原因准备预期 OpenAI 枚举和匹配内容。
	tests := []struct {
		name         string
		reason       string
		content      []ContentBlock
		wantFragment string
	}{
		{
			name:         "end turn",
			reason:       "end_turn",
			content:      []ContentBlock{{Type: "text", Text: "ok"}},
			wantFragment: `"finish_reason":"stop"`,
		},
		{
			name:         "stop sequence",
			reason:       "stop_sequence",
			content:      []ContentBlock{{Type: "text", Text: "ok"}},
			wantFragment: `"finish_reason":"stop"`,
		},
		{
			name:   "max tokens",
			reason: "max_tokens",
			content: []ContentBlock{{
				Type:  "tool_use",
				ID:    "toolu_partial",
				Name:  "lookup",
				Input: []byte(`{"query":"partial"}`),
			}},
			wantFragment: `"finish_reason":"length"`,
		},
		{
			name:         "context window exceeded",
			reason:       "model_context_window_exceeded",
			content:      []ContentBlock{{Type: "text", Text: "partial"}},
			wantFragment: `"finish_reason":"length"`,
		},
		{
			name:         "refusal",
			reason:       "refusal",
			content:      []ContentBlock{{Type: "text", Text: "unable to answer"}},
			wantFragment: `"finish_reason":"content_filter"`,
		},
		{
			name:   "tool use",
			reason: "tool_use",
			content: []ContentBlock{{
				Type:  "tool_use",
				ID:    "toolu_1",
				Name:  "lookup",
				Input: []byte(`{}`),
			}},
			wantFragment: `"finish_reason":"tool_calls"`,
		},
	}

	// 2. 每个支持原因都必须稳定转换且不返回错误。
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// 1. 从合法基线替换当前停止原因与内容。
			response := validMessageResponse()
			response.StopReason = &test.reason
			response.Content = test.content

			// 2. 输出必须包含该原因对应的 OpenAI 枚举。
			encoded, err := ConvertMessageResponse(response, nil)
			if err != nil {
				t.Fatalf("ConvertMessageResponse() error = %v", err)
			}
			if !strings.Contains(string(encoded), test.wantFragment) {
				t.Fatalf("ConvertMessageResponse() = %s, want fragment %s", encoded, test.wantFragment)
			}
		})
	}
}

// TestConvertMessageResponseRejectsInvalidUpstream 验证畸形成功响应统一映射为可匹配的安全错误。
func TestConvertMessageResponseRejectsInvalidUpstream(t *testing.T) {
	// 1. 使用独立构造函数隔离每个畸形变体。
	tests := []struct {
		name   string
		mutate func(*MessageResponse)
		now    func() time.Time
	}{
		{name: "wrong type", mutate: func(response *MessageResponse) {
			response.Type = "not_message"
		}},
		{name: "wrong role", mutate: func(response *MessageResponse) {
			response.Role = "user"
		}},
		{name: "blank id", mutate: func(response *MessageResponse) {
			response.ID = " "
		}},
		{name: "blank model", mutate: func(response *MessageResponse) {
			response.Model = " "
		}},
		{name: "missing content", mutate: func(response *MessageResponse) {
			response.Content = nil
		}},
		{name: "missing stop reason", mutate: func(response *MessageResponse) {
			response.StopReason = nil
		}},
		{name: "missing usage", mutate: func(response *MessageResponse) {
			response.Usage = nil
		}},
		{name: "missing input usage", mutate: func(response *MessageResponse) {
			response.Usage.InputTokens = nil
		}},
		{name: "missing output usage", mutate: func(response *MessageResponse) {
			response.Usage.OutputTokens = nil
		}},
		{name: "unknown content block", mutate: func(response *MessageResponse) {
			response.Content = []ContentBlock{{Type: "thinking"}}
		}},
		{name: "unknown stop reason", mutate: func(response *MessageResponse) {
			reason := "pause_turn"
			response.StopReason = &reason
		}},
		{name: "negative input usage", mutate: func(response *MessageResponse) {
			value := -1
			response.Usage.InputTokens = &value
		}},
		{name: "negative cache usage", mutate: func(response *MessageResponse) {
			value := -1
			response.Usage.CacheReadInputTokens = &value
		}},
		{name: "usage total overflow", mutate: func(response *MessageResponse) {
			inputTokens := math.MaxInt
			outputTokens := 1
			response.Usage.InputTokens = &inputTokens
			response.Usage.OutputTokens = &outputTokens
		}},
		{name: "blank tool id", mutate: func(response *MessageResponse) {
			reason := "tool_use"
			response.StopReason = &reason
			response.Content = []ContentBlock{{Type: "tool_use", Name: "lookup", Input: []byte(`{}`)}}
		}},
		{name: "invalid tool input", mutate: func(response *MessageResponse) {
			reason := "tool_use"
			response.StopReason = &reason
			response.Content = []ContentBlock{{
				Type: "tool_use", ID: "toolu_1", Name: "lookup", Input: []byte(`[]`),
			}}
		}},
		{name: "duplicate tool input field", mutate: func(response *MessageResponse) {
			reason := "tool_use"
			response.StopReason = &reason
			response.Content = []ContentBlock{{
				Type:  "tool_use",
				ID:    "toolu_1",
				Name:  "lookup",
				Input: []byte(`{"city":"上海","city":"北京"}`),
			}}
		}},
		{name: "duplicate tool id", mutate: func(response *MessageResponse) {
			reason := "tool_use"
			response.StopReason = &reason
			response.Content = []ContentBlock{
				{Type: "tool_use", ID: "toolu_1", Name: "first", Input: []byte(`{}`)},
				{Type: "tool_use", ID: "toolu_1", Name: "second", Input: []byte(`{}`)},
			}
		}},
		{name: "tool reason without tool block", mutate: func(response *MessageResponse) {
			reason := "tool_use"
			response.StopReason = &reason
		}},
		{
			name:   "negative created",
			mutate: func(_ *MessageResponse) {},
			now: func() time.Time {
				// 1. 返回 Unix 纪元之前的时间以触发 created 校验。
				return time.Unix(-1, 0)
			},
		},
	}

	// 2. 所有畸形变体都必须返回 ErrInvalidResponse 且不产生正文。
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// 1. 每个子测试从完整合法响应开始，避免变体之间共享状态。
			response := validMessageResponse()
			test.mutate(&response)

			// 2. 错误必须支持 errors.Is，且失败时不得返回部分 JSON。
			encoded, err := ConvertMessageResponse(response, test.now)
			if !errors.Is(err, ErrInvalidResponse) {
				t.Fatalf("ConvertMessageResponse() error = %v, want ErrInvalidResponse", err)
			}
			if encoded != nil {
				t.Fatalf("ConvertMessageResponse() body = %s, want nil", encoded)
			}
		})
	}
}

// TestErrorSanitizesDiagnostics 验证安全错误保留受限机器字段并丢弃危险文本。
func TestErrorSanitizesDiagnostics(t *testing.T) {
	// 1. 构造包含换行、空格和潜在敏感片段的诊断字段。
	err := &Error{
		Kind:       ErrStreamError,
		StatusCode: 529,
		RequestID:  " req\nsecret=value ",
		Type:       "overloaded_error\rraw message",
	}

	// 2. errors.Is 必须识别稳定分类，错误文本不得保留控制字符或等号。
	if !errors.Is(err, ErrStreamError) {
		t.Fatal("errors.Is() = false, want true")
	}
	message := err.Error()
	if strings.ContainsAny(message, "\r\n=") ||
		strings.Contains(message, "raw message") ||
		!strings.Contains(message, "status 529") {
		t.Fatalf("Error() = %q, contains unsafe or missing stable diagnostics", message)
	}
}

// validMessageResponse 返回供转换测试复用的最小合法 Anthropic 消息。
func validMessageResponse() MessageResponse {
	// 1. 使用局部停止原因和用量，确保每次调用都返回独立指针。
	stopReason := "end_turn"
	inputTokens := 3
	outputTokens := 4
	usage := &Usage{
		InputTokens:  &inputTokens,
		OutputTokens: &outputTokens,
	}

	// 2. 返回包含单个文本块的完整响应。
	return MessageResponse{
		ID:         "msg_1",
		Type:       "message",
		Role:       "assistant",
		Content:    []ContentBlock{{Type: "text", Text: "ok"}},
		Model:      "claude-test",
		StopReason: &stopReason,
		Usage:      usage,
	}
}
