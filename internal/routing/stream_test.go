package routing

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"aster-gateway/internal/provider"
	openaiupstream "aster-gateway/internal/upstream/openai"
)

// streamStep 描述脚本流的一次 Next 结果。
type streamStep struct {
	// event 是成功事件。
	event StreamEvent
	// err 是固定失败。
	err error
	// delay 是返回前等待的时长。
	delay time.Duration
}

// scriptedStream 按顺序返回事件并观察父上下文取消。
type scriptedStream struct {
	// ctx 是打开流时收到的跨候选上下文。
	ctx context.Context
	// mu 保护步骤索引和关闭次数。
	mu sync.Mutex
	// steps 是依次返回的测试结果。
	steps []streamStep
	// index 是下一步位置。
	index int
	// closeCount 是 Close 调用次数。
	closeCount int
}

// TestStreamZeroValueIsSafe 验证公开流包装器的零值不会触发空指针。
func TestStreamZeroValueIsSafe(t *testing.T) {
	// 1. 零值没有上游资源，读取视为结束且关闭保持幂等。
	stream := &Stream{}
	if _, err := stream.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("Next() error = %v", err)
	}
	if err := stream.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if err := stream.Close(); err != nil {
		t.Fatalf("second Close() error = %v", err)
	}
	stream.AcknowledgeTerminal()
}

// Next 返回下一个脚本步骤。
func (s *scriptedStream) Next() (StreamEvent, error) {
	// 1. 在锁内取得独立步骤，等待期间不阻塞 Close。
	s.mu.Lock()
	if s.index >= len(s.steps) {
		s.mu.Unlock()
		return StreamEvent{}, io.EOF
	}
	step := s.steps[s.index]
	s.index++
	s.mu.Unlock()

	// 2. 延迟步骤同时观察打开上下文，便于验证预算停止和下游取消。
	if step.delay > 0 {
		timer := time.NewTimer(step.delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-s.ctx.Done():
			return StreamEvent{}, s.ctx.Err()
		}
	}
	if step.err != nil {
		return StreamEvent{}, step.err
	}
	return step.event, nil
}

// Close 记录幂等关闭调用。
func (s *scriptedStream) Close() error {
	// 1. 测试流允许重复调用，但记录次数用于检查路由包装器幂等性。
	s.mu.Lock()
	s.closeCount++
	s.mu.Unlock()
	return nil
}

// TestServiceRetriesStreamOpenAndPrefetchBeforeDelivery 验证打开或首事件失败仍可切换渠道。
func TestServiceRetriesStreamOpenAndPrefetchBeforeDelivery(t *testing.T) {
	// 1. 首渠道打开失败，第二渠道提供普通事件和终止事件。
	candidates := []provider.RouteCandidate{
		routeCandidate(20, provider.KindOpenAI, 10, 100),
		routeCandidate(21, provider.KindOpenAI, 10, 100),
	}
	fixture := newServiceFixture(t, candidates, 200*time.Millisecond)
	fixture.chat.openFn = func(
		ctx context.Context,
		channel provider.ResolvedChannel,
		_ ChatRequest,
	) (UpstreamStream, error) {
		if channel.Channel.ID == candidates[0].ID {
			return nil, &openaiupstream.Error{Kind: openaiupstream.ErrUnavailable}
		}
		return &scriptedStream{
			ctx: ctx,
			steps: []streamStep{
				{event: StreamEvent{Bytes: []byte("data: first\n\n")}},
				{event: StreamEvent{Bytes: []byte("data: [DONE]\n\n"), Done: true}},
			},
		}, nil
	}

	// 2. 服务返回前已经预读第二渠道首事件，但调用方仍通过第一次 Next 取得它。
	stream, err := fixture.service.CreateChatCompletionStream(
		context.Background(),
		mustParseChat(t, true),
	)
	if err != nil {
		t.Fatalf("CreateChatCompletionStream() error = %v", err)
	}
	defer stream.Close()
	first, err := stream.Next()
	if err != nil || string(first.Bytes) != "data: first\n\n" || first.Done {
		t.Fatalf("first = %+v, %v", first, err)
	}
	done, err := stream.Next()
	if err != nil || !done.Done {
		t.Fatalf("done = %+v, %v", done, err)
	}
	stream.AcknowledgeTerminal()
	if _, err := stream.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("Next(after done) error = %v", err)
	}
	if len(fixture.chat.openIDs) != 2 {
		t.Fatalf("open IDs = %v", fixture.chat.openIDs)
	}
}

