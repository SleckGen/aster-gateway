package anthropic

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"

	"aster-gateway/internal/modelapi"
)

// TestConvertChatRequestMapsCompleteConversation 验证完整多轮、图片和工具请求转换。
func TestConvertChatRequestMapsCompleteConversation(t *testing.T) {
	// 1. 使用公开 OpenAI 形状构造包含所有已支持语义的请求。
	body := []byte(`{
		"model":"claude-test",
		"messages":[
			{"role":"system","content":"遵守安全要求"},
			{"role":"developer","content":[{"type":"text","text":"使用简洁中文"}]},
			{"role":"user","content":[
				{"type":"text","text":"查询上海天气"},
				{"type":"image_url","image_url":{"url":"https://images.example/weather.png","detail":"auto"}}
			]},
			{"role":"assistant","content":"正在查询","tool_calls":[{
				"id":"call_1",
				"type":"function",
				"function":{"name":"weather","arguments":"{ \"city\": \"上海\" }"}
			}]},
			{"role":"tool","tool_call_id":"call_1","content":"晴"},
			{"role":"user","content":[{
				"type":"image_url",
				"image_url":{"url":"data:image/png;base64,aGVsbG8="}
			}]}
		],
		"max_completion_tokens":128,
		"stream":true,
		"stream_options":{"include_usage":true},
		"temperature":0.25,
		"top_p":0.8,
		"stop":["END"],
		"tools":[{
			"type":"function",
			"function":{
				"name":"weather",
				"description":"查询天气",
				"parameters":{"type":"object","properties":{"city":{"type":"string"}}}
			}
		}],
		"tool_choice":"required",
		"parallel_tool_calls":false
	}`)
	normalized, err := modelapi.ParseChatCompletionRequest(body)
	if err != nil {
		t.Fatalf("ParseChatCompletionRequest() error = %v", err)
	}

	// 2. 转换后的顶层字段必须保留协议语义且不携带本地 include_usage。
	converted, err := ConvertChatRequest(normalized)
	if err != nil {
		t.Fatalf("ConvertChatRequest() error = %v", err)
	}
	if converted.Model != "claude-test" ||
		converted.MaxTokens != 128 ||
		!converted.Stream ||
		converted.Temperature == nil ||
		*converted.Temperature != 0.25 ||
		converted.TopP == nil ||
		*converted.TopP != 0.8 ||
		len(converted.StopSequences) != 1 ||
		converted.StopSequences[0] != "END" {
		t.Fatalf("converted scalar fields = %+v", converted)
	}
	if len(converted.System) != 2 ||
		converted.System[0].Text != "遵守安全要求" ||
		converted.System[1].Text != "使用简洁中文" {
		t.Fatalf("converted system = %+v", converted.System)
	}

	// 3. 对话消息必须保序映射；工具结果与紧随的用户图片合并为一个用户轮次。
	if len(converted.Messages) != 3 {
		t.Fatalf("len(Messages) = %d, want 3", len(converted.Messages))
	}
	firstMessage := converted.Messages[0]
	if firstMessage.Role != "user" ||
		len(firstMessage.Content) != 2 ||
		firstMessage.Content[0].Text != "查询上海天气" ||
		firstMessage.Content[1].Source == nil ||
		firstMessage.Content[1].Source.Type != "url" ||
		firstMessage.Content[1].Source.URL != "https://images.example/weather.png" {
		t.Fatalf("first message = %+v", firstMessage)
	}
	assistantMessage := converted.Messages[1]
	if assistantMessage.Role != "assistant" ||
		len(assistantMessage.Content) != 2 ||
		assistantMessage.Content[0].Text != "正在查询" ||
		assistantMessage.Content[1].Type != "tool_use" ||
		assistantMessage.Content[1].ID != "call_1" ||
		assistantMessage.Content[1].Name != "weather" ||
		string(assistantMessage.Content[1].Input) != `{"city":"上海"}` {
		t.Fatalf("assistant message = %+v", assistantMessage)
	}
	toolMessage := converted.Messages[2]
	if toolMessage.Role != "user" ||
		len(toolMessage.Content) != 2 ||
		toolMessage.Content[0].Type != "tool_result" ||
		toolMessage.Content[0].ToolUseID != "call_1" ||
		string(toolMessage.Content[0].Content) != `"晴"` {
		t.Fatalf("tool result message = %+v", toolMessage)
	}
	inlineImage := toolMessage.Content[1].Source
	if inlineImage == nil ||
		inlineImage.Type != "base64" ||
		inlineImage.MediaType != "image/png" ||
		inlineImage.Data != "aGVsbG8=" {
		t.Fatalf("inline image = %+v", inlineImage)
	}

	// 4. 工具 Schema 与 required/禁止并行选择必须映射到 Anthropic 字段。
	if len(converted.Tools) != 1 ||
		converted.Tools[0].Name != "weather" ||
		!json.Valid(converted.Tools[0].InputSchema) ||
		converted.ToolChoice == nil ||
		converted.ToolChoice.Type != "any" ||
		!converted.ToolChoice.DisableParallelToolUse {
		t.Fatalf("converted tools = %+v, choice = %+v", converted.Tools, converted.ToolChoice)
	}
	encoded, err := json.Marshal(converted)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	if strings.Contains(string(encoded), "include_usage") ||
		strings.Contains(string(encoded), "stream_options") {
		t.Fatalf("encoded request leaked local stream options: %s", encoded)
	}
}

