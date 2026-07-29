package gemini

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// TestConvertGenerateContentResponseMapsTextToolsAndUsage 验证文本、函数、签名和用量映射。
func TestConvertGenerateContentResponseMapsTextToolsAndUsage(t *testing.T) {
	// payload 同时包含隐藏 thought、公开文本与带真实签名的函数调用。
	payload := []byte(`{
		"responseId":"response-1",
		"modelVersion":"gemini-3-pro",
		"candidates":[{
			"index":0,
			"content":{"role":"model","parts":[
				{"text":"private","thought":true,"thoughtSignature":"text-signature"},
				{"text":"hello "},
				{"functionCall":{"id":"call-1","name":"weather.lookup","args":{"city":"杭州"}},"thoughtSignature":"tool-signature"}
			]},
			"finishReason":"STOP"
		}],
		"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2,"totalTokenCount":8}
	}`)

	// 1. 使用固定时钟转换，便于逐字段验证结果。
	converted, err := ConvertGenerateContentResponse(
		payload,
		"gemini-3-pro",
		func() time.Time { return time.Unix(1234, 0) },
	)
	if err != nil {
		t.Fatalf("ConvertGenerateContentResponse() error = %v", err)
	}
	var output struct {
		// ID 是转换后的响应标识。
		ID string `json:"id"`
		// Created 是固定 Unix 秒数。
		Created int64 `json:"created"`
		// Model 是实际模型版本。
		Model string `json:"model"`
		// Choices 保存唯一候选。
		Choices []struct {
			// FinishReason 是映射后的停止原因。
			FinishReason string `json:"finish_reason"`
			// Message 保存 assistant 文本和工具调用。
			Message struct {
				// Content 是公开文本。
				Content *string `json:"content"`
				// ToolCalls 保存函数调用。
				ToolCalls []openAIToolCall `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		// Usage 保存转换后的令牌数。
		Usage openAIUsage `json:"usage"`
	}
	if err := json.Unmarshal(converted, &output); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if output.ID != "response-1" ||
		output.Created != 1234 ||
		output.Model != "gemini-3-pro" ||
		len(output.Choices) != 1 ||
		output.Choices[0].FinishReason != "tool_calls" ||
		output.Choices[0].Message.Content == nil ||
		*output.Choices[0].Message.Content != "hello " {
		t.Fatalf("output = %+v", output)
	}
	call := output.Choices[0].Message.ToolCalls[0]
	if call.ID != "call-1" ||
		call.Function.Name != "weather.lookup" ||
		call.Function.Arguments != `{"city":"杭州"}` ||
		call.ExtraContent == nil ||
		call.ExtraContent.Google.ThoughtSignature != "tool-signature" {
		t.Fatalf("tool call = %+v", call)
	}
	if output.Usage.PromptTokens != 5 ||
		output.Usage.CompletionTokens != 2 ||
		output.Usage.TotalTokens != 8 {
		t.Fatalf("usage = %+v", output.Usage)
	}
	if strings.Contains(string(converted), "private") ||
		strings.Contains(string(converted), "text-signature") {
		t.Fatalf("thought content leaked: %s", converted)
	}
}

// TestConvertGenerateContentResponseGeneratesStableFunctionID 验证缺失上游 ID 时生成稳定本地标识。
func TestConvertGenerateContentResponseGeneratesStableFunctionID(t *testing.T) {
	// payload 省略 functionCall.id，但保留形成稳定摘要所需的 responseId。
	payload := []byte(`{
		"responseId":"stable-response",
		"modelVersion":"gemini-3-flash",
		"candidates":[{
			"index":0,
			"content":{"role":"model","parts":[
				{"functionCall":{"name":"lookup"}}
			]},
			"finishReason":"STOP"
		}]
	}`)

	// 1. 相同响应重复转换必须得到完全相同且不含请求正文的 ID。
	first, err := ConvertGenerateContentResponse(payload, "gemini-3-flash", fixedTime)
	if err != nil {
		t.Fatalf("first conversion error = %v", err)
	}
	second, err := ConvertGenerateContentResponse(payload, "gemini-3-flash", fixedTime)
	if err != nil {
		t.Fatalf("second conversion error = %v", err)
	}
	var firstOutput openAICompletion
	var secondOutput openAICompletion
	if json.Unmarshal(first, &firstOutput) != nil ||
		json.Unmarshal(second, &secondOutput) != nil {
		t.Fatal("converted response could not be decoded")
	}
	firstID := firstOutput.Choices[0].Message.ToolCalls[0].ID
	secondID := secondOutput.Choices[0].Message.ToolCalls[0].ID
	if firstID != secondID ||
		!strings.HasPrefix(firstID, "call_") ||
		strings.Contains(firstID, "lookup") {
		t.Fatalf("generated IDs = %q, %q", firstID, secondID)
	}
	if firstOutput.Choices[0].Message.ToolCalls[0].Function.Arguments != `{}` {
		t.Fatalf(
			"optional arguments = %q",
			firstOutput.Choices[0].Message.ToolCalls[0].Function.Arguments,
		)
	}
}

// TestConvertGenerateContentResponseMapsAllSupportedFinishReasons 验证当前可映射终止枚举。
func TestConvertGenerateContentResponseMapsAllSupportedFinishReasons(t *testing.T) {
	// reasons 覆盖设计中完整可映射集合，并且全部使用 finish-only 候选。
	reasons := map[string]string{
		"STOP":                     "stop",
		"MAX_TOKENS":               "length",
		"SAFETY":                   "content_filter",
		"RECITATION":               "content_filter",
		"LANGUAGE":                 "content_filter",
		"BLOCKLIST":                "content_filter",
		"PROHIBITED_CONTENT":       "content_filter",
		"SPII":                     "content_filter",
		"IMAGE_SAFETY":             "content_filter",
		"IMAGE_PROHIBITED_CONTENT": "content_filter",
		"IMAGE_RECITATION":         "content_filter",
		"ESCALATION":               "content_filter",
	}
	for reason, expected := range reasons {
		t.Run(reason, func(t *testing.T) {
			payload := []byte(`{
				"responseId":"response",
				"modelVersion":"gemini-3",
				"candidates":[{"index":0,"finishReason":"` + reason + `"}]
			}`)

			// 1. 合法终态无需 content，也必须生成空 assistant 候选。
			converted, err := ConvertGenerateContentResponse(
				payload,
				"gemini-3",
				fixedTime,
			)
			if err != nil {
				t.Fatalf("conversion error = %v", err)
			}
			var output openAICompletion
			if err := json.Unmarshal(converted, &output); err != nil {
				t.Fatalf("json.Unmarshal() error = %v", err)
			}
			if output.Choices[0].FinishReason != expected ||
				output.Choices[0].Message.Role != "assistant" ||
				output.Choices[0].Message.Content != nil {
				t.Fatalf("choice = %+v", output.Choices[0])
			}
		})
	}
}

// TestConvertGenerateContentResponseRejectsUnmappableFinishReasons 验证已知异常枚举与未来值失败。
func TestConvertGenerateContentResponseRejectsUnmappableFinishReasons(t *testing.T) {
	// reasons 是不能伪装为正常或过滤终止的官方及未来枚举。
	reasons := []string{
		"FINISH_REASON_UNSPECIFIED",
		"OTHER",
		"MALFORMED_FUNCTION_CALL",
		"UNEXPECTED_TOOL_CALL",
		"TOO_MANY_TOOL_CALLS",
		"MISSING_THOUGHT_SIGNATURE",
		"MALFORMED_RESPONSE",
		"NO_IMAGE",
		"IMAGE_OTHER",
		"FUTURE_REASON",
		"",
	}
	for _, reason := range reasons {
		t.Run(reason, func(t *testing.T) {
			payload := []byte(`{
				"responseId":"response",
				"modelVersion":"gemini-3",
				"candidates":[{"index":0,"finishReason":"` + reason + `"}]
			}`)

			// 1. 所有不可映射值都返回稳定 invalid_response。
			_, err := ConvertGenerateContentResponse(
				payload,
				"gemini-3",
				fixedTime,
			)
			if !errors.Is(err, ErrInvalidResponse) {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

// TestConvertGenerateContentResponseHandlesPromptBlockAndOptionalUsage 验证无候选 prompt block 与缺失候选用量。
func TestConvertGenerateContentResponseHandlesPromptBlockAndOptionalUsage(t *testing.T) {
	// payload 模拟 Google 真实 prompt block：没有 candidatesTokenCount 和 candidates。
	payload := []byte(`{
		"responseId":"blocked-response",
		"modelVersion":"gemini-2.5-flash",
		"promptFeedback":{"blockReason":"OTHER"},
		"usageMetadata":{"promptTokenCount":1701,"totalTokenCount":1701}
	}`)

	// 1. 输出为空 assistant、content_filter，候选令牌按 protobuf 零值处理。
	converted, err := ConvertGenerateContentResponse(
		payload,
		"gemini-2.5-flash",
		fixedTime,
	)
	if err != nil {
		t.Fatalf("conversion error = %v", err)
	}
	var output openAICompletion
	if err := json.Unmarshal(converted, &output); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if output.Choices[0].FinishReason != "content_filter" ||
		output.Usage == nil ||
		output.Usage.CompletionTokens != 0 ||
		output.Usage.TotalTokens != 1701 {
		t.Fatalf("output = %+v", output)
	}

	// 2. 完全缺失 usageMetadata 时公共响应省略 usage。
	withoutUsage := []byte(`{
		"responseId":"response",
		"modelVersion":"gemini-3",
		"candidates":[{"index":0,"finishReason":"STOP"}]
	}`)
	converted, err = ConvertGenerateContentResponse(
		withoutUsage,
		"gemini-3",
		fixedTime,
	)
	if err != nil {
		t.Fatalf("without usage error = %v", err)
	}
	if strings.Contains(string(converted), `"usage"`) {
		t.Fatalf("usage should be omitted: %s", converted)
	}
}

// TestConvertGenerateContentResponseRejectsInvalidShapes 验证候选、Part、用量和身份边界。
func TestConvertGenerateContentResponseRejectsInvalidShapes(t *testing.T) {
	// payloads 每项只破坏一个协议约束。
	payloads := map[string]string{
		"multiple candidates": `{
			"responseId":"r","modelVersion":"gemini-3",
			"candidates":[{"index":0,"finishReason":"STOP"},{"index":1,"finishReason":"STOP"}]
		}`,
		"nonzero index": `{
			"responseId":"r","modelVersion":"gemini-3",
			"candidates":[{"index":1,"finishReason":"STOP"}]
		}`,
		"wrong role": `{
			"responseId":"r","modelVersion":"gemini-3",
			"candidates":[{"content":{"role":"user","parts":[]},"finishReason":"STOP"}]
		}`,
		"unknown part": `{
			"responseId":"r","modelVersion":"gemini-3",
			"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"x","data":"x"}}]},"finishReason":"STOP"}]
		}`,
		"duplicate argument": `{
			"responseId":"r","modelVersion":"gemini-3",
			"candidates":[{"content":{"role":"model","parts":[
				{"functionCall":{"name":"lookup","args":{"x":1,"x":2}}}
			]},"finishReason":"STOP"}]
		}`,
		"unknown function field": `{
			"responseId":"r","modelVersion":"gemini-3",
			"candidates":[{"content":{"role":"model","parts":[
				{"functionCall":{"name":"lookup","args":{},"future":true}}
			]},"finishReason":"STOP"}]
		}`,
		"null function arguments": `{
			"responseId":"r","modelVersion":"gemini-3",
			"candidates":[{"content":{"role":"model","parts":[
				{"functionCall":{"name":"lookup","args":null}}
			]},"finishReason":"STOP"}]
		}`,
		"control call id": `{
			"responseId":"r","modelVersion":"gemini-3",
			"candidates":[{"content":{"role":"model","parts":[
				{"functionCall":{"id":"bad\u0001id","name":"lookup","args":{}}}
			]},"finishReason":"STOP"}]
		}`,
		"negative usage": `{
			"responseId":"r","modelVersion":"gemini-3",
			"candidates":[{"finishReason":"STOP"}],
			"usageMetadata":{"promptTokenCount":-1,"totalTokenCount":0}
		}`,
		"small total": `{
			"responseId":"r","modelVersion":"gemini-3",
			"candidates":[{"finishReason":"STOP"}],
			"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":3,"totalTokenCount":4}
		}`,
		"duplicate top field": `{
			"responseId":"r","responseId":"other","modelVersion":"gemini-3",
			"candidates":[{"finishReason":"STOP"}]
		}`,
	}
	for name, payload := range payloads {
		t.Run(name, func(t *testing.T) {
			// 1. 非法成功正文统一返回 invalid_response，不暴露原文。
			_, err := ConvertGenerateContentResponse(
				[]byte(payload),
				"gemini-3",
				fixedTime,
			)
			if !errors.Is(err, ErrInvalidResponse) {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

// TestConvertGenerateContentResponseValidatesSignaturesOnEveryPart 验证非函数 Part 不能绕过签名边界。
func TestConvertGenerateContentResponseValidatesSignaturesOnEveryPart(t *testing.T) {
	// payloads 覆盖错误类型、空字符串和超过 64 KiB 的 thought 签名。
	payloads := []string{
		`{
			"responseId":"r","modelVersion":"gemini-3",
			"candidates":[{"content":{"role":"model","parts":[
				{"text":"x","thoughtSignature":123}
			]},"finishReason":"STOP"}]
		}`,
		`{
			"responseId":"r","modelVersion":"gemini-3",
			"candidates":[{"content":{"role":"model","parts":[
				{"text":"x","thoughtSignature":""}
			]},"finishReason":"STOP"}]
		}`,
		`{
			"responseId":"r","modelVersion":"gemini-3",
			"candidates":[{"content":{"role":"model","parts":[
				{"text":"private","thought":true,"thoughtSignature":"` +
			strings.Repeat("a", 64<<10+1) + `"}
			]},"finishReason":"STOP"}]
		}`,
	}
	for _, payload := range payloads {
		// 1. 所有 Part 共享同一签名类型、非空和资源限制。
		_, err := ConvertGenerateContentResponse(
			[]byte(payload),
			"gemini-3",
			fixedTime,
		)
		if !errors.Is(err, ErrInvalidResponse) {
			t.Fatalf("error = %v", err)
		}
	}
}

// TestConvertGenerateContentResponseRejectsTextAfterFunctionCall 验证分离字段不会重排 Part。
func TestConvertGenerateContentResponseRejectsTextAfterFunctionCall(t *testing.T) {
	// partSequences 覆盖函数后文本和文本、函数、文本两种不可保序序列。
	partSequences := []string{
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
	for _, parts := range partSequences {
		payload := []byte(`{
			"responseId":"r",
			"modelVersion":"gemini-3",
			"candidates":[{
				"content":{"role":"model","parts":` + parts + `},
				"finishReason":"STOP"
			}]
		}`)

		// 1. OpenAI content 与 tool_calls 无法表达函数后的文本顺序，因此必须拒绝。
		_, err := ConvertGenerateContentResponse(
			payload,
			"gemini-3",
			fixedTime,
		)
		if !errors.Is(err, ErrInvalidResponse) {
			t.Fatalf("parts %s error = %v", parts, err)
		}
	}
}

// TestConvertGenerateContentResponseRejectsMalformedPromptBlockCandidates 验证 prompt block 不绕过 Part 严格边界。
func TestConvertGenerateContentResponseRejectsMalformedPromptBlockCandidates(t *testing.T) {
	// payloads 覆盖错误角色与伪装为 thought 的未知联合字段。
	payloads := []string{
		`{
			"responseId":"r","modelVersion":"gemini-3",
			"promptFeedback":{"blockReason":"SAFETY"},
			"candidates":[{"content":{"role":"user","parts":[]}}]
		}`,
		`{
			"responseId":"r","modelVersion":"gemini-3",
			"promptFeedback":{"blockReason":"SAFETY"},
			"candidates":[{"content":{"role":"model","parts":[
				{"thought":true,"inlineData":{"mimeType":"x","data":"x"}}
			]}}]
		}`,
	}
	for _, payload := range payloads {
		// 1. 非空或错误角色候选不能伴随 prompt block。
		_, err := ConvertGenerateContentResponse(
			[]byte(payload),
			"gemini-3",
			fixedTime,
		)
		if !errors.Is(err, ErrInvalidResponse) {
			t.Fatalf("error = %v", err)
		}
	}
}

// TestConvertGenerateContentResponseRejectsOversizedIdentity 验证公共响应身份字节上限。
func TestConvertGenerateContentResponseRejectsOversizedIdentity(t *testing.T) {
	// payloads 分别超过 responseId 与 modelVersion 的固定上限。
	payloads := []string{
		`{
			"responseId":"` + strings.Repeat("r", maxResponseIDBytes+1) + `",
			"modelVersion":"gemini-3",
			"candidates":[{"finishReason":"STOP"}]
		}`,
		`{
			"responseId":"r",
			"modelVersion":"` + strings.Repeat("m", maxModelVersionBytes+1) + `",
			"candidates":[{"finishReason":"STOP"}]
		}`,
	}
	for _, payload := range payloads {
		// 1. 超长身份在构造任何 OpenAI 输出前统一拒绝。
		_, err := ConvertGenerateContentResponse(
			[]byte(payload),
			"gemini-3",
			fixedTime,
		)
		if !errors.Is(err, ErrInvalidResponse) {
			t.Fatalf("error = %v", err)
		}
	}
}

// fixedTime 返回响应测试使用的固定正 Unix 时间。
func fixedTime() time.Time {
	// 1. 固定值保证 JSON created 字段可重复。
	return time.Unix(100, 0)
}