// TestServiceRetriesWhenFirstStreamEventFails 验证首次 Next 失败仍处于可切换边界。
func TestServiceRetriesWhenFirstStreamEventFails(t *testing.T) {
	// 1. 首渠道打开成功但首次读取失败，第二渠道提供终止事件。
	candidates := []provider.RouteCandidate{
		routeCandidate(22, provider.KindOpenAI, 10, 100),
		routeCandidate(23, provider.KindOpenAI, 10, 100),
	}
	fixture := newServiceFixture(t, candidates, 200*time.Millisecond)
	fixture.chat.openFn = func(
		ctx context.Context,
		channel provider.ResolvedChannel,
		_ ChatRequest,
	) (UpstreamStream, error) {
		if channel.Channel.ID == candidates[0].ID {
			return &scriptedStream{
				ctx: ctx,
				steps: []streamStep{
					{err: &openaiupstream.Error{Kind: openaiupstream.ErrUnavailable}},
				},
			}, nil
		}
		return &scriptedStream{
			ctx: ctx,
			steps: []streamStep{
				{event: StreamEvent{Bytes: []byte("data: [DONE]\n\n"), Done: true}},
			},
		}, nil
	}

	// 2. 返回流来自第二渠道且只交付一个终止事件。
	stream, err := fixture.service.CreateChatCompletionStream(
		context.Background(),
		mustParseChat(t, true),
	)
	if err != nil {
		t.Fatalf("CreateChatCompletionStream() error = %v", err)
	}
	defer stream.Close()
	event, err := stream.Next()
	if err != nil || !event.Done || len(fixture.chat.openIDs) != 2 {
		t.Fatalf("event = %+v, error = %v, opens = %v", event, err, fixture.chat.openIDs)
	}
	stream.AcknowledgeTerminal()
}

// TestStreamNeverRetriesAfterFirstEvent 验证首事件交付后的错误只关闭当前流。
func TestStreamNeverRetriesAfterFirstEvent(t *testing.T) {
	// 1. 第一渠道首事件正常，第二次读取失败；第二候选必须保持未打开。
	candidates := []provider.RouteCandidate{
		routeCandidate(24, provider.KindOpenAI, 10, 100),
		routeCandidate(25, provider.KindOpenAI, 10, 100),
	}
	fixture := newServiceFixture(t, candidates, 200*time.Millisecond)
	fixture.chat.openFn = func(
		ctx context.Context,
		_ provider.ResolvedChannel,
		_ ChatRequest,
	) (UpstreamStream, error) {
		return &scriptedStream{
			ctx: ctx,
			steps: []streamStep{
				{event: StreamEvent{Bytes: []byte("data: first\n\n")}},
				{err: &openaiupstream.Error{Kind: openaiupstream.ErrUnavailable}},
			},
		}, nil
	}
	stream, err := fixture.service.CreateChatCompletionStream(
		context.Background(),
		mustParseChat(t, true),
	)
	if err != nil {
		t.Fatalf("CreateChatCompletionStream() error = %v", err)
	}
	defer stream.Close()

	// 2. 首事件之后的不可用错误直接返回，路由服务没有再次调用适配器。
	if _, err := stream.Next(); err != nil {
		t.Fatalf("first Next() error = %v", err)
	}
	if _, err := stream.Next(); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("second Next() error = %v", err)
	}
	if len(fixture.chat.openIDs) != 1 {
		t.Fatalf("open IDs = %v", fixture.chat.openIDs)
	}
}

