package routing

import (
	"context"

	"aster-gateway/internal/provider"
	anthropicupstream "aster-gateway/internal/upstream/anthropic"
	geminiupstream "aster-gateway/internal/upstream/gemini"
	openaiupstream "aster-gateway/internal/upstream/openai"
	"aster-gateway/internal/usage"
)

// UpstreamStream 是路由编排所需的最小供应商流接口。
type UpstreamStream interface {
	// Next 返回下一个已经完成协议校验和转换的事件。
	Next() (StreamEvent, error)
	// Close 幂等取消上游请求并释放响应正文。
	Close() error
}

// ChatAdapter 统一三种服务商的聊天非流式与流式调用边界。
type ChatAdapter interface {
	// Complete 执行一次非流式聊天请求并返回 OpenAI 兼容 JSON。
	Complete(context.Context, provider.ResolvedChannel, ChatRequest) ([]byte, error)
	// OpenStream 打开流并返回供应商无关的事件读取器。
	OpenStream(context.Context, provider.ResolvedChannel, ChatRequest) (UpstreamStream, error)
}

// ResponseAdapter 统一 OpenAI Responses 的非流式与流式调用边界。
type ResponseAdapter interface {
	// Complete 执行一次非流式 Responses 请求。
	Complete(
		context.Context,
		provider.ResolvedChannel,
		openaiupstream.ResponseRequest,
	) ([]byte, error)
	// OpenStream 打开一次 Responses SSE 流。
	OpenStream(
		context.Context,
		provider.ResolvedChannel,
		openaiupstream.ResponseRequest,
	) (UpstreamStream, error)
}

// openAIAdapter 把 OpenAI 客户端映射为统一聊天适配器。
type openAIAdapter struct {
	// client 同时执行 OpenAI 非流式和流式聊天调用。
	client *openaiupstream.Client
}

// NewOpenAIAdapter 创建 OpenAI 聊天薄适配器。
func NewOpenAIAdapter(client *openaiupstream.Client) (ChatAdapter, error) {
	// 1. 客户端必须在服务启动阶段完整注入。
	if client == nil {
		return nil, newError(ErrInternal, "")
	}
	return &openAIAdapter{client: client}, nil
}

// Complete 执行一次保留原始兼容字段的 OpenAI 聊天请求。
func (a *openAIAdapter) Complete(
	ctx context.Context,
	channel provider.ResolvedChannel,
	request ChatRequest,
) ([]byte, error) {
	// 1. 只读取与 OpenAI 服务商匹配的受保护请求表示。
	openAIRequest, err := request.openAIValue()
	if err != nil {
		return nil, err
	}
	response, err := a.client.CreateChatCompletion(ctx, channel, openAIRequest)
	if err != nil {
		return nil, err
	}
	return []byte(response), nil
}

// OpenStream 打开 OpenAI Chat Completions SSE 流。
func (a *openAIAdapter) OpenStream(
	ctx context.Context,
	channel provider.ResolvedChannel,
	request ChatRequest,
) (UpstreamStream, error) {
	// 1. 只读取与 OpenAI 服务商匹配的受保护请求表示。
	openAIRequest, err := request.openAIValue()
	if err != nil {
		return nil, err
	}
	stream, err := a.client.CreateChatCompletionStream(ctx, channel, openAIRequest)
	if err != nil {
		return nil, err
	}
	return &openAIStream{
		stream:        stream,
		operation:     usage.OperationChatCompletions,
		suppressUsage: !request.IncludeUsage(),
		model:         request.Model(),
	}, nil
}

// anthropicAdapter 组合 Anthropic 非流式与独立流式客户端。
type anthropicAdapter struct {
	// client 执行非流式 Messages 调用。
	client *anthropicupstream.Client
	// streamingClient 执行 SSE Messages 调用。
	streamingClient *anthropicupstream.StreamingClient
}

// NewAnthropicAdapter 创建 Anthropic 聊天薄适配器。
func NewAnthropicAdapter(
	client *anthropicupstream.Client,
	streamingClient *anthropicupstream.StreamingClient,
) (ChatAdapter, error) {
	// 1. 两种调用模式必须在服务启动阶段同时可用。
	if client == nil || streamingClient == nil {
		return nil, newError(ErrInternal, "")
	}
	return &anthropicAdapter{
		client:          client,
		streamingClient: streamingClient,
	}, nil
}

// Complete 执行一次严格规范化的 Anthropic 聊天请求。
func (a *anthropicAdapter) Complete(
	ctx context.Context,
	channel provider.ResolvedChannel,
	request ChatRequest,
) ([]byte, error) {
	// 1. 只读取与 Anthropic 服务商匹配的规范化请求。
	normalizedRequest, err := request.normalizedValue(provider.KindAnthropic)
	if err != nil {
		return nil, err
	}
	return a.client.CreateChatCompletion(ctx, channel, normalizedRequest)
}

