package routing

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	"aster-gateway/internal/provider"
	openaiupstream "aster-gateway/internal/upstream/openai"
)

// errRoutingOpenBudget 表示流式候选选择、打开和首事件预读超过总预算。
var errRoutingOpenBudget = errors.New("routing stream open budget exceeded")

// Stream 保存首事件缓冲、上游读取器和熔断许可的完整生命周期。
type Stream struct {
	// upstream 是当前选中渠道独占的供应商无关流。
	upstream UpstreamStream
	// parent 是原始下游请求上下文，用于区分取消和渠道故障。
	parent context.Context
	// cancel 结束跨候选共用且不带截止时间的流式上下文。
	cancel context.CancelCauseFunc
	// permit 持有到合法终止、上游失败或中性关闭。
	permit *Permit
	// nextMu 串行化事件消费，保证首事件和终止顺序稳定。
	nextMu sync.Mutex
	// stateMu 保护首事件和结束状态，允许 Close 与 Next 并发。
	stateMu sync.Mutex
	// first 是路由阶段已经预读但尚未交给调用方的事件。
	first StreamEvent
	// hasFirst 表示 first 仍等待第一次 Next 交付。
	hasFirst bool
	// ended 表示流已经终止或关闭。
	ended bool
	// terminalPending 表示合法终止事件已交付给 HTTP 层但尚未确认写入成功。
	terminalPending bool
	// finishOnce 保证熔断许可只有一个终结路径。
	finishOnce sync.Once
	// closeOnce 保证上游流和派生上下文只关闭一次。
	closeOnce sync.Once
	// closeErr 保存首次关闭上游流的结果。
	closeErr error
	// info 保存流打开后不再变化的最终路由元数据。
	info StreamInfo
}

// Info 返回当前流固定路由元数据的值副本。
func (s *Stream) Info() StreamInfo {
	// 空流返回零值，调用方会在结算校验阶段拒绝无效元数据。
	if s == nil {
		return StreamInfo{}
	}
	return s.info
}

// Next 返回首个缓冲事件或继续读取当前唯一上游流。
func (s *Stream) Next() (StreamEvent, error) {
	// 1. 串行化所有读取；Close 使用独立状态锁，仍可并发取消阻塞读取。
	if s == nil || s.upstream == nil {
		return StreamEvent{}, io.EOF
	}
	s.nextMu.Lock()
	defer s.nextMu.Unlock()

	// 2. 先读取状态并原子取走首事件，终止后统一返回 EOF。
	s.stateMu.Lock()
	if s.ended {
		s.stateMu.Unlock()
		return StreamEvent{}, io.EOF
	}
	if s.hasFirst {
		event := s.first
		s.first = StreamEvent{}
		s.hasFirst = false
		s.stateMu.Unlock()
		if event.Done {
			s.holdTerminalForAcknowledgement()
		}
		return event, nil
	}
	s.stateMu.Unlock()

	// 3. 后续事件永远来自当前上游，首事件交付后没有重新选路路径。
	event, err := s.upstream.Next()
	if err != nil {
		if errors.Is(err, io.EOF) {
			err = newError(ErrInvalidResponse, "")
		}
		classified := classifyAdapterError(s.parent, err)
		s.finish(classified)
		s.markEnded()
		s.closeTransport(classified.err)
		return StreamEvent{}, classified.err
	}
	if len(event.Bytes) == 0 {
		classified := healthFailure(ErrInvalidResponse)
		s.finish(classified)
		s.markEnded()
		s.closeTransport(classified.err)
		return StreamEvent{}, classified.err
	}

	// 4. 合法终止事件先进入待确认状态，只有下游写入成功后才复位渠道健康。
	if event.Done {
		s.holdTerminalForAcknowledgement()
	}
	return event, nil
}

// AcknowledgeTerminal 在终止事件成功写入并刷新到下游后报告渠道成功。
func (s *Stream) AcknowledgeTerminal() {
	// 1. 只有已经由 Next 交付的合法终止事件可以进入成功终结路径。
	if s == nil {
		return
	}
	s.stateMu.Lock()
	if !s.terminalPending {
		s.stateMu.Unlock()
		return
	}
	s.terminalPending = false
	s.stateMu.Unlock()

	// 2. 与并发 Close 竞争时仍由 finishOnce 保证成功或中性放弃只有一个生效。
	s.finish(classifiedFailure{disposition: dispositionSuccess})
}