// TestStreamStopsOpeningBudgetAfterFirstEvent 验证首事件后合法长流不受路由总预算截断。
func TestStreamStopsOpeningBudgetAfterFirstEvent(t *testing.T) {
	// 1. 首事件立即到达，终止事件晚于二十毫秒打开预算。
	candidate := routeCandidate(26, provider.KindOpenAI, 10, 100)
	fixture := newServiceFixture(t, []provider.RouteCandidate{candidate}, 20*time.Millisecond)
	fixture.chat.openFn = func(
		ctx context.Context,
		_ provider.ResolvedChannel,
		_ ChatRequest,
	) (UpstreamStream, error) {
		return &scriptedStream{
			ctx: ctx,
			steps: []streamStep{
				{event: StreamEvent{Bytes: []byte("data: first\n\n")}},
				{
					event: StreamEvent{
						Bytes: []byte("data: [DONE]\n\n"),
						Done:  true,
					},
					delay: 50 * time.Millisecond,
				},
			},
		}, nil
	}
	stream, err := fixture.service.CreateChatCompletionStream(
		context.Background(),
		mustParseChat(t, true),
	)
	if err != nil {
		t.Fatalf("CreateChatCompletionStream() error = %v", err)
	}
	defer stream.Close()

	// 2. 超过原总预算后仍能收到终止事件，证明 timer 已停止但取消链仍可用。
	if _, err := stream.Next(); err != nil {
		t.Fatalf("first Next() error = %v", err)
	}
	done, err := stream.Next()
	if err != nil || !done.Done {
		t.Fatalf("delayed done = %+v, %v", done, err)
	}
	stream.AcknowledgeTerminal()
}

// TestStreamOpeningBudgetTimeoutIsNeutral 验证首事件前总预算到期不会计渠道失败。
func TestStreamOpeningBudgetTimeoutIsNeutral(t *testing.T) {
	// 1. 首事件读取时间超过路由打开预算。
	candidate := routeCandidate(27, provider.KindOpenAI, 10, 100)
	fixture := newServiceFixture(t, []provider.RouteCandidate{candidate}, 20*time.Millisecond)
	fixture.chat.openFn = func(
		ctx context.Context,
		_ provider.ResolvedChannel,
		_ ChatRequest,
	) (UpstreamStream, error) {
		return &scriptedStream{
			ctx: ctx,
			steps: []streamStep{
				{
					event: StreamEvent{Bytes: []byte("data: late\n\n")},
					delay: 100 * time.Millisecond,
				},
			},
		}, nil
	}

	// 2. 返回固定超时后熔断仍允许普通许可。
	stream, err := fixture.service.CreateChatCompletionStream(
		context.Background(),
		mustParseChat(t, true),
	)
	if stream != nil || !errors.Is(err, ErrTimeout) {
		t.Fatalf("stream = %+v, error = %v", stream, err)
	}
	acquirePermit(t, fixture.breaker, candidate.ID).Abandon()
}

// TestStreamHoldsHalfOpenPermitUntilTerminalAcknowledgement 验证半开探针等待下游确认终止写入。
func TestStreamHoldsHalfOpenPermitUntilTerminalAcknowledgement(t *testing.T) {
	// 1. 预先打开渠道并推进到半开时间。
	candidate := routeCandidate(28, provider.KindOpenAI, 10, 100)
	fixture := newServiceFixture(t, []provider.RouteCandidate{candidate}, 200*time.Millisecond)
	acquirePermit(t, fixture.breaker, candidate.ID).Failure(FailureHealth)
	fixture.clock.Advance(30 * time.Second)
	fixture.chat.openFn = func(
		ctx context.Context,
		_ provider.ResolvedChannel,
		_ ChatRequest,
	) (UpstreamStream, error) {
		return &scriptedStream{
			ctx: ctx,
			steps: []streamStep{
				{event: StreamEvent{Bytes: []byte("data: [DONE]\n\n"), Done: true}},
			},
		}, nil
	}

	// 2. 预读终止事件尚未由 Next 交付时，其他请求仍不能取得半开许可。
	stream, err := fixture.service.CreateChatCompletionStream(
		context.Background(),
		mustParseChat(t, true),
	)
	if err != nil {
		t.Fatalf("CreateChatCompletionStream() error = %v", err)
	}
	defer stream.Close()
	if _, allowed := fixture.breaker.Acquire(candidate.ID); allowed {
		t.Fatal("half-open permit released before terminal delivery")
	}

	// 3. Next 交付终止事件后仍需等待下游写入确认，不能提前关闭 half-open。
	event, err := stream.Next()
	if err != nil || !event.Done {
		t.Fatalf("terminal event = %+v, %v", event, err)
	}
	if _, allowed := fixture.breaker.Acquire(candidate.ID); allowed {
		t.Fatal("half-open permit released before terminal acknowledgement")
	}

	// 4. HTTP 层确认终止事件已经写入并刷新后，渠道才关闭熔断并允许新请求。
	stream.AcknowledgeTerminal()
	acquirePermit(t, fixture.breaker, candidate.ID).Abandon()
}