// TestConvertChatRequestGroupsParallelToolResultsBeforeUserContent 验证并行结果合并后始终位于普通内容之前。
func TestConvertChatRequestGroupsParallelToolResultsBeforeUserContent(t *testing.T) {
	// 1. 规范化一组逆序返回的并行工具结果及其后续用户文本。
	body := []byte(`{
		"model":"claude-test",
		"messages":[
			{"role":"user","content":"run tools"},
			{"role":"assistant","content":null,"tool_calls":[
				{"id":"call-a","type":"function","function":{"name":"first","arguments":"{}"}},
				{"id":"call-b","type":"function","function":{"name":"second","arguments":"{}"}}
			]},
			{"role":"tool","tool_call_id":"call-b","content":"B"},
			{"role":"tool","tool_call_id":"call-a","content":"A"},
			{"role":"user","content":"summarize"}
		],
		"max_tokens":32
	}`)
	normalized, err := modelapi.ParseChatCompletionRequest(body)
	if err != nil {
		t.Fatalf("ParseChatCompletionRequest() error = %v", err)
	}

	// 2. 两个 tool_result 必须按输入顺序处于同一用户轮次开头，文本只能随后出现。
	converted, err := ConvertChatRequest(normalized)
	if err != nil {
		t.Fatalf("ConvertChatRequest() error = %v", err)
	}
	if len(converted.Messages) != 3 {
		t.Fatalf("len(Messages) = %d, want 3", len(converted.Messages))
	}
	resultTurn := converted.Messages[2]
	if resultTurn.Role != "user" ||
		len(resultTurn.Content) != 3 ||
		resultTurn.Content[0].Type != "tool_result" ||
		resultTurn.Content[0].ToolUseID != "call-b" ||
		resultTurn.Content[1].Type != "tool_result" ||
		resultTurn.Content[1].ToolUseID != "call-a" ||
		resultTurn.Content[2].Type != "text" ||
		resultTurn.Content[2].Text != "summarize" {
		t.Fatalf("parallel result turn = %+v", resultTurn)
	}
}