// Close 幂等关闭上游，并把未正常终止的流作为中性放弃。
func (s *Stream) Close() error {
	// 1. 空流保持幂等关闭语义。
	if s == nil {
		return nil
	}

	// 2. 下游取消、写入失败或主动提前关闭不改变渠道健康。
	s.finish(abandonedFailure(context.Canceled))
	s.markEnded()
	s.closeTransport(context.Canceled)
	return s.closeErr
}

// holdTerminalForAcknowledgement 标记终止事件等待下游写入确认并释放上游传输。
func (s *Stream) holdTerminalForAcknowledgement() {
	// 1. 先发布结束和待确认状态，后续 Next 不再访问已经终止的上游。
	s.stateMu.Lock()
	s.ended = true
	s.terminalPending = true
	s.stateMu.Unlock()

	// 2. 终止事件已经完整读入内存，可以释放正文，但熔断许可继续等待 HTTP 层确认。
	s.closeTransport(context.Canceled)
}

// finish 以分类结果终结当前熔断许可。
func (s *Stream) finish(classified classifiedFailure) {
	// 1. 合法终止、上游错误和中性关闭只有最先发生的一项生效。
	s.finishOnce.Do(func() {
		finishPermit(s.permit, classified)
	})
}

// markEnded 并发安全地发布终止状态。
func (s *Stream) markEnded() {
	// 1. ended 只从 false 变为 true，后续 Next 不再访问上游。
	s.stateMu.Lock()
	s.ended = true
	s.stateMu.Unlock()
}

// closeTransport 取消共享流上下文并关闭当前上游。
func (s *Stream) closeTransport(cause error) {
	// 1. 首次关闭同时释放具体响应正文和跨候选派生上下文。
	s.closeOnce.Do(func() {
		if cause == nil {
			cause = context.Canceled
		}
		if s.cancel != nil {
			s.cancel(cause)
		}
		if s.upstream != nil {
			s.closeErr = s.upstream.Close()
		}
	})
}

// CreateChatCompletionStream 打开聊天流并在返回前预读首个可下发事件。
func (s *Service) CreateChatCompletionStream(
	ctx context.Context,
	request ChatRequest,
) (*Stream, error) {
	// 1. 流式入口只接受完整服务、有效服务商和明确启用流式输出的请求。
	if s == nil ||
		ctx == nil ||
		!request.Provider().Valid() ||
		!request.Streaming() {
		return nil, newError(ErrInvalidRequest, "")
	}
	adapter := s.chatAdapters[request.Provider()]
	if adapter == nil {
		return nil, newError(ErrInternal, "")
	}
	// 2. 网关内部始终请求累计用量；调用方响应形状仍由原始 include_usage 决定。
	meteredRequest, err := request.withUsageAccounting()
	if err != nil {
		return nil, err
	}

	// 3. 通用打开器负责跨候选预算、首事件预读和熔断许可转交。
	return s.openRoutedStream(
		ctx,
		request.Provider(),
		request.Model(),
		func(
			streamContext context.Context,
			channel provider.ResolvedChannel,
		) (UpstreamStream, error) {
			return adapter.OpenStream(streamContext, channel, meteredRequest)
		},
	)
}

// CreateResponseStream 打开 OpenAI Responses 流并预读首个语义事件。
func (s *Service) CreateResponseStream(
	ctx context.Context,
	request openaiupstream.ResponseRequest,
) (*Stream, error) {
	// 1. Responses 保持 OpenAI 专属，且该入口只接受流式请求。
	if s == nil || ctx == nil || !request.Streaming() {
		return nil, newError(ErrInvalidRequest, "")
	}
	if s.responses == nil ||
		s.channels == nil ||
		s.selector == nil ||
		s.circuit == nil {
		return nil, newError(ErrInternal, "")
	}

	// 2. Responses 与聊天流复用完全相同的打开预算和故障转移边界。
	return s.openRoutedStream(
		ctx,
		provider.KindOpenAI,
		request.Model(),
		func(
			streamContext context.Context,
			channel provider.ResolvedChannel,
		) (UpstreamStream, error) {
			return s.responses.OpenStream(streamContext, channel, request)
		},
	)
}

// streamOpenCall 表示一次解析渠道后的流式打开操作。
type streamOpenCall func(
	context.Context,
	provider.ResolvedChannel,
) (UpstreamStream, error)

