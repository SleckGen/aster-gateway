package gemini

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"aster-gateway/internal/modelapi"
)

// TestConvertChatRequestBuildsGenerateContent 验证完整请求的角色、函数和配置映射。
func TestConvertChatRequestBuildsGenerateContent(t *testing.T) {
	// signature 是必须原位回传到函数调用 Part 的真实签名。
	signature := "signed-thought"
	request := modelapi.ChatRequest{
		Model:     "gemini-3-pro-preview",
		MaxTokens: 1024,
		Stream:    true,
		Messages: []modelapi.Message{
			{
				Role: modelapi.RoleSystem,
				Content: []modelapi.ContentPart{{
					Kind: modelapi.ContentPartText,
					Text: "system",
				}},
			},
			{
				Role: modelapi.RoleDeveloper,
				Content: []modelapi.ContentPart{{
					Kind: modelapi.ContentPartText,
					Text: "developer",
				}},
			},
			{
				Role: modelapi.RoleUser,
				Content: []modelapi.ContentPart{{
					Kind: modelapi.ContentPartText,
					Text: "weather",
				}},
			},
			{
				Role: modelapi.RoleAssistant,
				ToolCalls: []modelapi.ToolCall{{
					ID:               "call-1",
					Name:             "weather.lookup",
					Arguments:        json.RawMessage(`{"city":"杭州"}`),
					ThoughtSignature: signature,
				}},
			},
			{
				Role:       modelapi.RoleTool,
				ToolCallID: "call-1",
				Content: []modelapi.ContentPart{{
					Kind: modelapi.ContentPartText,
					Text: "sunny",
				}},
			},
			{
				Role: modelapi.RoleUser,
				Content: []modelapi.ContentPart{{
					Kind: modelapi.ContentPartText,
					Text: "summarize",
				}},
			},
		},
		StopSequences: []string{"END"},
		Tools: []modelapi.Tool{{
			Name:        "weather.lookup",
			Description: "lookup weather",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		}},
		ToolChoice: modelapi.ToolChoice{
			Kind: modelapi.ToolChoiceNamed,
			Name: "weather.lookup",
		},
	}

	// 1. 转换结果应提升系统指令并保留完整三轮对话。
	converted, err := ConvertChatRequest(request)
	if err != nil {
		t.Fatalf("ConvertChatRequest() error = %v", err)
	}
	if converted.Model != request.Model ||
		!converted.Stream ||
		converted.IncludeUsage ||
		converted.SystemInstruction == nil ||
		len(converted.SystemInstruction.Parts) != 2 ||
		len(converted.Contents) != 3 {
		t.Fatalf("converted request = %+v", converted)
	}
	if converted.Contents[0].Role != "user" ||
		converted.Contents[1].Role != "model" ||
		converted.Contents[2].Role != "user" {
		t.Fatalf("roles = %+v", converted.Contents)
	}

	// 2. 真实签名仍属于原函数调用，结果先于紧随的普通用户文本。
	functionPart := converted.Contents[1].Parts[0]
	if functionPart.FunctionCall == nil ||
		functionPart.ThoughtSignature != signature {
		t.Fatalf("function part = %+v", functionPart)
	}
	resultParts := converted.Contents[2].Parts
	if len(resultParts) != 2 ||
		resultParts[0].FunctionResponse == nil ||
		resultParts[1].Text == nil ||
		*resultParts[1].Text != "summarize" {
		t.Fatalf("result parts = %+v", resultParts)
	}
	if string(resultParts[0].FunctionResponse.Response) != `{"result":"sunny"}` {
		t.Fatalf("function response = %s", resultParts[0].FunctionResponse.Response)
	}

	// 3. 生成参数、函数声明和指定选择策略使用 Gemini 原生字段。
	if converted.GenerationConfig == nil ||
		converted.GenerationConfig.MaxOutputTokens != 1024 ||
		len(converted.GenerationConfig.StopSequences) != 1 ||
		len(converted.Tools) != 1 ||
		converted.ToolConfig == nil ||
		converted.ToolConfig.FunctionCallingConfig.Mode != "ANY" ||
		len(converted.ToolConfig.FunctionCallingConfig.AllowedFunctionNames) != 1 {
		t.Fatalf("config = %+v, tools = %+v", converted.ToolConfig, converted.Tools)
	}

	// 4. 仅客户端使用的模型、流式和用量标志不得进入请求正文。
	encoded, err := json.Marshal(converted)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	var topLevel map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &topLevel); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if topLevel["model"] != nil ||
		topLevel["stream"] != nil ||
		topLevel["includeUsage"] != nil {
		t.Fatalf("body leaked local metadata: %s", encoded)
	}
}

