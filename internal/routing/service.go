package routing

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"aster-gateway/internal/provider"
	openaiupstream "aster-gateway/internal/upstream/openai"
	"aster-gateway/internal/usage"
)

// ChannelResolver 提供路由所需的轻量候选读取和单渠道按需解密能力。
type ChannelResolver interface {
	// RouteCandidates 返回指定服务商全部启用渠道的非敏感路由元数据。
	RouteCandidates(context.Context, provider.Kind) ([]provider.RouteCandidate, error)
	// ResolveForKind 解析仍然启用且协议匹配的单个渠道。
	ResolveForKind(
		context.Context,
		string,
		provider.Kind,
	) (provider.ResolvedChannel, error)
}

// ServiceOptions 描述路由服务的全部显式依赖和执行边界。
type ServiceOptions struct {
	// Channels 提供候选读取和按需凭据解析。
	Channels ChannelResolver
	// Selector 生成优先级与权重确定的单请求候选顺序。
	Selector *Selector
	// Circuit 管理按渠道隔离的进程内熔断状态。
	Circuit *CircuitBreaker
	// OpenAI 执行 OpenAI Chat Completions。
	OpenAI ChatAdapter
	// Anthropic 执行 Anthropic Messages 转换与调用。
	Anthropic ChatAdapter
	// Gemini 执行 Gemini GenerateContent 转换与调用。
	Gemini ChatAdapter
	// Responses 执行 OpenAI 专属 Responses API。
	Responses ResponseAdapter
	// MaxAttempts 是一次请求最多真正调用上游的渠道数量。
	MaxAttempts int
	// TotalTimeout 是全部候选选择和故障转移共享的总预算。
	TotalTimeout time.Duration
}

// Service 编排模型命名空间、候选选择、熔断许可和有界故障转移。
type Service struct {
	// channels 提供候选元数据和单渠道明文凭据。
	channels ChannelResolver
	// selector 生成一次请求内不放回的候选顺序。
	selector *Selector
	// circuit 管理每个渠道的并发健康状态。
	circuit *CircuitBreaker
	// chatAdapters 按服务商保存不可变适配器映射。
	chatAdapters map[provider.Kind]ChatAdapter
	// responses 执行 OpenAI 专属 Responses API。
	responses ResponseAdapter
	// maxAttempts 限制一次请求的实际生成调用次数。
	maxAttempts int
	// totalTimeout 限制非流式完整故障转移和流式打开预读阶段。
	totalTimeout time.Duration
}

// NewService 校验依赖并创建路由服务。
func NewService(options ServiceOptions) (*Service, error) {
	// 1. 候选、选择器和熔断器属于所有操作的必需依赖。
	if options.Channels == nil ||
		options.Selector == nil ||
		options.Circuit == nil {
		return nil, newError(ErrInternal, "")
	}

	// 2. 三类聊天适配器和 Responses 适配器必须在启动阶段完整注入。
	if options.OpenAI == nil ||
		options.Anthropic == nil ||
		options.Gemini == nil ||
		options.Responses == nil {
		return nil, newError(ErrInternal, "")
	}

	// 3. 尝试次数与总预算采用设计约定的安全范围。
	if options.MaxAttempts < 1 ||
		options.MaxAttempts > 5 ||
		options.TotalTimeout < time.Second ||
		options.TotalTimeout > 5*time.Minute {
		return nil, newError(ErrInternal, "")
	}

	// 4. 构造不可由调用方后续修改的固定适配器映射。
	return &Service{
		channels: options.Channels,
		selector: options.Selector,
		circuit:  options.Circuit,
		chatAdapters: map[provider.Kind]ChatAdapter{
			provider.KindOpenAI:    options.OpenAI,
			provider.KindAnthropic: options.Anthropic,
			provider.KindGemini:    options.Gemini,
		},
		responses:    options.Responses,
		maxAttempts:  options.MaxAttempts,
		totalTimeout: options.TotalTimeout,
	}, nil
}

// CreateChatCompletion 执行一次非流式多渠道聊天请求。
func (s *Service) CreateChatCompletion(
	ctx context.Context,
	request ChatRequest,
) ([]byte, error) {
	// 保留原始路由入口，由不要求用量的执行路径返回响应正文。
	result, err := s.createChatCompletion(ctx, request, false)
	return result.Body, err
}