// openRoutedStream 在可停止总预算内打开并预读一个唯一上游流。
func (s *Service) openRoutedStream(
	parent context.Context,
	kind provider.Kind,
	model string,
	open streamOpenCall,
) (*Stream, error) {
	// 1. 使用不带 Deadline 的可取消子上下文，避免打开预算永久截断返回后的长流。
	budget := newStreamOpeningBudget(parent, s.totalTimeout)

	// 2. 候选读取、随机排序、渠道解析、打开和首事件预读共享同一个计时器。
	candidates, err := s.channels.RouteCandidates(budget.ctx, kind)
	if err != nil {
		budget.Close(err)
		return nil, s.classifyStreamDependencyError(parent, budget, err)
	}
	if !candidatesValidFor(candidates, kind) {
		if stopErr := streamBudgetStopError(parent, budget); stopErr != nil {
			budget.Close(stopErr)
			return nil, stopErr
		}
		budget.Close(ErrInternal)
		return nil, newError(ErrInternal, "")
	}
	orderedCandidates, err := s.selector.Order(candidates)
	if err != nil {
		if stopErr := streamBudgetStopError(parent, budget); stopErr != nil {
			budget.Close(stopErr)
			return nil, stopErr
		}
		budget.Close(err)
		return nil, newError(ErrInternal, "")
	}

	// 3. 只有完成渠道解析并即将打开上游时才增加实际尝试次数。
	attempts := 0
	var failures failureSummary
	for _, candidate := range orderedCandidates {
		if attempts >= s.maxAttempts {
			break
		}
		if stopErr := streamBudgetStopError(parent, budget); stopErr != nil {
			budget.Close(stopErr)
			return nil, stopErr
		}

		// 4. 打开和半开探针许可竞争失败不会消耗实际尝试。
		permit, allowed := s.circuit.Acquire(candidate.ID)
		if !allowed {
			continue
		}
		channel, resolveErr := s.channels.ResolveForKind(
			budget.ctx,
			candidate.ID,
			kind,
		)
		if stopErr := streamBudgetStopError(parent, budget); stopErr != nil {
			permit.Abandon()
			budget.Close(stopErr)
			return nil, stopErr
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
			budget.Close(resolveErr)
			return nil, s.classifyStreamDependencyError(parent, budget, resolveErr)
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

		// 5. 一次可切换尝试包括打开流和预读首个已经转换完成的事件。
		attempts++
		upstream, openErr := open(budget.ctx, channel)
		if stopErr := streamBudgetStopError(parent, budget); stopErr != nil {
			if upstream != nil {
				_ = upstream.Close()
			}
			permit.Abandon()
			budget.Close(stopErr)
			return nil, stopErr
		}
		if openErr != nil {
			if upstream != nil {
				_ = upstream.Close()
			}
			classified := classifyAdapterError(parent, openErr)
			finishPermit(permit, classified)
			if !classified.retry {
				budget.Close(classified.err)
				return nil, classified.err
			}
			failures.Add(classified.err)
			continue
		}
		if upstream == nil {
			classified := healthFailure(ErrInvalidResponse)
			finishPermit(permit, classified)
			failures.Add(classified.err)
			continue
		}

		firstEvent, firstErr := upstream.Next()
		if stopErr := streamBudgetStopError(parent, budget); stopErr != nil {
			_ = upstream.Close()
			permit.Abandon()
			budget.Close(stopErr)
			return nil, stopErr
		}
		if firstErr != nil {
			_ = upstream.Close()
			if errors.Is(firstErr, io.EOF) {
				firstErr = newError(ErrInvalidResponse, "")
			}
			classified := classifyAdapterError(parent, firstErr)
			finishPermit(permit, classified)
			if !classified.retry {
				budget.Close(classified.err)
				return nil, classified.err
			}
			failures.Add(classified.err)
			continue
		}
		if len(firstEvent.Bytes) == 0 {
			_ = upstream.Close()
			classified := healthFailure(ErrInvalidResponse)
			finishPermit(permit, classified)
			failures.Add(classified.err)
			continue
		}

		// 6. 首事件成功后停止计时器但不取消上下文，把许可和取消权转交返回流。
		if !budget.Stop() {
			_ = upstream.Close()
			permit.Abandon()
			budget.Close(errRoutingOpenBudget)
			return nil, newError(ErrTimeout, "")
		}
		return &Stream{
			upstream: upstream,
			parent:   parent,
			cancel:   budget.cancel,
			permit:   permit,
			first:    firstEvent,
			hasFirst: true,
			info: StreamInfo{
				Provider:  kind,
				ChannelID: channel.Channel.ID,
				Model:     strings.TrimSpace(model),
			},
		}, nil
	}

	// 7. 全熔断、候选不足或达到尝试上限时停止计时器并收敛最终错误。
	if stopErr := streamBudgetStopError(parent, budget); stopErr != nil {
		budget.Close(stopErr)
		return nil, stopErr
	}
	budget.Close(context.Canceled)
	if attempts == 0 {
		if failures.kind != nil {
			return nil, failures.Final()
		}
		return nil, newError(ErrNoAvailableChannel, "")
	}
	return nil, failures.Final()
}

// streamOpeningBudget 管理流打开阶段唯一可停止计时器。
type streamOpeningBudget struct {
	// ctx 不携带路由 Deadline，但继承父取消。
	ctx context.Context
	// cancel 使用固定原因结束全部候选打开操作。
	cancel context.CancelCauseFunc
	// timer 在总打开预算到期时取消 ctx。
	timer *time.Timer
	// timerDone 表示计时回调已经完成写入取消原因。
	timerDone chan struct{}
	// stopOnce 保证计时器停止判定只执行一次。
	stopOnce sync.Once
	// stoppedBeforeFire 保存停止动作是否早于计时回调。
	stoppedBeforeFire bool
}

// newStreamOpeningBudget 创建不向上游流传播截止时间的可停止预算。
func newStreamOpeningBudget(
	parent context.Context,
	timeout time.Duration,
) *streamOpeningBudget {
	// 1. WithCancelCause 继承父取消，但不会给上游客户端留下打开预算 Deadline。
	ctx, cancel := context.WithCancelCause(parent)
	budget := &streamOpeningBudget{
		ctx:       ctx,
		cancel:    cancel,
		timerDone: make(chan struct{}),
	}

	// 2. 到期回调先写入固定原因再关闭完成信号，竞争时超时具有确定优先级。
	budget.timer = time.AfterFunc(timeout, func() {
		cancel(errRoutingOpenBudget)
		close(budget.timerDone)
	})
	return budget
}

// Stop 尝试在预算到期前永久停止打开计时器。
func (b *streamOpeningBudget) Stop() bool {
	// 1. 只有首个调用操作计时器，后续调用返回同一确定结果。
	if b == nil || b.timer == nil {
		return false
	}
	b.stopOnce.Do(func() {
		if b.timer.Stop() {
			b.stoppedBeforeFire = true
			return
		}
		<-b.timerDone
	})
	return b.stoppedBeforeFire
}

// Close 停止计时器并取消未返回的流式上下文。
func (b *streamOpeningBudget) Close(cause error) {
	// 1. 无论计时器是否已经触发都等待其原因稳定，再执行幂等取消。
	if b == nil {
		return
	}
	_ = b.Stop()
	if cause == nil {
		cause = context.Canceled
	}
	b.cancel(cause)
}

// streamBudgetStopError 返回父取消或流式打开预算到期结果。
func streamBudgetStopError(
	parent context.Context,
	budget *streamOpeningBudget,
) error {
	// 1. 父取消或截止优先，保持与非流式请求相同的公共语义。
	if parent != nil {
		if errors.Is(parent.Err(), context.Canceled) {
			return context.Canceled
		}
		if errors.Is(parent.Err(), context.DeadlineExceeded) {
			return newError(ErrTimeout, "")
		}
	}

	// 2. 固定打开预算原因映射为中性超时，不增加当前渠道失败。
	if budget == nil {
		return newError(ErrInternal, "")
	}
	cause := context.Cause(budget.ctx)
	switch {
	case errors.Is(cause, errRoutingOpenBudget):
		return newError(ErrTimeout, "")
	case errors.Is(cause, context.Canceled):
		return context.Canceled
	case errors.Is(cause, context.DeadlineExceeded):
		return newError(ErrTimeout, "")
	default:
		return nil
	}
}

// classifyStreamDependencyError 映射流打开阶段的候选和解析依赖错误。
func (s *Service) classifyStreamDependencyError(
	parent context.Context,
	budget *streamOpeningBudget,
	err error,
) error {
	// 1. 父取消和打开预算到期优先于仓储错误。
	if stopErr := streamBudgetStopError(parent, budget); stopErr != nil {
		return stopErr
	}
	if errors.Is(err, provider.ErrNoActiveChannel) {
		return newError(ErrNoAvailableChannel, "")
	}
	return newError(ErrInternal, "")
}