// TestConvertChatRequestMergesAdjacentRoles 验证相邻普通同角色消息稳定合并。
func TestConvertChatRequestMergesAdjacentRoles(t *testing.T) {
	// request 交替包含可合并与不可合并的角色边界。
	request := modelapi.ChatRequest{
		Model:     "gemini-3-flash",
		MaxTokens: 32,
		Messages: []modelapi.Message{
			textMessage(modelapi.RoleUser, "u1"),
			textMessage(modelapi.RoleUser, "u2"),
			textMessage(modelapi.RoleAssistant, "a1"),
			textMessage(modelapi.RoleAssistant, "a2"),
			textMessage(modelapi.RoleUser, "u3"),
		},
		ToolChoice: modelapi.ToolChoice{Kind: modelapi.ToolChoiceNone},
	}

	// 1. 两组相邻同角色消息分别合并，最终仍是 user 轮次。
	converted, err := ConvertChatRequest(request)
	if err != nil {
		t.Fatalf("ConvertChatRequest() error = %v", err)
	}
	if len(converted.Contents) != 3 ||
		len(converted.Contents[0].Parts) != 2 ||
		len(converted.Contents[1].Parts) != 2 {
		t.Fatalf("contents = %+v", converted.Contents)
	}
}

// TestConvertChatRequestHandlesThoughtSignatureBoundaries 验证并行调用签名不复制或错位。
func TestConvertChatRequestHandlesThoughtSignatureBoundaries(t *testing.T) {
	// buildRequest 创建两个并行调用及其完整结果。
	buildRequest := func(firstSignature string, secondSignature string) modelapi.ChatRequest {
		return modelapi.ChatRequest{
			Model:     "gemini-3-pro",
			MaxTokens: 32,
			Messages: []modelapi.Message{
				textMessage(modelapi.RoleUser, "run"),
				{
					Role: modelapi.RoleAssistant,
					ToolCalls: []modelapi.ToolCall{
						{
							ID:               "call-1",
							Name:             "first",
							Arguments:        json.RawMessage(`{}`),
							ThoughtSignature: firstSignature,
						},
						{
							ID:               "call-2",
							Name:             "second",
							Arguments:        json.RawMessage(`{}`),
							ThoughtSignature: secondSignature,
						},
					},
				},
				toolResultMessage("call-1", "one"),
				toolResultMessage("call-2", "two"),
			},
			ToolChoice: modelapi.ToolChoice{Kind: modelapi.ToolChoiceNone},
		}
	}

	// 1. 全部缺失时只给第一调用兼容常量。
	converted, err := ConvertChatRequest(buildRequest("", ""))
	if err != nil {
		t.Fatalf("missing signatures error = %v", err)
	}
	parts := converted.Contents[1].Parts
	if parts[0].ThoughtSignature != thoughtSignatureCompatibility ||
		parts[1].ThoughtSignature != "" {
		t.Fatalf("compatibility signatures = %+v", parts)
	}

	// 2. 第一调用真实签名不会复制到第二调用。
	converted, err = ConvertChatRequest(buildRequest("real", ""))
	if err != nil {
		t.Fatalf("real signature error = %v", err)
	}
	parts = converted.Contents[1].Parts
	if parts[0].ThoughtSignature != "real" ||
		parts[1].ThoughtSignature != "" {
		t.Fatalf("real signatures = %+v", parts)
	}

	// 3. 真实签名只出现在后续调用属于错位历史，必须拒绝。
	_, err = ConvertChatRequest(buildRequest("", "misplaced"))
	assertConversionError(t, err, modelapi.ConversionCodeUnsupportedValue, "messages")
}

