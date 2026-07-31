// Package routing 实现多渠道模型选路、故障转移和进程内熔断。
package routing

import (
	"encoding/json"
	"strings"

	"aster-gateway/internal/modelapi"
	"aster-gateway/internal/provider"
	openaiupstream "aster-gateway/internal/upstream/openai"
	"aster-gateway/internal/usage"
)

// ChatRequest 保存完成服务商命名空间解析后的聊天请求。
//
// OpenAI 请求保留最低校验后的原始 JSON；Anthropic 与 Gemini 请求保存严格规范化模型。
// 调用方只能通过 ParseChatRequest 构造该值，避免服务商类型与请求表示不一致。
type ChatRequest struct {
	// providerKind 是当前请求唯一允许进入的服务商协议。
	providerKind provider.Kind
	// model 是去除保留命名空间后的实际上游模型名。
	model string
	// openAIRequest 保存 OpenAI 原样转发请求。
	openAIRequest openaiupstream.ChatCompletionRequest
	// normalizedRequest 保存 Anthropic 与 Gemini 共用的严格请求模型。
	normalizedRequest modelapi.ChatRequest
	// maxOutputTokens 是调用方在两个兼容字段之一声明的最大输出数。
	maxOutputTokens *int64
	// includeUsage 表示调用方是否要求接收独立流式用量事件。
	includeUsage bool
}

// Provider 返回请求已经确定的服务商协议。
func (r ChatRequest) Provider() provider.Kind {
	// 1. providerKind 只能由 ParseChatRequest 的固定命名空间规则设置。
	return r.providerKind
}

// Model 返回实际发送给上游的模型名。
func (r ChatRequest) Model() string {
	// 1. 保留前缀已经在解析阶段移除，返回值不包含凭据或请求正文。
	return r.model
}

// Streaming 返回请求是否要求 SSE 流式响应。
func (r ChatRequest) Streaming() bool {
	// 1. 两种内部请求表示在构造时具有相同的流式标记。
	if r.providerKind == provider.KindOpenAI {
		return r.openAIRequest.Streaming()
	}
	return r.normalizedRequest.Stream
}

// MaxOutputTokens 返回请求声明的可选最大输出令牌数副本。
func (r ChatRequest) MaxOutputTokens() *int64 {
	// 返回副本，防止调用方修改解析后请求的内部状态。
	if r.maxOutputTokens == nil {
		return nil
	}
	value := *r.maxOutputTokens
	return &value
}

// IncludeUsage 返回调用方是否明确要求接收流式累计用量事件。
func (r ChatRequest) IncludeUsage() bool {
	// 非流式请求的该值始终为 false，不参与响应形状。
	return r.includeUsage
}

// withUsageAccounting 返回强制上游生成流式用量的内部请求副本。
func (r ChatRequest) withUsageAccounting() (ChatRequest, error) {
	// 1. 非流式请求直接返回原语义副本。
	if !r.Streaming() {
		return r, nil
	}
	// 2. OpenAI 原始请求通过受控重建只开启 include_usage。
	if r.providerKind == provider.KindOpenAI {
		forced, err := r.openAIRequest.WithStreamUsage()
		if err != nil {
			return ChatRequest{}, newError(ErrInvalidRequest, "stream_options")
		}
		r.openAIRequest = forced
		return r, nil
	}
	// 3. 转换型服务商的用量开关只影响网关输出，不进入原生请求正文。
	r.normalizedRequest.IncludeUsage = true
	return r, nil
}