// TestStreamCloseBeforeTerminalAcknowledgementAbandonsProbe 验证终止写失败保持中性。
func TestStreamCloseBeforeTerminalAcknowledgementAbandonsProbe(t *testing.T) {
	// 1. 把单个渠道推进到 half-open，并让上游立即返回合法终止事件。
	candidate := routeCandidate(34, provider.KindOpenAI, 10, 100)
	fixture := newServiceFixture(t, []provider.RouteCandidate{candidate}, 200*time.Millisecond)
	acquirePermit(t, fixture.breaker, candidate.ID).Failure(FailureHealth)
	fixture.clock.Advance(30 * time.Second)
	fixture.chat.openFn = func(
		ctx context.Context,
		_ provider.ResolvedChannel,
		_ ChatRequest,
	) (UpstreamStream, error) {
		return &scriptedStream{
			ctx: ctx,
			steps: []streamStep{
				{event: StreamEvent{Bytes: []byte("data: [DONE]\n\n"), Done: true}},
			},
		}, nil
	}

	// 2. 模拟 HTTP 层取得终止事件后写入失败：不确认，直接关闭返回流。
	stream, err := fixture.service.CreateChatCompletionStream(
		context.Background(),
		mustParseChat(t, true),
	)
	if err != nil {
		t.Fatalf("CreateChatCompletionStream() error = %v", err)
	}
	event, err := stream.Next()
	if err != nil || !event.Done {
		t.Fatalf("terminal event = %+v, %v", event, err)
	}
	if err := stream.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	// 3. 未确认的 half-open 探针必须重新进入完整冷却，不能被终止读取提前复位。
	if _, allowed := fixture.breaker.Acquire(candidate.ID); allowed {
		t.Fatal("unacknowledged terminal event closed half-open circuit")
	}
	fixture.clock.Advance(30 * time.Second)
	acquirePermit(t, fixture.breaker, candidate.ID).Abandon()
}

// TestStreamCloseAbandonsWithoutOpeningCircuit 验证下游提前关闭是中性结果。
func TestStreamCloseAbandonsWithoutOpeningCircuit(t *testing.T) {
	// 1. 路由返回普通首事件后由调用方模拟下游写失败并关闭。
	candidate := routeCandidate(29, provider.KindOpenAI, 10, 100)
	fixture := newServiceFixture(t, []provider.RouteCandidate{candidate}, 200*time.Millisecond)
	fixture.chat.openFn = func(
		ctx context.Context,
		_ provider.ResolvedChannel,
		_ ChatRequest,
	) (UpstreamStream, error) {
		return &scriptedStream{
			ctx: ctx,
			steps: []streamStep{
				{event: StreamEvent{Bytes: []byte("data: first\n\n")}},
			},
		}, nil
	}
	stream, err := fixture.service.CreateChatCompletionStream(
		context.Background(),
		mustParseChat(t, true),
	)
	if err != nil {
		t.Fatalf("CreateChatCompletionStream() error = %v", err)
	}
	if _, err := stream.Next(); err != nil {
		t.Fatalf("Next() error = %v", err)
	}
	if err := stream.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	// 2. 阈值一的熔断仍允许新许可，证明下游关闭未计健康失败。
	acquirePermit(t, fixture.breaker, candidate.ID).Abandon()
}