// OpenStream 打开 Anthropic Messages SSE 流。
func (a *anthropicAdapter) OpenStream(
	ctx context.Context,
	channel provider.ResolvedChannel,
	request ChatRequest,
) (UpstreamStream, error) {
	// 1. 只读取与 Anthropic 服务商匹配的规范化请求。
	normalizedRequest, err := request.normalizedValue(provider.KindAnthropic)
	if err != nil {
		return nil, err
	}
	stream, err := a.streamingClient.CreateChatCompletionStream(
		ctx,
		channel,
		normalizedRequest,
	)
	if err != nil {
		return nil, err
	}
	return &anthropicStream{
		stream:        stream,
		suppressUsage: !request.IncludeUsage(),
		model:         request.Model(),
	}, nil
}

// geminiAdapter 组合 Gemini 非流式与独立流式客户端。
type geminiAdapter struct {
	// client 执行非流式 GenerateContent 调用。
	client *geminiupstream.Client
	// streamingClient 执行 streamGenerateContent 调用。
	streamingClient *geminiupstream.StreamingClient
}

// NewGeminiAdapter 创建 Gemini 聊天薄适配器。
func NewGeminiAdapter(
	client *geminiupstream.Client,
	streamingClient *geminiupstream.StreamingClient,
) (ChatAdapter, error) {
	// 1. 两种调用模式必须在服务启动阶段同时可用。
	if client == nil || streamingClient == nil {
		return nil, newError(ErrInternal, "")
	}
	return &geminiAdapter{
		client:          client,
		streamingClient: streamingClient,
	}, nil
}

// Complete 执行一次严格规范化的 Gemini 聊天请求。
func (a *geminiAdapter) Complete(
	ctx context.Context,
	channel provider.ResolvedChannel,
	request ChatRequest,
) ([]byte, error) {
	// 1. 只读取与 Gemini 服务商匹配的规范化请求。
	normalizedRequest, err := request.normalizedValue(provider.KindGemini)
	if err != nil {
		return nil, err
	}
	return a.client.CreateChatCompletion(ctx, channel, normalizedRequest)
}

// OpenStream 打开 Gemini GenerateContent SSE 流。
func (a *geminiAdapter) OpenStream(
	ctx context.Context,
	channel provider.ResolvedChannel,
	request ChatRequest,
) (UpstreamStream, error) {
	// 1. 只读取与 Gemini 服务商匹配的规范化请求。
	normalizedRequest, err := request.normalizedValue(provider.KindGemini)
	if err != nil {
		return nil, err
	}
	stream, err := a.streamingClient.CreateChatCompletionStream(
		ctx,
		channel,
		normalizedRequest,
	)
	if err != nil {
		return nil, err
	}
	return &geminiStream{
		stream:        stream,
		suppressUsage: !request.IncludeUsage(),
		model:         request.Model(),
	}, nil
}

// openAIResponseAdapter 把 OpenAI 客户端映射为 Responses 专属适配器。
type openAIResponseAdapter struct {
	// client 执行 Responses 非流式和流式调用。
	client *openaiupstream.Client
}

// NewOpenAIResponseAdapter 创建 OpenAI Responses 薄适配器。
func NewOpenAIResponseAdapter(
	client *openaiupstream.Client,
) (ResponseAdapter, error) {
	// 1. Responses 保持 OpenAI 专属且必须显式注入客户端。
	if client == nil {
		return nil, newError(ErrInternal, "")
	}
	return &openAIResponseAdapter{client: client}, nil
}

// Complete 执行一次 OpenAI Responses 非流式调用。
func (a *openAIResponseAdapter) Complete(
	ctx context.Context,
	channel provider.ResolvedChannel,
	request openaiupstream.ResponseRequest,
) ([]byte, error) {
	// 1. 上游客户端继续负责请求模式和响应契约校验。
	response, err := a.client.CreateResponse(ctx, channel, request)
	if err != nil {
		return nil, err
	}
	return []byte(response), nil
}

// OpenStream 打开 OpenAI Responses SSE 流。
func (a *openAIResponseAdapter) OpenStream(
	ctx context.Context,
	channel provider.ResolvedChannel,
	request openaiupstream.ResponseRequest,
) (UpstreamStream, error) {
	// 1. 上游客户端继续负责流式请求模式和事件协议校验。
	stream, err := a.client.CreateResponseStream(ctx, channel, request)
	if err != nil {
		return nil, err
	}
	return &openAIStream{
		stream:    stream,
		operation: usage.OperationResponses,
		model:     request.Model(),
	}, nil
}

// openAIStream 把 OpenAI 名义事件类型转换为路由事件。
type openAIStream struct {
	// stream 是当前包装器独占的 OpenAI 流。
	stream *openaiupstream.EventStream
	// operation 决定事件使用聊天还是 Responses 用量结构。
	operation usage.Operation
	// suppressUsage 表示聊天独立用量事件只供内部结算。
	suppressUsage bool
	// model 是请求阶段已经确定的实际上游模型名。
	model string
	// hasUsage 表示聊天流已经收到可结算的累计用量块。
	hasUsage bool
}

