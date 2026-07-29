package modelapi

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

// invalidRequestCase 描述一个应返回稳定转换错误的表驱动场景。
type invalidRequestCase struct {
	// name 是测试子场景名称。
	name string
	// body 是待解析的完整 JSON 请求。
	body string
	// code 是期望的稳定错误码。
	code ConversionErrorCode
	// param 是期望的固定协议字段。
	param string
}

// toolChoiceCase 描述一种工具选择输入及其规范化结果。
type toolChoiceCase struct {
	// name 是测试子场景名称。
	name string
	// extra 是追加到最小请求的工具相关字段。
	extra string
	// kind 是期望的规范化工具选择类型。
	kind ToolChoiceKind
	// toolName 是 named 策略期望保留的函数名。
	toolName string
}

// TestParseChatCompletionRequestNormalizesCoreFields 验证基础字段和系统指令的规范化结果。
func TestParseChatCompletionRequestNormalizesCoreFields(t *testing.T) {
	// body 覆盖新 token 字段、流式用量、采样、停止序列和允许的空语义字段。
	body := []byte(`{
		"model":"  claude-test  ",
		"messages":[
			{"role":"system","content":"system instruction"},
			{"role":"developer","content":[{"type":"text","text":"developer instruction"}]},
			{"role":"user","content":"hello"}
		],
		"max_completion_tokens":1024,
		"stream":true,
		"stream_options":{"include_usage":true},
		"temperature":0,
		"top_p":1,
		"stop":["END","\nSTOP"],
		"n":1,
		"metadata":{},
		"logprobs":null
	}`)

	// 1. 解析完整请求并检查所有规范化字段。
	request, err := ParseChatCompletionRequest(body)
	if err != nil {
		t.Fatalf("ParseChatCompletionRequest() error = %v", err)
	}
	if request.Model != "claude-test" ||
		request.MaxTokens != 1024 ||
		!request.Stream ||
		!request.IncludeUsage {
		t.Fatalf("request core fields = %+v", request)
	}
	if request.Temperature == nil ||
		*request.Temperature != 0 ||
		request.TopP == nil ||
		*request.TopP != 1 {
		t.Fatalf("request sampling fields = temperature %v, top_p %v", request.Temperature, request.TopP)
	}
	if !reflect.DeepEqual(request.StopSequences, []string{"END", "\nSTOP"}) {
		t.Fatalf("StopSequences = %#v", request.StopSequences)
	}
	if request.ToolChoice.Kind != ToolChoiceNone || len(request.Tools) != 0 {
		t.Fatalf("tool defaults = %+v, tools = %+v", request.ToolChoice, request.Tools)
	}
	// 2. 系统、开发者和用户消息保持调用方顺序与角色。
	if len(request.Messages) != 3 ||
		request.Messages[0].Role != RoleSystem ||
		request.Messages[1].Role != RoleDeveloper ||
		request.Messages[2].Role != RoleUser {
		t.Fatalf("Messages = %+v", request.Messages)
	}
	if request.Messages[1].Content[0].Kind != ContentPartText ||
		request.Messages[1].Content[0].Text != "developer instruction" {
		t.Fatalf("developer content = %+v", request.Messages[1].Content)
	}
}

// TestParseChatCompletionRequestNormalizesImages 验证远程图片和 data URL 的供应商无关表示。
func TestParseChatCompletionRequestNormalizesImages(t *testing.T) {
	// body 同时包含带默认 detail 的 URL 图片和无填充 base64 图片。
	body := []byte(`{
		"model":"claude-test",
		"messages":[{
			"role":"user",
			"content":[
				{"type":"text","text":"describe"},
				{"type":"image_url","image_url":{"url":"HTTPS://example.com/a.png?x=1","detail":"auto"}},
				{"type":"image_url","image_url":{"url":"data:image/png;base64,aGVsbG8"}}
			]
		}],
		"max_tokens":32
	}`)

	// 1. 解析后检查三种内容块顺序。
	request, err := ParseChatCompletionRequest(body)
	if err != nil {
		t.Fatalf("ParseChatCompletionRequest() error = %v", err)
	}
	parts := request.Messages[0].Content
	if len(parts) != 3 ||
		parts[0].Kind != ContentPartText ||
		parts[1].Kind != ContentPartImage ||
		parts[2].Kind != ContentPartImage {
		t.Fatalf("content parts = %+v", parts)
	}
	if parts[1].Image.Kind != ImageSourceURL ||
		parts[1].Image.URL != "https://example.com/a.png?x=1" {
		t.Fatalf("URL image = %+v", parts[1].Image)
	}
	if parts[2].Image.Kind != ImageSourceBase64 ||
		parts[2].Image.MediaType != "image/png" ||
		parts[2].Image.Data != "aGVsbG8=" {
		t.Fatalf("base64 image = %+v", parts[2].Image)
	}
}