// TestStreamTreatsCredentialResolutionFailureAsAuthentication 验证流打开前的解密失败遵循认证故障转移。
func TestStreamTreatsCredentialResolutionFailureAsAuthentication(t *testing.T) {
	// 1. 首渠道凭据不可用不消耗打开次数，第二渠道仍可返回预读事件。
	candidates := []provider.RouteCandidate{
		routeCandidate(32, provider.KindOpenAI, 10, 100),
		routeCandidate(33, provider.KindOpenAI, 10, 100),
	}
	fixture := newServiceFixture(t, candidates, 200*time.Millisecond)
	fixture.resolver.resolveErrors[candidates[0].ID] =
		provider.ErrCredentialUnavailable
	fixture.chat.openFn = func(
		ctx context.Context,
		_ provider.ResolvedChannel,
		_ ChatRequest,
	) (UpstreamStream, error) {
		return &scriptedStream{
			ctx: ctx,
			steps: []streamStep{
				{event: StreamEvent{Bytes: []byte("data: [DONE]\n\n"), Done: true}},
			},
		}, nil
	}
	stream, err := fixture.service.CreateChatCompletionStream(
		context.Background(),
		mustParseChat(t, true),
	)
	if err != nil {
		t.Fatalf("CreateChatCompletionStream() error = %v", err)
	}
	defer stream.Close()
	event, err := stream.Next()
	if err != nil || !event.Done || len(fixture.chat.openIDs) != 1 {
		t.Fatalf("event = %+v, error = %v, opens = %v", event, err, fixture.chat.openIDs)
	}
	stream.AcknowledgeTerminal()
	if _, allowed := fixture.breaker.Acquire(candidates[0].ID); allowed {
		t.Fatal("credential failure did not open authentication circuit")
	}

	// 2. 所有候选都解密失败时流入口稳定返回认证错误。
	allFailed := newServiceFixture(t, candidates, 200*time.Millisecond)
	for _, candidate := range candidates {
		allFailed.resolver.resolveErrors[candidate.ID] =
			provider.ErrCredentialUnavailable
	}
	stream, err = allFailed.service.CreateChatCompletionStream(
		context.Background(),
		mustParseChat(t, true),
	)
	if stream != nil || !errors.Is(err, ErrAuthentication) {
		t.Fatalf("stream = %+v, error = %v", stream, err)
	}
	if len(allFailed.chat.openIDs) != 0 {
		t.Fatalf("stream adapter calls = %v", allFailed.chat.openIDs)
	}

	// 3. 解析器错误地返回空明文时也必须隔离首渠道，并从第二渠道打开流。
	emptyCredential := newServiceFixture(t, candidates, 200*time.Millisecond)
	firstChannel := emptyCredential.resolver.channels[candidates[0].ID]
	firstChannel.Credential = ""
	emptyCredential.resolver.channels[candidates[0].ID] = firstChannel
	emptyCredential.chat.openFn = func(
		ctx context.Context,
		_ provider.ResolvedChannel,
		_ ChatRequest,
	) (UpstreamStream, error) {
		return &scriptedStream{
			ctx: ctx,
			steps: []streamStep{
				{event: StreamEvent{Bytes: []byte("data: [DONE]\n\n"), Done: true}},
			},
		}, nil
	}
	stream, err = emptyCredential.service.CreateChatCompletionStream(
		context.Background(),
		mustParseChat(t, true),
	)
	if err != nil {
		t.Fatalf("empty credential stream error = %v", err)
	}
	event, err = stream.Next()
	if err != nil || !event.Done ||
		len(emptyCredential.chat.openIDs) != 1 ||
		emptyCredential.chat.openIDs[0] != candidates[1].ID {
		t.Fatalf(
			"event = %+v, error = %v, opens = %v",
			event,
			err,
			emptyCredential.chat.openIDs,
		)
	}
	stream.AcknowledgeTerminal()
	_ = stream.Close()
	if _, allowed := emptyCredential.breaker.Acquire(candidates[0].ID); allowed {
		t.Fatal("empty credential did not open authentication circuit")
	}
}

// TestStreamReturnsNoAvailableChannelBeforeOpening 验证流式空候选使用独立的 503 分类。
func TestStreamReturnsNoAvailableChannelBeforeOpening(t *testing.T) {
	// 1. 没有候选时不得调用流适配器，且错误不与上游 unavailable 混淆。
	fixture := newServiceFixture(t, nil, 200*time.Millisecond)
	stream, err := fixture.service.CreateChatCompletionStream(
		context.Background(),
		mustParseChat(t, true),
	)
	if stream != nil ||
		!errors.Is(err, ErrNoAvailableChannel) ||
		errors.Is(err, ErrUnavailable) {
		t.Fatalf("stream = %+v, error = %v", stream, err)
	}
	if len(fixture.chat.openIDs) != 0 {
		t.Fatalf("stream adapter calls = %v", fixture.chat.openIDs)
	}
}
