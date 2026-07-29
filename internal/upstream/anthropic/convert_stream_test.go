package anthropic

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// TestStreamConverterTextAndUsage 验证文本、心跳、未知事件、用量和正常终止的完整序列。
func TestStreamConverterTextAndUsage(t *testing.T) {
	// 1. 使用固定时钟创建启用最终用量块的转换器。
	converter := NewStreamConverter(true, func() time.Time {
		// 1. 固定时间确保每个 OpenAI chunk 使用相同 created。
		return time.Unix(9, 0)
	})

	// 2. ping 和匹配类型的未知未来事件必须保持静默。
	if events := mustConvertStream(t, converter, "ping", `{"type":"ping"}`); len(events) != 0 {
		t.Fatalf("ping events = %+v, want empty", events)
	}
	if events := mustConvertStream(t, converter, "future_notice", `{"type":"future_notice","private":"secret"}`); len(events) != 0 {
		t.Fatalf("future events = %+v, want empty", events)
	}

	// 3. message_start 必须生成唯一的 assistant 角色块。
	start := mustConvertStream(
		t,
		converter,
		"message_start",
		`{"type":"message_start","message":{"id":"msg_stream","type":"message","role":"assistant","content":[],"model":"claude-stream","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":5,"output_tokens":0}}}`,
	)
	assertStreamFrames(t, start, []string{
		`data: {"id":"msg_stream","object":"chat.completion.chunk","created":9,"model":"claude-stream","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}` + "\n\n",
	})

	// 4. 起始文本和后续文本增量按原顺序分别输出。
	textStart := mustConvertStream(
		t,
		converter,
		"content_block_start",
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"你"}}`,
	)
	textDelta := mustConvertStream(
		t,
		converter,
		"content_block_delta",
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"好"}}`,
	)
	assertStreamFrames(t, append(textStart, textDelta...), []string{
		`data: {"id":"msg_stream","object":"chat.completion.chunk","created":9,"model":"claude-stream","choices":[{"index":0,"delta":{"content":"你"},"finish_reason":null}]}` + "\n\n",
		`data: {"id":"msg_stream","object":"chat.completion.chunk","created":9,"model":"claude-stream","choices":[{"index":0,"delta":{"content":"好"},"finish_reason":null}]}` + "\n\n",
	})
	if events := mustConvertStream(
		t,
		converter,
		"content_block_stop",
		`{"type":"content_block_stop","index":0}`,
	); len(events) != 0 {
		t.Fatalf("content_block_stop events = %+v, want empty", events)
	}

	// 5. message_delta 生成 finish_reason，并用最终输出用量更新状态。
	finish := mustConvertStream(
		t,
		converter,
		"message_delta",
		`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":2}}`,
	)
	assertStreamFrames(t, finish, []string{
		`data: {"id":"msg_stream","object":"chat.completion.chunk","created":9,"model":"claude-stream","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n",
	})

	// 6. message_stop 依次生成 choices 为空的用量块和唯一 `[DONE]`。
	stop := mustConvertStream(t, converter, "message_stop", `{"type":"message_stop"}`)
	assertStreamFrames(t, stop, []string{
		`data: {"id":"msg_stream","object":"chat.completion.chunk","created":9,"model":"claude-stream","choices":[],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}` + "\n\n",
		"data: [DONE]\n\n",
	})
	if !stop[1].Done || stop[0].Done {
		t.Fatalf("message_stop Done flags = [%t, %t], want [false, true]", stop[0].Done, stop[1].Done)
	}

	// 7. 正常终止后的 Finish 成功，任何后续事件都被拒绝。
	if err := converter.Finish(); err != nil {
		t.Fatalf("Finish() error = %v", err)
	}
	events, err := converter.Convert("ping", []byte(`{"type":"ping"}`))
	if !errors.Is(err, ErrInvalidResponse) || events != nil {
		t.Fatalf("Convert(after stop) = %+v, %v, want nil ErrInvalidResponse", events, err)
	}
}

// TestStreamConverterAcceptsMultipleMessageDeltas 验证停止原因和用量可由不同事件提供。
func TestStreamConverterAcceptsMultipleMessageDeltas(t *testing.T) {
	// 1. 建立一个已经正常结束文本内容块且请求最终用量的流。
	converter := startedStreamConverter(t, true)
	_ = mustConvertStream(
		t,
		converter,
		"content_block_start",
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
	)
	_ = mustConvertStream(
		t,
		converter,
		"content_block_stop",
		`{"type":"content_block_stop","index":0}`,
	)

	// 2. 第一个 message_delta 只更新累计用量，不产生下游业务块。
	usageEvents := mustConvertStream(
		t,
		converter,
		"message_delta",
		`{"type":"message_delta","delta":{},"usage":{"output_tokens":4}}`,
	)
	if len(usageEvents) != 0 {
		t.Fatalf("usage-only message_delta events = %+v, want empty", usageEvents)
	}

	// 3. 后续 message_delta 可以只提供停止原因并生成唯一 finish_reason。
	finishEvents := mustConvertStream(
		t,
		converter,
		"message_delta",
		`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null}}`,
	)
	assertStreamFrames(t, finishEvents, []string{
		`data: {"id":"msg_stream","object":"chat.completion.chunk","created":11,"model":"claude-stream","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n",
	})

	// 4. message_stop 使用前一事件累计的输出用量生成最终用量块。
	stopEvents := mustConvertStream(
		t,
		converter,
		"message_stop",
		`{"type":"message_stop"}`,
	)
	assertStreamFrames(t, stopEvents, []string{
		`data: {"id":"msg_stream","object":"chat.completion.chunk","created":11,"model":"claude-stream","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}` + "\n\n",
		"data: [DONE]\n\n",
	})
}