// TestParseChatCompletionRequestNormalizesTools 验证工具定义、历史调用、结果和指定选择。
func TestParseChatCompletionRequestNormalizesTools(t *testing.T) {
	// body 使用超过 JavaScript 安全整数范围的参数，验证 RawMessage 不丢失数字文本。
	body := []byte(`{
		"model":"claude-test",
		"messages":[
			{"role":"user","content":"weather"},
			{
				"role":"assistant",
				"content":null,
				"tool_calls":[{
					"id":"call-1",
					"type":"function",
					"function":{
						"name":"get_weather",
						"arguments":"{\"location\":\"Paris\",\"count\":9007199254740993}"
					}
				}]
			},
			{
				"role":"tool",
				"tool_call_id":"call-1",
				"content":[{"type":"text","text":"sunny"}]
			}
		],
		"max_tokens":64,
		"tools":[{
			"type":"function",
			"function":{
				"name":"get_weather",
				"description":"Get weather",
				"parameters":{
					"type":"object",
					"properties":{"location":{"type":"string"}},
					"required":["location"]
				},
				"strict":null
			}
		}],
		"tool_choice":{"type":"function","function":{"name":"get_weather"}},
		"parallel_tool_calls":false
	}`)

	// 1. 解析并检查工具定义与选择。
	request, err := ParseChatCompletionRequest(body)
	if err != nil {
		t.Fatalf("ParseChatCompletionRequest() error = %v", err)
	}
	if len(request.Tools) != 1 ||
		request.Tools[0].Name != "get_weather" ||
		request.Tools[0].Description != "Get weather" ||
		request.ToolChoice.Kind != ToolChoiceNamed ||
		request.ToolChoice.Name != "get_weather" ||
		request.ParallelToolCalls == nil ||
		*request.ParallelToolCalls {
		t.Fatalf("normalized tools = %+v, choice = %+v", request.Tools, request.ToolChoice)
	}
	// 2. 工具 Schema 和参数都保持为对象 JSON。
	var schema map[string]json.RawMessage
	if err := json.Unmarshal(request.Tools[0].InputSchema, &schema); err != nil || schema["type"] == nil {
		t.Fatalf("InputSchema = %s, error = %v", request.Tools[0].InputSchema, err)
	}
	toolCall := request.Messages[1].ToolCalls[0]
	if toolCall.ID != "call-1" ||
		toolCall.Name != "get_weather" ||
		!strings.Contains(string(toolCall.Arguments), "9007199254740993") {
		t.Fatalf("ToolCall = %+v", toolCall)
	}
	if request.Messages[2].ToolCallID != "call-1" ||
		request.Messages[2].Content[0].Text != "sunny" {
		t.Fatalf("tool result message = %+v", request.Messages[2])
	}
	// 3. 修改输入切片不会改变规范化后的 JSON 数据。
	for index := range body {
		body[index] = 'x'
	}
	if !strings.Contains(string(request.Tools[0].InputSchema), `"location"`) ||
		!strings.Contains(string(toolCall.Arguments), `"Paris"`) {
		t.Fatal("normalized request retained mutable input storage")
	}
}