// TestConvertChatRequestMapsToolChoiceModes 验证四种工具选择策略。
func TestConvertChatRequestMapsToolChoiceModes(t *testing.T) {
	// 1. tests 为每种 OpenAI 策略准备预期 Anthropic 类型和名称。
	tests := []struct {
		// name 是子测试名称。
		name string
		// choice 是 OpenAI tool_choice JSON。
		choice string
		// wantType 是期望 Anthropic 类型；空值表示字段应省略。
		wantType string
		// wantName 是指定工具策略的期望名称。
		wantName string
	}{
		{name: "auto", choice: `"auto"`, wantType: "auto"},
		{name: "required", choice: `"required"`, wantType: "any"},
		{
			name:     "named",
			choice:   `{"type":"function","function":{"name":"lookup"}}`,
			wantType: "tool",
			wantName: "lookup",
		},
		{name: "none", choice: `"none"`},
	}

	// 2. 每种策略通过规范化解析器进入相同转换入口。
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// requestBody 使用固定工具定义，只替换当前策略。
			requestBody := []byte(`{
				"model":"claude-test",
				"messages":[{"role":"user","content":"hello"}],
				"max_tokens":32,
				"tools":[{
					"type":"function",
					"function":{"name":"lookup","parameters":{"type":"object"}}
				}],
				"tool_choice":` + test.choice + `
			}`)
			normalized, err := modelapi.ParseChatCompletionRequest(requestBody)
			if err != nil {
				t.Fatalf("ParseChatCompletionRequest() error = %v", err)
			}
			converted, err := ConvertChatRequest(normalized)
			if err != nil {
				t.Fatalf("ConvertChatRequest() error = %v", err)
			}

			// none 必须同时省略 tools 与 tool_choice，其他策略必须保留工具。
			if test.wantType == "" {
				if converted.ToolChoice != nil || len(converted.Tools) != 0 {
					t.Fatalf("none conversion = tools %+v, choice %+v", converted.Tools, converted.ToolChoice)
				}
				return
			}
			if converted.ToolChoice == nil ||
				converted.ToolChoice.Type != test.wantType ||
				converted.ToolChoice.Name != test.wantName ||
				len(converted.Tools) != 1 {
				t.Fatalf("conversion = tools %+v, choice %+v", converted.Tools, converted.ToolChoice)
			}
		})
	}
}