// TestConvertChatRequestMapsToolChoices 验证四种函数选择策略。
func TestConvertChatRequestMapsToolChoices(t *testing.T) {
	// cases 保存规范化策略与期望 Gemini 模式。
	cases := []struct {
		// name 是子场景名称。
		name string
		// choice 是待转换策略。
		choice modelapi.ToolChoice
		// mode 是期望上游模式。
		mode string
		// named 表示应输出名称白名单。
		named bool
	}{
		{name: "auto", choice: modelapi.ToolChoice{Kind: modelapi.ToolChoiceAuto}, mode: "AUTO"},
		{name: "required", choice: modelapi.ToolChoice{Kind: modelapi.ToolChoiceRequired}, mode: "ANY"},
		{name: "none", choice: modelapi.ToolChoice{Kind: modelapi.ToolChoiceNone}, mode: "NONE"},
		{
			name:   "named",
			choice: modelapi.ToolChoice{Kind: modelapi.ToolChoiceNamed, Name: "lookup"},
			mode:   "ANY",
			named:  true,
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			request := minimalChatRequest()
			request.Tools = []modelapi.Tool{{
				Name:        "lookup",
				Description: "lookup value",
				InputSchema: json.RawMessage(`{"type":"object"}`),
			}}
			request.ToolChoice = test.choice

			// 1. 每种策略映射到唯一 Gemini 模式。
			converted, err := ConvertChatRequest(request)
			if err != nil {
				t.Fatalf("ConvertChatRequest() error = %v", err)
			}
			config := converted.ToolConfig.FunctionCallingConfig
			if config.Mode != test.mode ||
				(len(config.AllowedFunctionNames) == 1) != test.named {
				t.Fatalf("config = %+v", config)
			}
		})
	}
}

// TestConvertChatRequestConvertsGeminiImages 验证内联图片白名单与远程来源拒绝。
func TestConvertChatRequestConvertsGeminiImages(t *testing.T) {
	// 1. HEIC 图片与非空文本可以形成合法最终用户轮次。
	request := minimalChatRequest()
	request.Messages[0].Content = []modelapi.ContentPart{
		{Kind: modelapi.ContentPartText, Text: "describe"},
		{
			Kind: modelapi.ContentPartImage,
			Image: modelapi.ImageSource{
				Kind:      modelapi.ImageSourceBase64,
				MediaType: "image/heic",
				Data:      base64.StdEncoding.EncodeToString([]byte("image")),
			},
		},
	}
	converted, err := ConvertChatRequest(request)
	if err != nil {
		t.Fatalf("HEIC error = %v", err)
	}
	if converted.Contents[0].Parts[1].InlineData == nil ||
		converted.Contents[0].Parts[1].InlineData.MIMEType != "image/heic" {
		t.Fatalf("image part = %+v", converted.Contents[0].Parts[1])
	}

	// 2. GIF 与远程 URL 都必须在本地拒绝。
	for _, image := range []modelapi.ImageSource{
		{
			Kind:      modelapi.ImageSourceBase64,
			MediaType: "image/gif",
			Data:      base64.StdEncoding.EncodeToString([]byte("gif")),
		},
		{
			Kind: modelapi.ImageSourceURL,
			URL:  "https://example.com/private.png",
		},
	} {
		request := minimalChatRequest()
		request.Messages[0].Content = append(
			request.Messages[0].Content,
			modelapi.ContentPart{Kind: modelapi.ContentPartImage, Image: image},
		)
		_, err := ConvertChatRequest(request)
		assertConversionError(
			t,
			err,
			modelapi.ConversionCodeUnsupportedValue,
			"messages",
		)
	}
}