// TestStreamConverterAllowsTruncatedToolResponse 验证完整工具块可以由长度原因结束。
func TestStreamConverterAllowsTruncatedToolResponse(t *testing.T) {
	// 1. Anthropic 可能在工具调用内容已经形成后因 token 或上下文上限停止。
	converter := startedStreamConverter(t, false)
	_ = mustConvertStream(
		t,
		converter,
		"content_block_start",
		`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"query":"partial"}}}`,
	)
	_ = mustConvertStream(
		t,
		converter,
		"content_block_stop",
		`{"type":"content_block_stop","index":0}`,
	)

	// 2. max_tokens 应映射为 length，而不是因存在 tool_use 被误判为非法。
	finishEvents := mustConvertStream(
		t,
		converter,
		"message_delta",
		`{"type":"message_delta","delta":{"stop_reason":"max_tokens"},"usage":{"output_tokens":8}}`,
	)
	assertStreamFrames(t, finishEvents, []string{
		`data: {"id":"msg_stream","object":"chat.completion.chunk","created":11,"model":"claude-stream","choices":[{"index":0,"delta":{},"finish_reason":"length"}]}` + "\n\n",
	})
}

// TestStreamConverterTools 验证多个工具索引、参数分片、初始参数和工具停止原因。
func TestStreamConverterTools(t *testing.T) {
	// 1. 创建已处理 message_start 的流转换器。
	converter := startedStreamConverter(t, false)

	// 2. 第一个空输入工具按出现顺序分配索引零，并以空 arguments 开始。
	firstStart := mustConvertStream(
		t,
		converter,
		"content_block_start",
		`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_weather","name":"weather","input":{}}}`,
	)
	assertStreamFrames(t, firstStart, []string{
		`data: {"id":"msg_stream","object":"chat.completion.chunk","created":11,"model":"claude-stream","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"toolu_weather","type":"function","function":{"name":"weather","arguments":""}}]},"finish_reason":null}]}` + "\n\n",
	})

	// 3. partial_json 必须原样作为 arguments 增量输出并在内部累计校验。
	firstDelta := mustConvertStream(
		t,
		converter,
		"content_block_delta",
		`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"city\":"}}`,
	)
	secondDelta := mustConvertStream(
		t,
		converter,
		"content_block_delta",
		`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"\"上海\"}"}}`,
	)
	assertStreamFrames(t, append(firstDelta, secondDelta...), []string{
		`data: {"id":"msg_stream","object":"chat.completion.chunk","created":11,"model":"claude-stream","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"city\":"}}]},"finish_reason":null}]}` + "\n\n",
		`data: {"id":"msg_stream","object":"chat.completion.chunk","created":11,"model":"claude-stream","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"上海\"}"}}]},"finish_reason":null}]}` + "\n\n",
	})
	if events := mustConvertStream(
		t,
		converter,
		"content_block_stop",
		`{"type":"content_block_stop","index":2}`,
	); len(events) != 0 {
		t.Fatalf("first tool stop events = %+v, want empty", events)
	}

	// 4. 第二个工具使用稳定索引一，并保留非空初始对象参数。
	secondStart := mustConvertStream(
		t,
		converter,
		"content_block_start",
		`{"type":"content_block_start","index":4,"content_block":{"type":"tool_use","id":"toolu_clock","name":"clock","input":{"zone":"UTC"}}}`,
	)
	assertStreamFrames(t, secondStart, []string{
		`data: {"id":"msg_stream","object":"chat.completion.chunk","created":11,"model":"claude-stream","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"toolu_clock","type":"function","function":{"name":"clock","arguments":"{\"zone\":\"UTC\"}"}}]},"finish_reason":null}]}` + "\n\n",
	})
	if events := mustConvertStream(
		t,
		converter,
		"content_block_stop",
		`{"type":"content_block_stop","index":4}`,
	); len(events) != 0 {
		t.Fatalf("second tool stop events = %+v, want empty", events)
	}

	// 5. 工具停止原因转换为 tool_calls，未启用用量时 message_stop 只输出 DONE。
	finish := mustConvertStream(
		t,
		converter,
		"message_delta",
		`{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":6}}`,
	)
	assertStreamFrames(t, finish, []string{
		`data: {"id":"msg_stream","object":"chat.completion.chunk","created":11,"model":"claude-stream","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n",
	})
	stop := mustConvertStream(t, converter, "message_stop", `{"type":"message_stop"}`)
	assertStreamFrames(t, stop, []string{"data: [DONE]\n\n"})
	if !stop[0].Done {
		t.Fatal("message_stop Done = false, want true")
	}
}

// TestStreamConverterCompletesEmptyToolArguments 验证无 partial_json 的空工具输入最终形成合法对象。
func TestStreamConverterCompletesEmptyToolArguments(t *testing.T) {
	// 1. 开始一个初始 input 为空对象的工具内容块。
	converter := startedStreamConverter(t, false)
	_ = mustConvertStream(
		t,
		converter,
		"content_block_start",
		`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_empty","name":"empty","input":{}}}`,
	)

	// 2. content_block_stop 必须补发 `{}` 参数增量。
	events := mustConvertStream(
		t,
		converter,
		"content_block_stop",
		`{"type":"content_block_stop","index":0}`,
	)
	assertStreamFrames(t, events, []string{
		`data: {"id":"msg_stream","object":"chat.completion.chunk","created":11,"model":"claude-stream","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{}"}}]},"finish_reason":null}]}` + "\n\n",
	})
}

// TestStreamConverterBoundsAccumulatedState 验证内容块和工具参数不能无界增长。
func TestStreamConverterBoundsAccumulatedState(t *testing.T) {
	// 1. 已达到内容块上限时，新的合法块也必须在分配状态前拒绝。
	blockConverter := startedStreamConverter(t, false)
	for index := 0; index < maxStreamContentBlocks; index++ {
		blockConverter.blocks[index] = &streamBlockState{
			kind:    "text",
			stopped: true,
		}
	}
	events, err := blockConverter.Convert(
		"content_block_start",
		[]byte(`{"type":"content_block_start","index":5000,"content_block":{"type":"text","text":""}}`),
	)
	if events != nil || !errors.Is(err, ErrInvalidResponse) {
		t.Fatalf("content block bound = %+v, %v", events, err)
	}

	// 2. content_block_start 的初始对象在单工具上限处可接受，超过一个字节必须拒绝。
	initialPayload := func(argumentBytes int) []byte {
		// objectOverhead 是固定 `{"value":""}` 对象除字符串内容外的字节数。
		const objectOverhead = len(`{"value":""}`)
		// value 使紧凑后的 input 对象精确达到调用方指定大小。
		value := strings.Repeat("x", argumentBytes-objectOverhead)
		return []byte(
			`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_initial","name":"lookup","input":{"value":"` +
				value +
				`"}}}`,
		)
	}
	exactConverter := startedStreamConverter(t, false)
	exactEvents, exactErr := exactConverter.Convert(
		"content_block_start",
		initialPayload(maxStreamToolArgumentsBytes),
	)
	if exactErr != nil || len(exactEvents) != 1 ||
		exactConverter.toolArgumentBytes != maxStreamToolArgumentsBytes {
		t.Fatalf(
			"exact initial argument bound = events %d, bytes %d, error %v",
			len(exactEvents),
			exactConverter.toolArgumentBytes,
			exactErr,
		)
	}
	overConverter := startedStreamConverter(t, false)
	overEvents, overErr := overConverter.Convert(
		"content_block_start",
		initialPayload(maxStreamToolArgumentsBytes+1),
	)
	if overEvents != nil || !errors.Is(overErr, ErrInvalidResponse) {
		t.Fatalf("oversized initial argument bound = events %d, error %v", len(overEvents), overErr)
	}

	// 3. 全消息工具参数总量接近上限时，新增分片不得继续占用内存。
	argumentConverter := startedStreamConverter(t, false)
	_ = mustConvertStream(
		t,
		argumentConverter,
		"content_block_start",
		`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"lookup","input":{}}}`,
	)
	argumentConverter.toolArgumentBytes = maxStreamTotalToolArgumentsBytes - 1
	events, err = argumentConverter.Convert(
		"content_block_delta",
		[]byte(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{}"}}`),
	)
	if events != nil || !errors.Is(err, ErrInvalidResponse) {
		t.Fatalf("tool argument bound = %+v, %v", events, err)
	}
}

// TestStreamConverterRejectsInvalidSequences 验证事件名称、生命周期和内容类型错误。
func TestStreamConverterRejectsInvalidSequences(t *testing.T) {
	// 1. 每个用例使用独立转换器并执行一个最小非法序列。
	tests := []struct {
		name string
		run  func(*testing.T, *StreamConverter) error
	}{
		{
			name: "event name mismatch",
			run: func(_ *testing.T, converter *StreamConverter) error {
				_, err := converter.Convert("ping", []byte(`{"type":"message_start"}`))
				return err
			},
		},
		{
			name: "malformed payload",
			run: func(_ *testing.T, converter *StreamConverter) error {
				_, err := converter.Convert("ping", []byte(`{`))
				return err
			},
		},
		{
			name: "duplicate payload field",
			run: func(_ *testing.T, converter *StreamConverter) error {
				_, err := converter.Convert(
					"ping",
					[]byte(`{"type":"ping","type":"ping"}`),
				)
				return err
			},
		},
		{
			name: "block before message",
			run: func(_ *testing.T, converter *StreamConverter) error {
				_, err := converter.Convert(
					"content_block_start",
					[]byte(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`),
				)
				return err
			},
		},
		{
			name: "duplicate message start",
			run: func(t *testing.T, converter *StreamConverter) error {
				startStream(t, converter)
				_, err := converter.Convert(
					"message_start",
					[]byte(validMessageStartPayload()),
				)
				return err
			},
		},
		{
			name: "unknown content block",
			run: func(t *testing.T, converter *StreamConverter) error {
				startStream(t, converter)
				_, err := converter.Convert(
					"content_block_start",
					[]byte(`{"type":"content_block_start","index":0,"content_block":{"type":"thinking"}}`),
				)
				return err
			},
		},
		{
			name: "delta type mismatch",
			run: func(t *testing.T, converter *StreamConverter) error {
				startStream(t, converter)
				mustConvertStream(
					t,
					converter,
					"content_block_start",
					`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
				)
				_, err := converter.Convert(
					"content_block_delta",
					[]byte(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{}"}}`),
				)
				return err
			},
		},
		{
			name: "message delta before block stop",
			run: func(t *testing.T, converter *StreamConverter) error {
				startStream(t, converter)
				mustConvertStream(
					t,
					converter,
					"content_block_start",
					`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
				)
				_, err := converter.Convert(
					"message_delta",
					[]byte(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`),
				)
				return err
			},
		},
		{
			name: "invalid tool json at stop",
			run: func(t *testing.T, converter *StreamConverter) error {
				startStream(t, converter)
				mustConvertStream(
					t,
					converter,
					"content_block_start",
					`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"bad","input":{}}}`,
				)
				mustConvertStream(
					t,
					converter,
					"content_block_delta",
					`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"broken\":"}}`,
				)
				_, err := converter.Convert(
					"content_block_stop",
					[]byte(`{"type":"content_block_stop","index":0}`),
				)
				return err
			},
		},
		{
			name: "finish reason does not match tool blocks",
			run: func(t *testing.T, converter *StreamConverter) error {
				startStream(t, converter)
				mustConvertStream(
					t,
					converter,
					"content_block_start",
					`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
				)
				mustConvertStream(
					t,
					converter,
					"content_block_stop",
					`{"type":"content_block_stop","index":0}`,
				)
				_, err := converter.Convert(
					"message_delta",
					[]byte(`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":1}}`),
				)
				return err
			},
		},
		{
			name: "message stop before delta",
			run: func(t *testing.T, converter *StreamConverter) error {
				startStream(t, converter)
				_, err := converter.Convert("message_stop", []byte(`{"type":"message_stop"}`))
				return err
			},
		},
	}

	// 2. 每个非法序列都必须返回可由 errors.Is 识别的 ErrInvalidResponse。
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// 1. 转换器使用固定时间，避免测试依赖系统时钟。
			converter := NewStreamConverter(false, func() time.Time {
				return time.Unix(11, 0)
			})

			// 2. 当前非法序列不得返回其他分类或原始上游内容。
			err := test.run(t, converter)
			if !errors.Is(err, ErrInvalidResponse) {
				t.Fatalf("sequence error = %v, want ErrInvalidResponse", err)
			}
		})
	}
}