// TestParseChatCompletionRequestPreservesGoogleThoughtSignature 验证 Google 兼容扩展按原值规范化。
func TestParseChatCompletionRequestPreservesGoogleThoughtSignature(t *testing.T) {
	// body 构造一个携带真实思考签名的完整函数调用闭环。
	body := []byte(`{
		"model":"gemini-3-pro",
		"messages":[
			{"role":"user","content":"查询天气"},
			{"role":"assistant","content":null,"tool_calls":[{
				"id":"call-1",
				"type":"function",
				"function":{"name":"weather.lookup","arguments":"{\"city\":\"杭州\"}"},
				"extra_content":{"google":{"thought_signature":"signed-value"}}
			}]},
			{"role":"tool","tool_call_id":"call-1","content":"晴"}
		],
		"max_tokens":64
	}`)

	// 1. 解析结果必须把签名保存在它所属的唯一工具调用上。
	request, err := ParseChatCompletionRequest(body)
	if err != nil {
		t.Fatalf("ParseChatCompletionRequest() error = %v", err)
	}
	call := request.Messages[1].ToolCalls[0]
	if call.ThoughtSignature != "signed-value" {
		t.Fatalf("ThoughtSignature = %q", call.ThoughtSignature)
	}
}

// TestParseChatCompletionRequestRejectsInvalidGoogleThoughtSignature 验证扩展严格拒绝歧义结构。
func TestParseChatCompletionRequestRejectsInvalidGoogleThoughtSignature(t *testing.T) {
	// cases 覆盖空值、未知嵌套字段和超限签名。
	cases := []struct {
		// name 是子场景名称。
		name string
		// extraContent 是直接放入工具调用对象的扩展字段。
		extraContent string
	}{
		{name: "empty", extraContent: `{"google":{"thought_signature":""}}`},
		{name: "unknown", extraContent: `{"google":{"thought_signature":"ok","other":true}}`},
		{
			name: "too large",
			extraContent: `{"google":{"thought_signature":"` +
				strings.Repeat("a", maxThoughtSignatureBytes+1) + `"}}`,
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			// body 每次使用完整工具闭环，确保失败只来自扩展结构。
			body := []byte(`{
				"model":"gemini-3-pro",
				"messages":[
					{"role":"user","content":"x"},
					{"role":"assistant","content":null,"tool_calls":[{
						"id":"call-1","type":"function",
						"function":{"name":"lookup","arguments":"{}"},
						"extra_content":` + test.extraContent + `
					}]},
					{"role":"tool","tool_call_id":"call-1","content":"ok"}
				],
				"max_tokens":8
			}`)

			// 1. 所有歧义或超限扩展都必须返回固定 messages 错误。
			_, err := ParseChatCompletionRequest(body)
			var conversionErr *ConversionError
			if !errors.As(err, &conversionErr) ||
				conversionErr.Param != "messages" {
				t.Fatalf("error = %#v", err)
			}
		})
	}
}

// TestParseChatCompletionRequestAcceptsGeminiImageMediaTypes 验证公共层保留 Gemini 图片格式。
func TestParseChatCompletionRequestAcceptsGeminiImageMediaTypes(t *testing.T) {
	// 1. HEIC 与 HEIF 都应规范化为标准 base64 图片来源。
	for _, mediaType := range []string{"image/heic", "image/heif"} {
		body := []byte(`{
			"model":"gemini-3-pro",
			"messages":[{"role":"user","content":[
				{"type":"text","text":"描述"},
				{"type":"image_url","image_url":{"url":"data:` +
			mediaType + `;base64,aGVsbG8="}}
			]}],
			"max_tokens":8
		}`)
		request, err := ParseChatCompletionRequest(body)
		if err != nil {
			t.Fatalf("%s error = %v", mediaType, err)
		}
		if request.Messages[0].Content[1].Image.MediaType != mediaType {
			t.Fatalf("media type = %q", request.Messages[0].Content[1].Image.MediaType)
		}
	}
}

// TestParseChatCompletionRequestAcceptsImmediateParallelToolResults 验证并行结果可以连续响应最近的工具调用。
func TestParseChatCompletionRequestAcceptsImmediateParallelToolResults(t *testing.T) {
	// 1. 两个结果以不同于声明的顺序紧邻 assistant，随后继续普通用户消息。
	body := []byte(`{
		"model":"claude-test",
		"messages":[
			{"role":"assistant","content":null,"tool_calls":[
				{"id":"call-a","type":"function","function":{"name":"first","arguments":"{}"}},
				{"id":"call-b","type":"function","function":{"name":"second","arguments":"{}"}}
			]},
			{"role":"tool","tool_call_id":"call-b","content":"second result"},
			{"role":"tool","tool_call_id":"call-a","content":"first result"},
			{"role":"user","content":"continue"}
		],
		"max_tokens":64
	}`)

	// 2. 解析器必须保留并行结果顺序，并允许完整结果组之后继续对话。
	request, err := ParseChatCompletionRequest(body)
	if err != nil {
		t.Fatalf("ParseChatCompletionRequest() error = %v", err)
	}
	if len(request.Messages) != 4 ||
		request.Messages[1].ToolCallID != "call-b" ||
		request.Messages[2].ToolCallID != "call-a" ||
		request.Messages[3].Role != RoleUser {
		t.Fatalf("normalized parallel messages = %+v", request.Messages)
	}
}