// CreateChatCompletionResult 执行聊天请求并返回最终渠道与已校验累计用量。
func (s *Service) CreateChatCompletionResult(
	ctx context.Context,
	request ChatRequest,
) (Result, error) {
	// 计量入口要求成功响应必须包含守恒的累计用量。
	return s.createChatCompletion(ctx, request, true)
}

// createChatCompletion 复用同一故障转移流程并按需启用成功用量校验。
func (s *Service) createChatCompletion(
	ctx context.Context,
	request ChatRequest,
	requireUsage bool,
) (Result, error) {
	// 1. 非流式入口拒绝空依赖、非法服务商和流式请求。
	if s == nil ||
		ctx == nil ||
		!request.Provider().Valid() ||
		request.Streaming() {
		return Result{}, newError(ErrInvalidRequest, "")
	}
	adapter := s.chatAdapters[request.Provider()]
	if adapter == nil {
		return Result{}, newError(ErrInternal, "")
	}

	// 2. 通用执行器负责总预算、候选、许可、重试边界和最终错误收敛。
	return s.executeNonStreaming(
		ctx,
		request.Provider(),
		request.Model(),
		requireUsage,
		usage.ParseChatCompletion,
		func(
			attemptContext context.Context,
			channel provider.ResolvedChannel,
		) ([]byte, error) {
			return adapter.Complete(attemptContext, channel, request)
		},
	)
}

// CreateResponse 执行一次 OpenAI 专属的非流式 Responses 请求。
func (s *Service) CreateResponse(
	ctx context.Context,
	request openaiupstream.ResponseRequest,
) ([]byte, error) {
	// 保留原始路由入口，由不要求用量的执行路径返回响应正文。
	result, err := s.createResponse(ctx, request, false)
	return result.Body, err
}

// CreateResponseResult 执行 Responses 请求并返回最终渠道与已校验累计用量。
func (s *Service) CreateResponseResult(
	ctx context.Context,
	request openaiupstream.ResponseRequest,
) (Result, error) {
	// 计量入口要求成功响应必须包含守恒的累计用量。
	return s.createResponse(ctx, request, true)
}

// createResponse 复用同一故障转移流程并按需启用成功用量校验。
func (s *Service) createResponse(
	ctx context.Context,
	request openaiupstream.ResponseRequest,
	requireUsage bool,
) (Result, error) {
	// 1. Responses 保持 OpenAI 专属，且该入口只接受非流式请求。
	if s == nil || ctx == nil || request.Streaming() {
		return Result{}, newError(ErrInvalidRequest, "")
	}
	if s.responses == nil ||
		s.channels == nil ||
		s.selector == nil ||
		s.circuit == nil {
		return Result{}, newError(ErrInternal, "")
	}

	// 2. 复用与聊天相同的候选、熔断和故障转移流程。
	return s.executeNonStreaming(
		ctx,
		provider.KindOpenAI,
		request.Model(),
		requireUsage,
		usage.ParseResponse,
		func(
			attemptContext context.Context,
			channel provider.ResolvedChannel,
		) ([]byte, error) {
			return s.responses.Complete(attemptContext, channel, request)
		},
	)
}

// nonStreamingCall 表示一次已经解析渠道后的非流式上游调用。
type nonStreamingCall func(
	context.Context,
	provider.ResolvedChannel,
) ([]byte, error)