// TestConvertChatRequestRejectsUnsupportedBoundaries 验证恶意或不可无损转换的手工对象。
func TestConvertChatRequestRejectsUnsupportedBoundaries(t *testing.T) {
	// falseValue 用于构造 Gemini 没有等价语义的并行禁用开关。
	falseValue := false
	// temperatureValue 用于确认显式采样值不会被静默丢弃。
	temperatureValue := 0.5
	cases := []struct {
		// name 是子场景名称。
		name string
		// mutate 只修改最小合法请求的目标边界。
		mutate func(*modelapi.ChatRequest)
		// param 是期望固定错误字段。
		param string
	}{
		{
			name: "path model",
			mutate: func(request *modelapi.ChatRequest) {
				request.Model = "models/gemini-3"
			},
			param: "model",
		},
		{
			name: "temperature",
			mutate: func(request *modelapi.ChatRequest) {
				request.Temperature = &temperatureValue
			},
			param: "temperature",
		},
		{
			name: "parallel false",
			mutate: func(request *modelapi.ChatRequest) {
				request.Tools = []modelapi.Tool{{
					Name:        "lookup",
					InputSchema: json.RawMessage(`{}`),
				}}
				request.ToolChoice = modelapi.ToolChoice{Kind: modelapi.ToolChoiceAuto}
				request.ParallelToolCalls = &falseValue
			},
			param: "parallel_tool_calls",
		},
		{
			name: "assistant prefill",
			mutate: func(request *modelapi.ChatRequest) {
				request.Messages = append(
					request.Messages,
					textMessage(modelapi.RoleAssistant, "prefix"),
				)
			},
			param: "messages",
		},
		{
			name: "image only final",
			mutate: func(request *modelapi.ChatRequest) {
				request.Messages[0].Content = []modelapi.ContentPart{{
					Kind: modelapi.ContentPartImage,
					Image: modelapi.ImageSource{
						Kind:      modelapi.ImageSourceBase64,
						MediaType: "image/png",
						Data:      "aQ==",
					},
				}}
			},
			param: "messages",
		},
		{
			name: "usage without stream",
			mutate: func(request *modelapi.ChatRequest) {
				request.IncludeUsage = true
			},
			param: "stream_options",
		},
		{
			name: "user residual tool calls",
			mutate: func(request *modelapi.ChatRequest) {
				request.Messages[0].ToolCalls = []modelapi.ToolCall{{
					ID:        "call",
					Name:      "lookup",
					Arguments: json.RawMessage(`{}`),
				}}
			},
			param: "messages",
		},
		{
			name: "invalid function name",
			mutate: func(request *modelapi.ChatRequest) {
				request.Tools = []modelapi.Tool{{
					Name:        "bad/name",
					InputSchema: json.RawMessage(`{}`),
				}}
				request.ToolChoice = modelapi.ToolChoice{Kind: modelapi.ToolChoiceAuto}
			},
			param: "tools",
		},
		{
			name: "missing description",
			mutate: func(request *modelapi.ChatRequest) {
				request.Tools = []modelapi.Tool{{
					Name:        "lookup",
					Description: " ",
					InputSchema: json.RawMessage(`{"type":"object"}`),
				}}
				request.ToolChoice = modelapi.ToolChoice{Kind: modelapi.ToolChoiceAuto}
			},
			param: "tools",
		},
		{
			name: "schema missing type",
			mutate: func(request *modelapi.ChatRequest) {
				request.Tools = []modelapi.Tool{{
					Name:        "lookup",
					Description: "lookup",
					InputSchema: json.RawMessage(`{"properties":{}}`),
				}}
				request.ToolChoice = modelapi.ToolChoice{Kind: modelapi.ToolChoiceAuto}
			},
			param: "tools",
		},
		{
			name: "schema non-object",
			mutate: func(request *modelapi.ChatRequest) {
				request.Tools = []modelapi.Tool{{
					Name:        "lookup",
					Description: "lookup",
					InputSchema: json.RawMessage(`{"type":"string"}`),
				}}
				request.ToolChoice = modelapi.ToolChoice{Kind: modelapi.ToolChoiceAuto}
			},
			param: "tools",
		},
		{
			name: "schema type array",
			mutate: func(request *modelapi.ChatRequest) {
				request.Tools = []modelapi.Tool{{
					Name:        "lookup",
					Description: "lookup",
					InputSchema: json.RawMessage(`{"type":["object","null"]}`),
				}}
				request.ToolChoice = modelapi.ToolChoice{Kind: modelapi.ToolChoiceAuto}
			},
			param: "tools",
		},
		{
			name: "too many stop sequences",
			mutate: func(request *modelapi.ChatRequest) {
				request.StopSequences = []string{"1", "2", "3", "4", "5", "6"}
			},
			param: "stop",
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			request := minimalChatRequest()
			test.mutate(&request)

			// 1. 每个边界返回稳定且不反射输入的转换错误。
			_, err := ConvertChatRequest(request)
			assertConversionError(
				t,
				err,
				modelapi.ConversionCodeUnsupportedValue,
				test.param,
			)
		})
	}
}