// TestParseChatCompletionRequestAppliesToolChoiceDefaults 验证工具选择默认值与显式策略。
func TestParseChatCompletionRequestAppliesToolChoiceDefaults(t *testing.T) {
	// functionTool 是所有启用工具场景共用的合法函数定义。
	functionTool := `,"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]`
	// testCases 覆盖无工具、默认 auto、required、none 和指定函数。
	testCases := []toolChoiceCase{
		{name: "no tools", kind: ToolChoiceNone},
		{name: "tools default auto", extra: functionTool, kind: ToolChoiceAuto},
		{name: "required", extra: functionTool + `,"tool_choice":"required"`, kind: ToolChoiceRequired},
		{name: "none", extra: functionTool + `,"tool_choice":"none"`, kind: ToolChoiceNone},
		{
			name:     "named",
			extra:    functionTool + `,"tool_choice":{"type":"function","function":{"name":"lookup"}}`,
			kind:     ToolChoiceNamed,
			toolName: "lookup",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			// 1. 每个场景从同一最小合法请求构造。
			request, err := ParseChatCompletionRequest([]byte(minimalChatRequest(testCase.extra)))
			if err != nil {
				t.Fatalf("ParseChatCompletionRequest() error = %v", err)
			}
			if request.ToolChoice.Kind != testCase.kind ||
				request.ToolChoice.Name != testCase.toolName {
				t.Fatalf("ToolChoice = %+v", request.ToolChoice)
			}
		})
	}
}