// executeNonStreaming 执行共享总截止内的非流式候选尝试。
func (s *Service) executeNonStreaming(
	parent context.Context,
	kind provider.Kind,
	model string,
	requireUsage bool,
	parseUsage func([]byte) (usage.Metrics, error),
	call nonStreamingCall,
) (Result, error) {
	// 1. 所有候选读取和上游调用共享同一个总截止上下文。
	routingContext, cancel := context.WithTimeout(parent, s.totalTimeout)
	defer cancel()

	// 2. 候选元数据不含凭据，并在任何解密前形成当前请求独占顺序。
	candidates, err := s.channels.RouteCandidates(routingContext, kind)
	if err != nil {
		return Result{}, s.classifyRoutingDependencyError(parent, routingContext, err)
	}
	if !candidatesValidFor(candidates, kind) {
		if stopErr := routingContextStopError(parent, routingContext); stopErr != nil {
			return Result{}, stopErr
		}
		return Result{}, newError(ErrInternal, "")
	}
	orderedCandidates, err := s.selector.Order(candidates)
	if err != nil {
		if stopErr := routingContextStopError(parent, routingContext); stopErr != nil {
			return Result{}, stopErr
		}
		return Result{}, newError(ErrInternal, "")
	}

	// 3. 只统计完成渠道解析并即将调用适配器的真实尝试。
	attempts := 0
	var failures failureSummary
	for _, candidate := range orderedCandidates {
		if attempts >= s.maxAttempts {
			break
		}
		if stopErr := routingContextStopError(parent, routingContext); stopErr != nil {
			return Result{}, stopErr
		}

		// 4. 熔断拒绝与半开许可竞争失败不消耗真实尝试次数。
		permit, allowed := s.circuit.Acquire(candidate.ID)
		if !allowed {
			continue
		}

		// 5. 只有取得许可的单个候选会被按服务商检查并解密凭据。
		channel, resolveErr := s.channels.ResolveForKind(
			routingContext,
			candidate.ID,
			kind,
		)
		if stopErr := routingContextStopError(parent, routingContext); stopErr != nil {
			permit.Abandon()
			return Result{}, stopErr
		}
		if resolveErr != nil {
			if errors.Is(resolveErr, provider.ErrCredentialUnavailable) {
				permit.Failure(FailureAuthentication)
				failures.Add(newError(ErrAuthentication, ""))
				continue
			}
			if shouldSkipResolvedCandidate(resolveErr) {
				permit.Abandon()
				continue
			}
			permit.Abandon()
			return Result{}, s.classifyRoutingDependencyError(
				parent,
				routingContext,
				resolveErr,
			)
		}
		if channel.Channel.ID != candidate.ID ||
			channel.Channel.Provider != kind ||
			channel.Channel.Status != provider.StatusActive {
			permit.Abandon()
			continue
		}
		if strings.TrimSpace(channel.Credential) == "" {
			permit.Failure(FailureAuthentication)
			failures.Add(newError(ErrAuthentication, ""))
			continue
		}

		// 6. 从即将调用上游开始计数，每个候选在本次顺序中最多出现一次。
		attempts++
		response, callErr := call(routingContext, channel)
		if stopErr := routingContextStopError(parent, routingContext); stopErr != nil {
			permit.Abandon()
			return Result{}, stopErr
		}
		if callErr == nil {
			metrics := usage.Metrics{}
			if requireUsage {
				metrics, callErr = parseUsage(response)
				if callErr != nil {
					callErr = newError(ErrInvalidResponse, "")
				}
			}
			if callErr == nil {
				resolvedModel := strings.TrimSpace(model)
				if resolvedModel == "" {
					resolvedModel = responseModel(response)
				}
				if requireUsage && resolvedModel == "" {
					callErr = newError(ErrInvalidResponse, "")
				} else {
					permit.Success()
					return Result{
						Body:      response,
						Provider:  kind,
						ChannelID: channel.Channel.ID,
						Model:     resolvedModel,
						Usage:     metrics,
					}, nil
				}
			}
		}

		// 7. 统一分类决定许可终结、是否切换以及最终错误收敛。
		classified := classifyAdapterError(parent, callErr)
		finishPermit(permit, classified)
		if !classified.retry {
			return Result{}, classified.err
		}
		failures.Add(classified.err)
	}

	// 8. 无实际尝试、全熔断或可切换失败耗尽时返回顺序无关的稳定结果。
	if stopErr := routingContextStopError(parent, routingContext); stopErr != nil {
		return Result{}, stopErr
	}
	if attempts == 0 {
		if failures.kind != nil {
			return Result{}, failures.Final()
		}
		return Result{}, newError(ErrNoAvailableChannel, "")
	}
	return Result{}, failures.Final()
}

// responseModel 从最终成功响应中读取可选模型名作为请求缺省时的审计值。
func responseModel(body []byte) string {
	// 只读取固定 model 字段，解析失败由调用方归类为无效成功响应。
	var envelope struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return ""
	}
	return strings.TrimSpace(envelope.Model)
}

