package routing

import (
	"errors"
	"testing"

	"aster-gateway/internal/modelapi"
	"aster-gateway/internal/provider"
	openaiupstream "aster-gateway/internal/upstream/openai"
)

// TestParseChatRequestResolvesModelNamespaces 验证保留前缀与 OpenAI 兼容名称的确定映射。
func TestParseChatRequestResolvesModelNamespaces(t *testing.T) {
	// 1. 每个用例都提供能够通过目标解析边界的完整请求。
	tests := []struct {
		// name 是子测试名称。
		name string
		// body 是待解析的 OpenAI 兼容请求。
		body string
		// providerKind 是期望服务商。
		providerKind provider.Kind
		// model 是期望实际上游模型。
		model string
	}{
		{
			name:         "OpenAI plain",
			body:         `{"model":"gpt-4.1","messages":[{"role":"user","content":"hi"}]}`,
			providerKind: provider.KindOpenAI,
			model:        "gpt-4.1",
		},
		{
			name:         "OpenAI slash compatibility",
			body:         `{"model":"vendor/model","messages":[{"role":"user","content":"hi"}]}`,
			providerKind: provider.KindOpenAI,
			model:        "vendor/model",
		},
		{
			name:         "case sensitive prefix",
			body:         `{"model":"Anthropic/model","messages":[{"role":"user","content":"hi"}]}`,
			providerKind: provider.KindOpenAI,
			model:        "Anthropic/model",
		},
		{
			name:         "Anthropic namespace",
			body:         `{"model":"anthropic/ claude-test ","messages":[{"role":"user","content":"hi"}],"max_tokens":16}`,
			providerKind: provider.KindAnthropic,
			model:        "claude-test",
		},
		{
			name:         "Gemini namespace",
			body:         `{"model":"gemini/gemini-test","messages":[{"role":"user","content":"hi"}],"max_tokens":16}`,
			providerKind: provider.KindGemini,
			model:        "gemini-test",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// 2. 服务商、模型和流式标记必须来自同一个受保护请求值。
			request, err := ParseChatRequest([]byte(test.body))
			if err != nil {
				t.Fatalf("ParseChatRequest() error = %v", err)
			}
			if request.Provider() != test.providerKind ||
				request.Model() != test.model ||
				request.Streaming() {
				t.Fatalf(
					"request = provider %q, model %q, stream %t",
					request.Provider(),
					request.Model(),
					request.Streaming(),
				)
			}
		})
	}
}

// TestParseChatRequestPreservesSafeParserErrors 验证既有安全 Message、Param 与 Code 契约不丢失。
func TestParseChatRequestPreservesSafeParserErrors(t *testing.T) {
	// 1. OpenAI 最低校验错误必须保持原始公开类型和稳定错误码。
	_, err := ParseChatRequest([]byte(
		`{"model":"gpt-test","messages":[{"role":"user","content":"hi"}],` +
			`"stream_options":{"include_usage":true}}`,
	))
	var openAIErr *openaiupstream.ChatCompletionValidationError
	if !errors.As(err, &openAIErr) ||
		openAIErr.Param != "stream_options" ||
		openAIErr.Code != "unsupported_value" {
		t.Fatalf("OpenAI parser error = %#v, %v", openAIErr, err)
	}

	// 2. 非 OpenAI 严格解析错误必须保持 modelapi 的安全类型和代码。
	_, err = ParseChatRequest([]byte(
		`{"model":"anthropic/claude-test","messages":[{"role":"user","content":"hi"}],` +
			`"max_tokens":16,"unknown":true}`,
	))
	var conversionErr *modelapi.ConversionError
	if !errors.As(err, &conversionErr) ||
		conversionErr.Code != modelapi.ConversionCodeUnknownField {
		t.Fatalf("modelapi parser error = %#v, %v", conversionErr, err)
	}

	// 3. 保留前缀后模型为空由路由层返回固定且不反射原文的请求错误。
	_, err = ParseChatRequest([]byte(
		`{"model":"gemini/","messages":[{"role":"user","content":"hi"}]}`,
	))
	if !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("empty namespace model error = %v", err)
	}
}

// TestParseChatRequestReportsStreaming 验证两种内部请求表示共享同一流式语义。
func TestParseChatRequestReportsStreaming(t *testing.T) {
	// 1. OpenAI 和严格模型请求都应准确报告 stream=true。
	for _, body := range []string{
		`{"model":"gpt-test","messages":[{"role":"user","content":"hi"}],"stream":true}`,
		`{"model":"gemini/gemini-test","messages":[{"role":"user","content":"hi"}],` +
			`"max_tokens":16,"stream":true}`,
	} {
		request, err := ParseChatRequest([]byte(body))
		if err != nil {
			t.Fatalf("ParseChatRequest() error = %v", err)
		}
		if !request.Streaming() {
			t.Fatal("Streaming() = false")
		}
	}
}