// TestParseChatCompletionRequestRejectsInvalidRequests 验证所有严格结构和语义边界。
func TestParseChatCompletionRequestRejectsInvalidRequests(t *testing.T) {
	// validTool 是需要工具定义的非法场景使用的合法前缀。
	validTool := `,"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]`
	// testCases 按协议区域覆盖顶层、消息、图片、工具和控制字段。
	testCases := []invalidRequestCase{
		{name: "malformed JSON", body: `{`, code: ConversionCodeInvalidRequest},
		{name: "top-level array", body: `[]`, code: ConversionCodeInvalidRequest},
		{name: "trailing JSON", body: minimalChatRequest("") + `{}`, code: ConversionCodeInvalidRequest},
		{
			name: "duplicate top-level field",
			body: `{"model":"m","model":"n","messages":[{"role":"user","content":"x"}],"max_tokens":1}`,
			code: ConversionCodeInvalidRequest,
		},
		{
			name:  "unknown top-level field",
			body:  minimalChatRequest(`,"future_extension":null`),
			code:  ConversionCodeUnknownField,
			param: "",
		},
		{
			name:  "missing model",
			body:  `{"messages":[{"role":"user","content":"x"}],"max_tokens":1}`,
			code:  ConversionCodeMissingRequired,
			param: "model",
		},
		{
			name:  "model wrong type",
			body:  `{"model":1,"messages":[{"role":"user","content":"x"}],"max_tokens":1}`,
			code:  ConversionCodeInvalidType,
			param: "model",
		},
		{
			name:  "blank model",
			body:  `{"model":"  ","messages":[{"role":"user","content":"x"}],"max_tokens":1}`,
			code:  ConversionCodeUnsupportedValue,
			param: "model",
		},
		{
			name:  "missing messages",
			body:  `{"model":"m","max_tokens":1}`,
			code:  ConversionCodeMissingRequired,
			param: "messages",
		},
		{
			name:  "messages wrong type",
			body:  `{"model":"m","messages":{},"max_tokens":1}`,
			code:  ConversionCodeInvalidType,
			param: "messages",
		},
		{
			name:  "messages empty",
			body:  `{"model":"m","messages":[],"max_tokens":1}`,
			code:  ConversionCodeUnsupportedValue,
			param: "messages",
		},
		{
			name:  "system only",
			body:  `{"model":"m","messages":[{"role":"system","content":"x"}],"max_tokens":1}`,
			code:  ConversionCodeUnsupportedValue,
			param: "messages",
		},
		{
			name: "late system message",
			body: `{"model":"m","messages":[
				{"role":"user","content":"x"},
				{"role":"system","content":"late"}
			],"max_tokens":1}`,
			code:  ConversionCodeUnsupportedValue,
			param: "messages",
		},
		{
			name:  "unknown message role",
			body:  `{"model":"m","messages":[{"role":"observer","content":"x"}],"max_tokens":1}`,
			code:  ConversionCodeUnsupportedValue,
			param: "messages",
		},
		{
			name:  "unknown message field",
			body:  `{"model":"m","messages":[{"role":"user","content":"x","name":"private"}],"max_tokens":1}`,
			code:  ConversionCodeUnknownField,
			param: "messages",
		},
		{
			name:  "duplicate message field",
			body:  `{"model":"m","messages":[{"role":"user","content":"x","content":"y"}],"max_tokens":1}`,
			code:  ConversionCodeInvalidRequest,
			param: "messages",
		},
		{
			name:  "user null content",
			body:  `{"model":"m","messages":[{"role":"user","content":null}],"max_tokens":1}`,
			code:  ConversionCodeInvalidType,
			param: "messages",
		},
		{
			name:  "empty text content",
			body:  `{"model":"m","messages":[{"role":"user","content":""}],"max_tokens":1}`,
			code:  ConversionCodeUnsupportedValue,
			param: "messages",
		},
		{
			name:  "assistant without content or calls",
			body:  `{"model":"m","messages":[{"role":"assistant","content":null}],"max_tokens":1}`,
			code:  ConversionCodeUnsupportedValue,
			param: "messages",
		},
		{
			name: "assistant image",
			body: `{"model":"m","messages":[{
				"role":"assistant",
				"content":[{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]
			}],"max_tokens":1}`,
			code:  ConversionCodeUnsupportedValue,
			param: "messages",
		},
		{
			name: "image unsupported detail",
			body: `{"model":"m","messages":[{
				"role":"user",
				"content":[{"type":"image_url","image_url":{"url":"https://example.com/a.png","detail":"high"}}]
			}],"max_tokens":1}`,
			code:  ConversionCodeUnsupportedValue,
			param: "messages",
		},
		{
			name: "image URL credentials",
			body: `{"model":"m","messages":[{
				"role":"user",
				"content":[{"type":"image_url","image_url":{"url":"https://user:pass@example.com/a.png"}}]
			}],"max_tokens":1}`,
			code:  ConversionCodeUnsupportedValue,
			param: "messages",
		},
		{
			name: "invalid image data",
			body: `{"model":"m","messages":[{
				"role":"user",
				"content":[{"type":"image_url","image_url":{"url":"data:image/svg+xml;base64,PHN2Zz4="}}]
			}],"max_tokens":1}`,
			code:  ConversionCodeUnsupportedValue,
			param: "messages",
		},
		{
			name:  "tool result without call",
			body:  `{"model":"m","messages":[{"role":"tool","tool_call_id":"call-1","content":"x"}],"max_tokens":1}`,
			code:  ConversionCodeUnsupportedValue,
			param: "messages",
		},
		{
			name: "duplicate tool result",
			body: `{"model":"m","messages":[
				{"role":"assistant","content":null,"tool_calls":[
					{"id":"call-1","type":"function","function":{"name":"lookup","arguments":"{}"}}
				]},
				{"role":"tool","tool_call_id":"call-1","content":"one"},
				{"role":"tool","tool_call_id":"call-1","content":"two"}
			],"max_tokens":1}`,
			code:  ConversionCodeUnsupportedValue,
			param: "messages",
		},
		{
			name: "tool result after intervening user",
			body: `{"model":"m","messages":[
				{"role":"assistant","content":null,"tool_calls":[
					{"id":"call-1","type":"function","function":{"name":"lookup","arguments":"{}"}}
				]},
				{"role":"user","content":"intervening"},
				{"role":"tool","tool_call_id":"call-1","content":"late"}
			],"max_tokens":1}`,
			code:  ConversionCodeUnsupportedValue,
			param: "messages",
		},
		{
			name: "incomplete parallel tool results",
			body: `{"model":"m","messages":[
				{"role":"assistant","content":null,"tool_calls":[
					{"id":"call-1","type":"function","function":{"name":"first","arguments":"{}"}},
					{"id":"call-2","type":"function","function":{"name":"second","arguments":"{}"}}
				]},
				{"role":"tool","tool_call_id":"call-1","content":"only one"}
			],"max_tokens":1}`,
			code:  ConversionCodeUnsupportedValue,
			param: "messages",
		},
		{
			name: "duplicate tool call identifier",
			body: `{"model":"m","messages":[
				{"role":"assistant","content":null,"tool_calls":[
					{"id":"call-1","type":"function","function":{"name":"a","arguments":"{}"}},
					{"id":"call-1","type":"function","function":{"name":"b","arguments":"{}"}}
				]}
			],"max_tokens":1}`,
			code:  ConversionCodeUnsupportedValue,
			param: "messages",
		},
		{
			name: "non-function tool call",
			body: `{"model":"m","messages":[{
				"role":"assistant",
				"content":null,
				"tool_calls":[{"id":"call-1","type":"custom","function":{"name":"x","arguments":"{}"}}]
			}],"max_tokens":1}`,
			code:  ConversionCodeUnsupportedValue,
			param: "messages",
		},
		{
			name: "tool arguments not object",
			body: `{"model":"m","messages":[{
				"role":"assistant",
				"content":null,
				"tool_calls":[{"id":"call-1","type":"function","function":{"name":"x","arguments":"[]"}}]
			}],"max_tokens":1}`,
			code:  ConversionCodeInvalidType,
			param: "messages",
		},
		{
			name: "duplicate tool argument field",
			body: `{"model":"m","messages":[{
				"role":"assistant",
				"content":null,
				"tool_calls":[{"id":"call-1","type":"function","function":{"name":"x","arguments":"{\"a\":1,\"a\":2}"}}]
			}],"max_tokens":1}`,
			code:  ConversionCodeInvalidRequest,
			param: "messages",
		},
		{
			name:  "missing token limit",
			body:  `{"model":"m","messages":[{"role":"user","content":"x"}]}`,
			code:  ConversionCodeMissingRequired,
			param: "max_completion_tokens",
		},
		{
			name:  "both token limits",
			body:  `{"model":"m","messages":[{"role":"user","content":"x"}],"max_tokens":1,"max_completion_tokens":1}`,
			code:  ConversionCodeUnsupportedValue,
			param: "max_completion_tokens",
		},
		{
			name:  "zero token limit",
			body:  `{"model":"m","messages":[{"role":"user","content":"x"}],"max_tokens":0}`,
			code:  ConversionCodeUnsupportedValue,
			param: "max_tokens",
		},
		{
			name:  "fractional token limit",
			body:  `{"model":"m","messages":[{"role":"user","content":"x"}],"max_tokens":1.5}`,
			code:  ConversionCodeInvalidType,
			param: "max_tokens",
		},
		{
			name:  "stream null",
			body:  minimalChatRequest(`,"stream":null`),
			code:  ConversionCodeInvalidType,
			param: "stream",
		},
		{
			name:  "options without stream",
			body:  minimalChatRequest(`,"stream_options":{"include_usage":true}`),
			code:  ConversionCodeUnsupportedValue,
			param: "stream_options",
		},
		{
			name:  "unknown stream option",
			body:  minimalChatRequest(`,"stream":true,"stream_options":{"future":true}`),
			code:  ConversionCodeUnknownField,
			param: "stream_options",
		},
		{
			name:  "include usage null",
			body:  minimalChatRequest(`,"stream":true,"stream_options":{"include_usage":null}`),
			code:  ConversionCodeInvalidType,
			param: "stream_options",
		},
		{
			name:  "temperature below range",
			body:  minimalChatRequest(`,"temperature":-0.1`),
			code:  ConversionCodeUnsupportedValue,
			param: "temperature",
		},
		{
			name:  "top p wrong type",
			body:  minimalChatRequest(`,"top_p":"one"`),
			code:  ConversionCodeInvalidType,
			param: "top_p",
		},
		{
			name:  "empty stop",
			body:  minimalChatRequest(`,"stop":""`),
			code:  ConversionCodeUnsupportedValue,
			param: "stop",
		},
		{
			name:  "empty stop array",
			body:  minimalChatRequest(`,"stop":[]`),
			code:  ConversionCodeUnsupportedValue,
			param: "stop",
		},
		{
			name:  "non-string stop",
			body:  minimalChatRequest(`,"stop":["x",null]`),
			code:  ConversionCodeUnsupportedValue,
			param: "stop",
		},
		{
			name:  "multiple choices",
			body:  minimalChatRequest(`,"n":2`),
			code:  ConversionCodeUnsupportedValue,
			param: "n",
		},
		{
			name:  "fractional choices",
			body:  minimalChatRequest(`,"n":1.5`),
			code:  ConversionCodeInvalidType,
			param: "n",
		},
		{
			name:  "tools wrong type",
			body:  minimalChatRequest(`,"tools":{}`),
			code:  ConversionCodeInvalidType,
			param: "tools",
		},
		{
			name: "non-function tool",
			body: minimalChatRequest(`,"tools":[
				{"type":"custom","function":{"name":"x","parameters":{}}}
			]`),
			code:  ConversionCodeUnsupportedValue,
			param: "tools",
		},
		{
			name: "duplicate tool names",
			body: minimalChatRequest(`,"tools":[
				{"type":"function","function":{"name":"x","parameters":{}}},
				{"type":"function","function":{"name":"x","parameters":{}}}
			]`),
			code:  ConversionCodeUnsupportedValue,
			param: "tools",
		},
		{
			name: "tool parameters not object",
			body: minimalChatRequest(`,"tools":[
				{"type":"function","function":{"name":"x","parameters":[]}}
			]`),
			code:  ConversionCodeInvalidType,
			param: "tools",
		},
		{
			name: "duplicate nested schema field",
			body: minimalChatRequest(`,"tools":[{
				"type":"function",
				"function":{
					"name":"x",
					"parameters":{"type":"object","properties":{"x":{"type":"string","type":"number"}}}
				}
			}]`),
			code:  ConversionCodeInvalidRequest,
			param: "tools",
		},
		{
			name: "strict tool",
			body: minimalChatRequest(`,"tools":[{
				"type":"function",
				"function":{"name":"x","parameters":{},"strict":true}
			}]`),
			code:  ConversionCodeUnsupportedValue,
			param: "tools",
		},
		{
			name:  "tool choice without tools",
			body:  minimalChatRequest(`,"tool_choice":"auto"`),
			code:  ConversionCodeUnsupportedValue,
			param: "tool_choice",
		},
		{
			name:  "unknown tool choice",
			body:  minimalChatRequest(validTool + `,"tool_choice":"sometimes"`),
			code:  ConversionCodeUnsupportedValue,
			param: "tool_choice",
		},
		{
			name: "named tool choice missing tool",
			body: minimalChatRequest(validTool +
				`,"tool_choice":{"type":"function","function":{"name":"other"}}`),
			code:  ConversionCodeUnsupportedValue,
			param: "tool_choice",
		},
		{
			name:  "parallel calls without tools",
			body:  minimalChatRequest(`,"parallel_tool_calls":false`),
			code:  ConversionCodeUnsupportedValue,
			param: "parallel_tool_calls",
		},
		{
			name:  "parallel calls null",
			body:  minimalChatRequest(validTool + `,"parallel_tool_calls":null`),
			code:  ConversionCodeInvalidType,
			param: "parallel_tool_calls",
		},
		{
			name:  "non-empty metadata",
			body:  minimalChatRequest(`,"metadata":{"tenant":"private"}`),
			code:  ConversionCodeUnsupportedValue,
			param: "metadata",
		},
		{
			name:  "metadata wrong type",
			body:  minimalChatRequest(`,"metadata":[]`),
			code:  ConversionCodeInvalidType,
			param: "metadata",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			// 1. 每个非法请求必须返回可 errors.As 的稳定 ConversionError。
			_, err := ParseChatCompletionRequest([]byte(testCase.body))
			requireConversionError(t, err, testCase.code, testCase.param)
		})
	}
}