// TestConvertInlineImageAcceptsExactDecodedLimit 验证 base64 padding 不误伤精确上限。
func TestConvertInlineImageAcceptsExactDecodedLimit(t *testing.T) {
	// exactData 表示恰好 16 MiB 零字节，末尾双 padding 必须从 DecodedLen 扣除。
	exactData := strings.Repeat("AAAA", maxInlineImageBytes/3) + "AA=="
	size, valid := exactBase64DecodedSize(exactData)
	if !valid || size != maxInlineImageBytes {
		t.Fatalf("exact decoded size = %d, valid = %v", size, valid)
	}
	_, decodedBytes, err := convertInlineImage(
		modelapi.ImageSource{
			Kind:      modelapi.ImageSourceBase64,
			MediaType: "image/png",
			Data:      exactData,
		},
		maxInlineImageBytes,
	)
	if err != nil || decodedBytes != maxInlineImageBytes {
		t.Fatalf("exact image bytes = %d, error = %v", decodedBytes, err)
	}

	// 1. 超出一个字节的规范输入应在 DecodeString 分配前由精确长度拒绝。
	overLimitData := strings.Repeat("AAAA", (maxInlineImageBytes+1)/3) + "AAA="
	size, valid = exactBase64DecodedSize(overLimitData)
	if !valid || size != maxInlineImageBytes+1 {
		t.Fatalf("over-limit decoded size = %d, valid = %v", size, valid)
	}
	_, _, err = convertInlineImage(
		modelapi.ImageSource{
			Kind:      modelapi.ImageSourceBase64,
			MediaType: "image/png",
			Data:      overLimitData,
		},
		maxInlineImageBytes,
	)
	assertConversionError(
		t,
		err,
		modelapi.ConversionCodeUnsupportedValue,
		"messages",
	)
}

// TestConvertChatRequestRejectsFunctionResponseFollowedByImageOnly 验证工具闭环例外不掩盖普通末轮约束。
func TestConvertChatRequestRejectsFunctionResponseFollowedByImageOnly(t *testing.T) {
	// request 在工具结果之后追加仅图片的普通 user 内容。
	request := modelapi.ChatRequest{
		Model:     "gemini-3-pro",
		MaxTokens: 16,
		Messages: []modelapi.Message{
			textMessage(modelapi.RoleUser, "run"),
			{
				Role: modelapi.RoleAssistant,
				ToolCalls: []modelapi.ToolCall{{
					ID:        "call-1",
					Name:      "lookup",
					Arguments: json.RawMessage(`{}`),
				}},
			},
			toolResultMessage("call-1", "ok"),
			{
				Role: modelapi.RoleUser,
				Content: []modelapi.ContentPart{{
					Kind: modelapi.ContentPartImage,
					Image: modelapi.ImageSource{
						Kind:      modelapi.ImageSourceBase64,
						MediaType: "image/png",
						Data:      "aQ==",
					},
				}},
			},
		},
		ToolChoice: modelapi.ToolChoice{Kind: modelapi.ToolChoiceNone},
	}

	// 1. 合并后的轮次含普通 Part，因此仍必须含非空文本。
	_, err := ConvertChatRequest(request)
	assertConversionError(
		t,
		err,
		modelapi.ConversionCodeUnsupportedValue,
		"messages",
	)
}

// minimalChatRequest 返回一个可以直接转换的最小请求。
func minimalChatRequest() modelapi.ChatRequest {
	// 1. 最终用户文本满足 Gemini 末轮约束。
	return modelapi.ChatRequest{
		Model:       "gemini-3-flash",
		MaxTokens:   16,
		Messages:    []modelapi.Message{textMessage(modelapi.RoleUser, "hello")},
		ToolChoice:  modelapi.ToolChoice{Kind: modelapi.ToolChoiceNone},
		Temperature: nil,
		TopP:        nil,
	}
}

// textMessage 创建一条单文本规范化消息。
func textMessage(role modelapi.MessageRole, text string) modelapi.Message {
	// 1. 测试辅助对象只设置目标角色允许的字段。
	return modelapi.Message{
		Role: role,
		Content: []modelapi.ContentPart{{
			Kind: modelapi.ContentPartText,
			Text: text,
		}},
	}
}

// toolResultMessage 创建一条单文本工具结果消息。
func toolResultMessage(id string, text string) modelapi.Message {
	// 1. 测试辅助对象保持工具 ID 与文本原值。
	return modelapi.Message{
		Role:       modelapi.RoleTool,
		ToolCallID: id,
		Content: []modelapi.ContentPart{{
			Kind: modelapi.ContentPartText,
			Text: text,
		}},
	}
}

// assertConversionError 检查固定转换错误类型、代码与参数。
func assertConversionError(
	t *testing.T,
	err error,
	code modelapi.ConversionErrorCode,
	param string,
) {
	// 1. 调用方行号可以直接定位失败场景。
	t.Helper()
	var conversionErr *modelapi.ConversionError
	if !errors.As(err, &conversionErr) ||
		conversionErr.Code != code ||
		conversionErr.Param != param {
		t.Fatalf("error = %#v, want code %q param %q", err, code, param)
	}
}