// Next 返回下一个 OpenAI 事件的供应商无关表示。
func (s *openAIStream) Next() (StreamEvent, error) {
	// 1. 空流表示适配器内部契约错误。
	if s == nil || s.stream == nil {
		return StreamEvent{}, newError(ErrInvalidResponse, "")
	}
	event, err := s.stream.Next()
	if err != nil {
		return StreamEvent{}, err
	}
	routedEvent := StreamEvent{Bytes: event.Bytes, Done: event.Done, Model: s.model}
	// 2. 按公共操作解析用量，任何缺失或畸形累计计数都视为无效成功流。
	switch s.operation {
	case usage.OperationChatCompletions:
		parsed, err := usage.ParseChatStreamEvent(event.Bytes)
		if err != nil {
			return StreamEvent{}, newError(ErrInvalidResponse, "")
		}
		routedEvent.Usage = parsed.Metrics
		routedEvent.Suppress = parsed.UsageOnly && s.suppressUsage
		if parsed.Metrics != nil {
			s.hasUsage = true
		}
		if event.Done && !s.hasUsage {
			return StreamEvent{}, newError(ErrInvalidResponse, "")
		}
	case usage.OperationResponses:
		parsed, err := usage.ParseResponseStreamEvent(event.Bytes)
		if err != nil {
			return StreamEvent{}, newError(ErrInvalidResponse, "")
		}
		routedEvent.Usage = parsed.Metrics
		if parsed.Model != "" {
			routedEvent.Model = parsed.Model
		}
	default:
		return StreamEvent{}, newError(ErrInvalidResponse, "")
	}
	return routedEvent, nil
}

// Close 关闭 OpenAI 上游流。
func (s *openAIStream) Close() error {
	// 1. 空包装器保持幂等关闭语义。
	if s == nil || s.stream == nil {
		return nil
	}
	return s.stream.Close()
}

// anthropicStream 把 Anthropic 名义事件类型转换为路由事件。
type anthropicStream struct {
	// stream 是当前包装器独占的 Anthropic 流。
	stream *anthropicupstream.MessageStream
	// suppressUsage 表示独立用量事件仅供内部结算。
	suppressUsage bool
	// model 是已经去除命名空间的上游模型名。
	model string
	// hasUsage 表示转换流已经收到可结算的累计用量块。
	hasUsage bool
}

// Next 返回下一个 Anthropic 转换事件的供应商无关表示。
func (s *anthropicStream) Next() (StreamEvent, error) {
	// 1. 空流表示适配器内部契约错误。
	if s == nil || s.stream == nil {
		return StreamEvent{}, newError(ErrInvalidResponse, "")
	}
	event, err := s.stream.Next()
	if err != nil {
		return StreamEvent{}, err
	}
	return meteredChatStreamEvent(event.Bytes, event.Done, s.suppressUsage, s.model, &s.hasUsage)
}

// Close 关闭 Anthropic 上游流。
func (s *anthropicStream) Close() error {
	// 1. 空包装器保持幂等关闭语义。
	if s == nil || s.stream == nil {
		return nil
	}
	return s.stream.Close()
}

// geminiStream 把 Gemini 名义事件类型转换为路由事件。
type geminiStream struct {
	// stream 是当前包装器独占的 Gemini 流。
	stream *geminiupstream.GenerateContentStream
	// suppressUsage 表示独立用量事件仅供内部结算。
	suppressUsage bool
	// model 是已经去除命名空间的上游模型名。
	model string
	// hasUsage 表示转换流已经收到可结算的累计用量块。
	hasUsage bool
}

// Next 返回下一个 Gemini 转换事件的供应商无关表示。
func (s *geminiStream) Next() (StreamEvent, error) {
	// 1. 空流表示适配器内部契约错误。
	if s == nil || s.stream == nil {
		return StreamEvent{}, newError(ErrInvalidResponse, "")
	}
	event, err := s.stream.Next()
	if err != nil {
		return StreamEvent{}, err
	}
	return meteredChatStreamEvent(event.Bytes, event.Done, s.suppressUsage, s.model, &s.hasUsage)
}

// meteredChatStreamEvent 为转换型聊天流提取累计用量并标记内部事件。
func meteredChatStreamEvent(
	bytes []byte,
	done bool,
	suppressUsage bool,
	model string,
	hasUsage *bool,
) (StreamEvent, error) {
	// 1. 转换器统一输出 OpenAI 聊天事件，因此复用同一严格解析器。
	parsed, err := usage.ParseChatStreamEvent(bytes)
	if err != nil {
		return StreamEvent{}, newError(ErrInvalidResponse, "")
	}
	if parsed.Metrics != nil {
		*hasUsage = true
	}
	if done && !*hasUsage {
		return StreamEvent{}, newError(ErrInvalidResponse, "")
	}
	// 2. 只有独立用量块会在调用方未请求时隐藏，普通内容始终透传。
	return StreamEvent{
		Bytes:    bytes,
		Done:     done,
		Usage:    parsed.Metrics,
		Suppress: parsed.UsageOnly && suppressUsage,
		Model:    model,
	}, nil
}

// Close 关闭 Gemini 上游流。
func (s *geminiStream) Close() error {
	// 1. 空包装器保持幂等关闭语义。
	if s == nil || s.stream == nil {
		return nil
	}
	return s.stream.Close()
}