// TestParseChatCompletionRequestRejectsUnsupportedFields 验证所有设计稿明确排除的顶层语义。
func TestParseChatCompletionRequestRejectsUnsupportedFields(t *testing.T) {
	// unsupportedFields 使用最小合法值覆盖每个固定不支持字段。
	unsupportedFields := map[string]string{
		"logprobs":           "false",
		"top_logprobs":       "0",
		"audio":              `{}`,
		"modalities":         `["text"]`,
		"response_format":    `{"type":"json_object"}`,
		"prediction":         `{}`,
		"web_search_options": `{}`,
		"service_tier":       `"default"`,
	}
	// fieldNames 稳定排序，便于测试输出顺序固定。
	fieldNames := make([]string, 0, len(unsupportedFields))
	for fieldName := range unsupportedFields {
		fieldNames = append(fieldNames, fieldName)
	}
	sortStrings(fieldNames)

	for _, fieldName := range fieldNames {
		t.Run(fieldName, func(t *testing.T) {
			// 1. 已知不支持字段必须保留固定 Param，但不得包含字段值。
			extra := `,"` + fieldName + `":` + unsupportedFields[fieldName]
			_, err := ParseChatCompletionRequest([]byte(minimalChatRequest(extra)))
			requireConversionError(t, err, ConversionCodeUnsupportedValue, fieldName)
		})
	}
}