// TestStreamConverterErrorEventIsSanitized 验证流内错误终止流且不泄露原始 message。
func TestStreamConverterErrorEventIsSanitized(t *testing.T) {
	// 1. 构造包含敏感文本的 Anthropic error 事件。
	converter := NewStreamConverter(false, nil)
	events, err := converter.Convert(
		"error",
		[]byte(`{"type":"error","error":{"type":"overloaded_error","message":"secret-key and raw prompt"}}`),
	)

	// 2. 返回错误必须可匹配且不包含原始 message。
	if events != nil || !errors.Is(err, ErrStreamError) {
		t.Fatalf("Convert(error) = %+v, %v, want nil ErrStreamError", events, err)
	}
	if strings.Contains(err.Error(), "secret-key") || strings.Contains(err.Error(), "raw prompt") {
		t.Fatalf("Convert(error) leaked upstream message: %v", err)
	}

	// 3. Finish 保留流错误分类，错误终止后的事件被拒绝。
	if finishErr := converter.Finish(); !errors.Is(finishErr, ErrStreamError) {
		t.Fatalf("Finish() error = %v, want ErrStreamError", finishErr)
	}
	_, afterErr := converter.Convert("ping", []byte(`{"type":"ping"}`))
	if !errors.Is(afterErr, ErrInvalidResponse) {
		t.Fatalf("Convert(after error) error = %v, want ErrInvalidResponse", afterErr)
	}
}