// candidatesValidFor 验证候选都严格属于当前请求已经确定的服务商。
func candidatesValidFor(
	candidates []provider.RouteCandidate,
	kind provider.Kind,
) bool {
	// 1. 任一协议、标识或路由数值异常都使整个持久化结果失败关闭。
	for _, candidate := range candidates {
		if !candidate.ValidFor(kind) {
			return false
		}
	}
	return kind.Valid()
}

// classifyRoutingDependencyError 映射候选读取和渠道解析阶段的失败。
func (s *Service) classifyRoutingDependencyError(
	parent context.Context,
	routingContext context.Context,
	err error,
) error {
	// 1. 父取消与共享预算到期具有最高优先级。
	if stopErr := routingContextStopError(parent, routingContext); stopErr != nil {
		return stopErr
	}
	// 2. 没有启用渠道与已经调用上游后的不可用必须保持不同公共分类。
	if errors.Is(err, provider.ErrNoActiveChannel) {
		return newError(ErrNoAvailableChannel, "")
	}
	return newError(ErrInternal, "")
}

// shouldSkipResolvedCandidate 判断候选是否因并发配置变化而中性跳过。
func shouldSkipResolvedCandidate(err error) bool {
	// 1. 禁用、删除或协议变化都不代表上游健康，也不消耗真实尝试。
	return errors.Is(err, provider.ErrChannelDisabled) ||
		errors.Is(err, provider.ErrChannelNotFound) ||
		errors.Is(err, provider.ErrProviderOperationUnsupported)
}

// routingContextStopError 返回父取消或共享总预算到期的稳定结果。
func routingContextStopError(
	parent context.Context,
	routingContext context.Context,
) error {
	// 1. 调用方主动取消或父截止原样优先，HTTP 层据此停止写入。
	if parent != nil {
		if errors.Is(parent.Err(), context.Canceled) {
			return context.Canceled
		}
		if errors.Is(parent.Err(), context.DeadlineExceeded) {
			return newError(ErrTimeout, "")
		}
	}

	// 2. 路由自身总截止固定映射为超时，不计入任何渠道健康。
	if routingContext != nil && routingContext.Err() != nil {
		if errors.Is(routingContext.Err(), context.DeadlineExceeded) {
			return newError(ErrTimeout, "")
		}
		if errors.Is(routingContext.Err(), context.Canceled) {
			return context.Canceled
		}
	}
	return nil
}

// finishPermit 按分类结果终结一次许可。
func finishPermit(permit *Permit, classified classifiedFailure) {
	// 1. 三种动作显式覆盖所有分类，未知动作安全放弃许可。
	switch classified.disposition {
	case dispositionSuccess:
		permit.Success()
	case dispositionFailure:
		permit.Failure(classified.failureKind)
	default:
		permit.Abandon()
	}
}

// failureSummary 收集可切换失败并产生与加权顺序无关的最终分类。
type failureSummary struct {
	// kind 是首个观察到的稳定分类。
	kind error
	// mixed 表示已经观察到多种可切换分类。
	mixed bool
}

// Add 合并一个可切换失败分类。
func (s *failureSummary) Add(err error) {
	// 1. 只提取路由稳定种类，异常值按不可用参与收敛。
	kind := stableFailureKind(err)
	if s.kind == nil {
		s.kind = kind
		return
	}
	if !errors.Is(kind, s.kind) {
		s.mixed = true
	}
}

// Final 返回单一分类或多种分类统一收敛的不可用错误。
func (s failureSummary) Final() error {
	// 1. 没有可识别失败时使用不可用兜底。
	if s.kind == nil || s.mixed {
		return newError(ErrUnavailable, "")
	}
	return newError(s.kind, "")
}

// stableFailureKind 提取可切换错误的固定类别。
func stableFailureKind(err error) error {
	// 1. 顺序覆盖所有允许重试的稳定分类。
	switch {
	case errors.Is(err, ErrAuthentication):
		return ErrAuthentication
	case errors.Is(err, ErrRateLimited):
		return ErrRateLimited
	case errors.Is(err, ErrTimeout):
		return ErrTimeout
	case errors.Is(err, ErrInvalidResponse):
		return ErrInvalidResponse
	default:
		return ErrUnavailable
	}
}