// TestParseChatCompletionRequestDoesNotReflectUnknownInput 验证错误不会泄露未知字段或工具参数。
func TestParseChatCompletionRequestDoesNotReflectUnknownInput(t *testing.T) {
	// canary 同时作为未知字段名和值，方便检测任意反射。
	const canary = "private-canary-7f68"
	body := minimalChatRequest(`,"` + canary + `":"` + canary + `"`)

	// 1. 解析错误只包含固定码、空参数和固定说明。
	_, err := ParseChatCompletionRequest([]byte(body))
	conversionErr := requireConversionError(t, err, ConversionCodeUnknownField, "")
	if strings.Contains(conversionErr.Error(), canary) ||
		strings.Contains(conversionErr.Param, canary) ||
		strings.Contains(conversionErr.Message, canary) {
		t.Fatalf("ConversionError leaked canary: %+v", conversionErr)
	}
}

// TestConversionErrorNilReceiver 验证 nil 错误接收者仍返回稳定文本。
func TestConversionErrorNilReceiver(t *testing.T) {
	// conversionErr 模拟错误报告边界意外收到的 nil 指针。
	var conversionErr *ConversionError
	if conversionErr.Error() != "request conversion failed" {
		t.Fatalf("nil ConversionError.Error() = %q", conversionErr.Error())
	}
}