// TestStreamConverterFinishDetectsEarlyEOF 验证所有缺少 message_stop 的 EOF 均归类为上游不可用。
func TestStreamConverterFinishDetectsEarlyEOF(t *testing.T) {
	// 1. 覆盖空流、仅开始以及已收到 message_delta 的三种提前 EOF。
	converters := []*StreamConverter{
		NewStreamConverter(false, nil),
		startedStreamConverter(t, false),
	}
	afterDelta := startedStreamConverter(t, false)
	_ = mustConvertStream(
		t,
		afterDelta,
		"message_delta",
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`,
	)
	converters = append(converters, afterDelta)

	// 2. 每个未终止转换器都必须返回可匹配的 ErrUnavailable。
	for index, converter := range converters {
		if err := converter.Finish(); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("converter %d Finish() error = %v, want ErrUnavailable", index, err)
		}
	}
}

// mustConvertStream 执行一次流事件转换并在失败时终止当前测试。
func mustConvertStream(
	t *testing.T,
	converter *StreamConverter,
	eventName string,
	payload string,
) []StreamEvent {
	// 1. 辅助函数错误归因到调用测试行。
	t.Helper()
	events, err := converter.Convert(eventName, []byte(payload))
	if err != nil {
		t.Fatalf("Convert(%q) error = %v", eventName, err)
	}

	// 2. 返回转换器生成的零个或多个完整帧。
	return events
}

// assertStreamFrames 按顺序比较完整 SSE 帧文本。
func assertStreamFrames(t *testing.T, events []StreamEvent, want []string) {
	// 1. 辅助函数错误归因到调用测试行并先比较帧数量。
	t.Helper()
	if len(events) != len(want) {
		t.Fatalf("stream event count = %d, want %d: %+v", len(events), len(want), events)
	}

	// 2. 每个事件必须与预期完整 data 帧逐字节一致。
	for index := range want {
		if string(events[index].Bytes) != want[index] {
			t.Fatalf(
				"stream event %d = %q, want %q",
				index,
				events[index].Bytes,
				want[index],
			)
		}
	}
}

// startedStreamConverter 返回已经处理合法 message_start 的转换器。
func startedStreamConverter(t *testing.T, includeUsage bool) *StreamConverter {
	// 1. 使用固定时钟创建新的独立转换器。
	t.Helper()
	converter := NewStreamConverter(includeUsage, func() time.Time {
		// 1. 所有工具流测试共享固定 created。
		return time.Unix(11, 0)
	})

	// 2. 消费并验证合法 message_start。
	startStream(t, converter)
	return converter
}

// startStream 向转换器发送标准合法 message_start。
func startStream(t *testing.T, converter *StreamConverter) {
	// 1. 辅助函数错误归因到调用测试行。
	t.Helper()
	events := mustConvertStream(t, converter, "message_start", validMessageStartPayload())

	// 2. 合法 message_start 必须生成恰好一个角色块。
	if len(events) != 1 {
		t.Fatalf("message_start event count = %d, want 1", len(events))
	}
}

// validMessageStartPayload 返回流测试使用的标准 message_start JSON。
func validMessageStartPayload() string {
	// 1. 固定消息身份和输入用量便于后续精确断言。
	return `{"type":"message_start","message":{"id":"msg_stream","type":"message","role":"assistant","content":[],"model":"claude-stream","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":3,"output_tokens":0}}}`
}