// ParseChatRequest 完成 OpenAI 最低校验、模型命名空间解析和必要的严格规范化。
func ParseChatRequest(body []byte) (ChatRequest, error) {
	// 1. 所有服务商先通过 OpenAI 兼容入口的最低请求契约，确保模型、消息和流字段可靠。
	openAIRequest, err := openaiupstream.ParseChatCompletionRequest(body)
	if err != nil {
		return ChatRequest{}, err
	}

	// 2. 最低校验已经拒绝重复 model，此处只读取模型字符串用于确定服务商。
	var envelope struct {
		// Model 是调用方提供的原始模型标识。
		Model string `json:"model"`
		// MaxCompletionTokens 是当前兼容接口优先使用的输出上限。
		MaxCompletionTokens *int64 `json:"max_completion_tokens"`
		// MaxTokens 是兼容旧客户端的输出上限。
		MaxTokens *int64 `json:"max_tokens"`
		// StreamOptions 保存调用方是否要求用量块。
		StreamOptions *struct {
			// IncludeUsage 是可选流式用量开关。
			IncludeUsage bool `json:"include_usage"`
		} `json:"stream_options"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return ChatRequest{}, newError(ErrInvalidRequest, "model")
	}
	if envelope.MaxCompletionTokens != nil && envelope.MaxTokens != nil {
		return ChatRequest{}, newError(ErrInvalidRequest, "max_completion_tokens")
	}
	maxOutputTokens := envelope.MaxCompletionTokens
	if maxOutputTokens == nil {
		maxOutputTokens = envelope.MaxTokens
	}
	if maxOutputTokens != nil && *maxOutputTokens < 1 {
		param := "max_completion_tokens"
		if envelope.MaxCompletionTokens == nil {
			param = "max_tokens"
		}
		return ChatRequest{}, newError(ErrInvalidRequest, param)
	}
	includeUsage := envelope.StreamOptions != nil && envelope.StreamOptions.IncludeUsage
	providerKind, upstreamModel, err := ParseModelNamespace(envelope.Model)
	if err != nil {
		return ChatRequest{}, err
	}

	// 3. OpenAI 继续持有最低校验后的原始请求，未知兼容字段和数字文本不会被重建。
	if providerKind == provider.KindOpenAI {
		return ChatRequest{
			providerKind:    providerKind,
			model:           upstreamModel,
			openAIRequest:   openAIRequest,
			maxOutputTokens: maxOutputTokens,
			includeUsage:    includeUsage,
		}, nil
	}

	// 4. 非 OpenAI 服务商必须通过供应商无关的严格转换边界。
	normalizedRequest, err := modelapi.ParseChatCompletionRequest(body)
	if err != nil {
		return ChatRequest{}, err
	}
	normalizedRequest.Model = upstreamModel
	return ChatRequest{
		providerKind:      providerKind,
		model:             upstreamModel,
		normalizedRequest: normalizedRequest,
		maxOutputTokens:   maxOutputTokens,
		includeUsage:      includeUsage,
	}, nil
}

// ParseModelNamespace 把公开模型名解析为唯一服务商和实际上游模型名。
func ParseModelNamespace(model string) (provider.Kind, string, error) {
	// 1. 只有完全匹配且大小写敏感的两个保留前缀会改变服务商。
	for _, namespace := range []struct {
		// prefix 是公开模型名使用的固定命名空间。
		prefix string
		// kind 是命名空间绑定的服务商协议。
		kind provider.Kind
	}{
		{prefix: "anthropic/", kind: provider.KindAnthropic},
		{prefix: "gemini/", kind: provider.KindGemini},
	} {
		if !strings.HasPrefix(model, namespace.prefix) {
			continue
		}
		upstreamModel := strings.TrimSpace(
			strings.TrimPrefix(model, namespace.prefix),
		)
		if upstreamModel == "" {
			return "", "", newError(ErrInvalidRequest, "model")
		}
		return namespace.kind, upstreamModel, nil
	}

	// 2. 其他名称，包括含斜杠的兼容模型名，均原样交给 OpenAI 协议渠道。
	if strings.TrimSpace(model) == "" {
		return "", "", newError(ErrInvalidRequest, "model")
	}
	return provider.KindOpenAI, model, nil
}

// openAIValue 返回已经完成最低校验的 OpenAI 原始请求。
func (r ChatRequest) openAIValue() (openaiupstream.ChatCompletionRequest, error) {
	// 1. 服务商或模型为空表示请求不是由公共解析函数完整构造。
	if r.providerKind != provider.KindOpenAI || strings.TrimSpace(r.model) == "" {
		return openaiupstream.ChatCompletionRequest{}, newError(ErrInvalidRequest, "model")
	}
	return r.openAIRequest, nil
}

// normalizedValue 返回非 OpenAI 服务商使用的严格规范化请求。
func (r ChatRequest) normalizedValue(expected provider.Kind) (modelapi.ChatRequest, error) {
	// 1. 仅允许 Anthropic 或 Gemini 读取与自身协议匹配的规范化请求。
	if r.providerKind != expected ||
		(expected != provider.KindAnthropic && expected != provider.KindGemini) ||
		strings.TrimSpace(r.normalizedRequest.Model) == "" {
		return modelapi.ChatRequest{}, newError(ErrInvalidRequest, "model")
	}
	return r.normalizedRequest, nil
}

// StreamEvent 保存一个已经由具体供应商校验并转换完成的 SSE 事件。
type StreamEvent struct {
	// Bytes 是包含 data 前缀与事件结束空行的完整字节。
	Bytes []byte
	// Done 表示当前事件是协议定义的唯一合法终止事件。
	Done bool
	// Usage 是当前事件携带的可选累计令牌用量。
	Usage *usage.Metrics
	// Suppress 表示事件仅供内部结算，不应发送给未请求用量的调用方。
	Suppress bool
	// Model 是终止事件可选携带的实际上游模型名。
	Model string
}

// Result 保存一次非流式最终有效尝试的响应、路由和累计用量。
type Result struct {
	// Body 是已经完成上游协议和用量校验的原始 JSON。
	Body []byte
	// Provider 是最终成功渠道采用的服务商协议。
	Provider provider.Kind
	// ChannelID 是最终成功渠道的公开 ID。
	ChannelID string
	// Model 是发送给最终渠道的实际上游模型名。
	Model string
	// Usage 是最终成功尝试报告的累计令牌用量。
	Usage usage.Metrics
}

// StreamInfo 保存选中流的固定路由元数据。
type StreamInfo struct {
	// Provider 是当前唯一上游流采用的服务商协议。
	Provider provider.Kind
	// ChannelID 是当前唯一上游流使用的渠道 ID。
	ChannelID string
	// Model 是请求阶段已经确定的实际上游模型名。
	Model string
}