// TestConvertChatRequestRejectsInvalidManualValues 验证转换器防御手工构造的非法规范化值。
func TestConvertChatRequestRejectsInvalidManualValues(t *testing.T) {
	// 1. validRequest 返回每个子测试独占的最小合法基线。
	validRequest := func() modelapi.ChatRequest {
		// 默认 none 策略允许没有工具定义。
		return modelapi.ChatRequest{
			Model:     "claude-test",
			MaxTokens: 16,
			Messages: []modelapi.Message{{
				Role: modelapi.RoleUser,
				Content: []modelapi.ContentPart{{
					Kind: modelapi.ContentPartText,
					Text: "hello",
				}},
			}},
			ToolChoice: modelapi.ToolChoice{Kind: modelapi.ToolChoiceNone},
		}
	}
	// tests 描述每种不会由正规解析器产生的非法状态。
	tests := []struct {
		// name 是子测试名称。
		name string
		// mutate 把合法基线变为目标非法状态。
		mutate func(*modelapi.ChatRequest)
	}{
		{name: "empty model", mutate: func(request *modelapi.ChatRequest) {
			request.Model = ""
		}},
		{name: "token overflow", mutate: func(request *modelapi.ChatRequest) {
			request.MaxTokens = -1
		}},
		{name: "system after dialog", mutate: func(request *modelapi.ChatRequest) {
			request.Messages = append(request.Messages, modelapi.Message{
				Role: modelapi.RoleSystem,
				Content: []modelapi.ContentPart{{
					Kind: modelapi.ContentPartText,
					Text: "late",
				}},
			})
		}},
		{name: "assistant image", mutate: func(request *modelapi.ChatRequest) {
			request.Messages = []modelapi.Message{{
				Role: modelapi.RoleAssistant,
				Content: []modelapi.ContentPart{{
					Kind: modelapi.ContentPartImage,
					Image: modelapi.ImageSource{
						Kind: modelapi.ImageSourceURL,
						URL:  "https://images.example/a.png",
					},
				}},
			}}
		}},
		{name: "unknown tool result", mutate: func(request *modelapi.ChatRequest) {
			request.Messages = append(request.Messages, modelapi.Message{
				Role:       modelapi.RoleTool,
				ToolCallID: "missing",
				Content: []modelapi.ContentPart{{
					Kind: modelapi.ContentPartText,
					Text: "result",
				}},
			})
		}},
		{name: "intervening user before tool result", mutate: func(request *modelapi.ChatRequest) {
			request.Messages = []modelapi.Message{
				{
					Role: modelapi.RoleAssistant,
					ToolCalls: []modelapi.ToolCall{{
						ID:        "call_1",
						Name:      "lookup",
						Arguments: []byte(`{}`),
					}},
				},
				{
					Role: modelapi.RoleUser,
					Content: []modelapi.ContentPart{{
						Kind: modelapi.ContentPartText,
						Text: "intervening",
					}},
				},
				{
					Role:       modelapi.RoleTool,
					ToolCallID: "call_1",
					Content: []modelapi.ContentPart{{
						Kind: modelapi.ContentPartText,
						Text: "late",
					}},
				},
			}
		}},
		{name: "incomplete parallel tool results", mutate: func(request *modelapi.ChatRequest) {
			request.Messages = []modelapi.Message{
				{
					Role: modelapi.RoleAssistant,
					ToolCalls: []modelapi.ToolCall{
						{ID: "call_1", Name: "first", Arguments: []byte(`{}`)},
						{ID: "call_2", Name: "second", Arguments: []byte(`{}`)},
					},
				},
				{
					Role:       modelapi.RoleTool,
					ToolCallID: "call_1",
					Content: []modelapi.ContentPart{{
						Kind: modelapi.ContentPartText,
						Text: "only one",
					}},
				},
			}
		}},
		{name: "invalid temperature", mutate: func(request *modelapi.ChatRequest) {
			value := 2.0
			request.Temperature = &value
		}},
		{name: "invalid top p", mutate: func(request *modelapi.ChatRequest) {
			value := math.Inf(1)
			request.TopP = &value
		}},
		{name: "unsafe image URL", mutate: func(request *modelapi.ChatRequest) {
			request.Messages[0].Content = []modelapi.ContentPart{{
				Kind: modelapi.ContentPartImage,
				Image: modelapi.ImageSource{
					Kind: modelapi.ImageSourceURL,
					URL:  "https://user:secret@images.example/a.png",
				},
			}}
		}},
		{name: "invalid image base64", mutate: func(request *modelapi.ChatRequest) {
			request.Messages[0].Content = []modelapi.ContentPart{{
				Kind: modelapi.ContentPartImage,
				Image: modelapi.ImageSource{
					Kind:      modelapi.ImageSourceBase64,
					MediaType: "image/png",
					Data:      "not-base64",
				},
			}}
		}},
		{name: "duplicate tool arguments", mutate: func(request *modelapi.ChatRequest) {
			request.Messages = append(request.Messages, modelapi.Message{
				Role: modelapi.RoleAssistant,
				ToolCalls: []modelapi.ToolCall{{
					ID:        "call_1",
					Name:      "lookup",
					Arguments: []byte(`{"city":"上海","city":"北京"}`),
				}},
			})
		}},
		{name: "nested duplicate tool schema", mutate: func(request *modelapi.ChatRequest) {
			request.Tools = []modelapi.Tool{{
				Name:        "lookup",
				InputSchema: []byte(`{"type":"object","properties":{"city":{"type":"string","type":"number"}}}`),
			}}
			request.ToolChoice = modelapi.ToolChoice{Kind: modelapi.ToolChoiceAuto}
		}},
		{name: "tool choice without tools", mutate: func(request *modelapi.ChatRequest) {
			request.ToolChoice = modelapi.ToolChoice{Kind: modelapi.ToolChoiceRequired}
		}},
	}

	// 2. 所有非法状态必须返回安全 ConversionError 且不产生部分请求。
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := validRequest()
			test.mutate(&request)
			converted, err := ConvertChatRequest(request)
			var conversionErr *modelapi.ConversionError
			if !errors.As(err, &conversionErr) {
				t.Fatalf("ConvertChatRequest() error = %v, want ConversionError", err)
			}
			if converted.Model != "" || len(converted.Messages) != 0 {
				t.Fatalf("ConvertChatRequest() partial result = %+v", converted)
			}
		})
	}
}

// TestConvertChatRequestNormalizesManualModel 验证手工规范化请求也清理模型首尾空白。
func TestConvertChatRequestNormalizesManualModel(t *testing.T) {
	// 1. 构造除模型空白外合法的供应商无关请求。
	request := modelapi.ChatRequest{
		Model:     "  claude-test  ",
		MaxTokens: 16,
		Messages: []modelapi.Message{{
			Role: modelapi.RoleUser,
			Content: []modelapi.ContentPart{{
				Kind: modelapi.ContentPartText,
				Text: "hello",
			}},
		}},
		ToolChoice: modelapi.ToolChoice{Kind: modelapi.ToolChoiceNone},
	}

	// 2. 转换结果使用与正式解析器一致的模型规范化值。
	converted, err := ConvertChatRequest(request)
	if err != nil {
		t.Fatalf("ConvertChatRequest() error = %v", err)
	}
	if converted.Model != "claude-test" {
		t.Fatalf("Model = %q, want %q", converted.Model, "claude-test")
	}
}