// minimalChatRequest 构造表驱动测试共用的最小合法请求。
func minimalChatRequest(extra string) string {
	// 1. extra 仅由测试中的固定字符串组成，并在结束大括号前追加。
	return `{"model":"model-test","messages":[{"role":"user","content":"hello"}],"max_tokens":8` +
		extra +
		`}`
}

// requireConversionError 断言错误类型、机器码和安全参数名。
func requireConversionError(
	t *testing.T,
	err error,
	code ConversionErrorCode,
	param string,
) *ConversionError {
	// 1. 让失败位置归属于调用测试，而不是辅助函数。
	t.Helper()
	if err == nil {
		t.Fatal("expected conversion error, got nil")
	}
	// 2. errors.As 是未来路由层识别转换错误的正式方式。
	var conversionErr *ConversionError
	if !errors.As(err, &conversionErr) {
		t.Fatalf("error type = %T, value = %v", err, err)
	}
	if conversionErr.Code != code || conversionErr.Param != param {
		t.Fatalf(
			"ConversionError = {Code:%q Param:%q Message:%q}, want code %q param %q",
			conversionErr.Code,
			conversionErr.Param,
			conversionErr.Message,
			code,
			param,
		)
	}
	if conversionErr.Message == "" {
		t.Fatal("ConversionError.Message is empty")
	}
	return conversionErr
}

// sortStrings 使用稳定字典序排列测试字段名。
func sortStrings(values []string) {
	// 1. 测试避免额外公开生产辅助函数，直接使用简单插入排序。
	for index := 1; index < len(values); index++ {
		for current := index; current > 0 && values[current] < values[current-1]; current-- {
			values[current], values[current-1] = values[current-1], values[current]
		}
	}
}
