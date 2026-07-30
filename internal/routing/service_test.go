package routing

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"aster-gateway/internal/provider"
	openaiupstream "aster-gateway/internal/upstream/openai"
)

// fakeChannelResolver 提供确定性候选和按 ID 解析结果。
type fakeChannelResolver struct {
	// mu 保护调用记录和可变错误。
	mu sync.Mutex
	// candidates 按服务商保存候选。
	candidates map[provider.Kind][]provider.RouteCandidate
	// channels 按 ID 保存解析后的渠道。
	channels map[string]provider.ResolvedChannel
	// candidateErr 是候选读取固定失败。
	candidateErr error
	// resolveErrors 按渠道 ID 保存解析失败。
	resolveErrors map[string]error
	// resolvedIDs 记录实际解析顺序。
	resolvedIDs []string
}

// RouteCandidates 返回指定服务商候选的独立副本。
func (r *fakeChannelResolver) RouteCandidates(
	ctx context.Context,
	kind provider.Kind,
) ([]provider.RouteCandidate, error) {
	// 1. 上下文结束和注入错误优先。
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.candidateErr != nil {
		return nil, r.candidateErr
	}
	return append([]provider.RouteCandidate(nil), r.candidates[kind]...), nil
}

// ResolveForKind 返回仍启用且服务商匹配的测试渠道。
func (r *fakeChannelResolver) ResolveForKind(
	ctx context.Context,
	id string,
	kind provider.Kind,
) (provider.ResolvedChannel, error) {
	// 1. 上下文结束时不读取测试渠道。
	if err := ctx.Err(); err != nil {
		return provider.ResolvedChannel{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resolvedIDs = append(r.resolvedIDs, id)
	if err := r.resolveErrors[id]; err != nil {
		return provider.ResolvedChannel{}, err
	}
	channel, exists := r.channels[id]
	if !exists {
		return provider.ResolvedChannel{}, provider.ErrChannelNotFound
	}
	if channel.Channel.Provider != kind {
		return provider.ResolvedChannel{}, provider.ErrProviderOperationUnsupported
	}
	return channel, nil
}

// fakeChatAdapter 使用可注入函数实现统一聊天适配器。
type fakeChatAdapter struct {
	// mu 保护调用顺序。
	mu sync.Mutex
	// completeFn 执行非流式测试调用。
	completeFn func(
		context.Context,
		provider.ResolvedChannel,
		ChatRequest,
	) ([]byte, error)
	// openFn 执行流式测试打开。
	openFn func(
		context.Context,
		provider.ResolvedChannel,
		ChatRequest,
	) (UpstreamStream, error)
	// completeIDs 记录非流式渠道调用顺序。
	completeIDs []string
	// openIDs 记录流式渠道打开顺序。
	openIDs []string
}

// Complete 记录渠道后执行注入函数。
func (a *fakeChatAdapter) Complete(
	ctx context.Context,
	channel provider.ResolvedChannel,
	request ChatRequest,
) ([]byte, error) {
	// 1. 调用记录不包含凭据或请求正文。
	a.mu.Lock()
	a.completeIDs = append(a.completeIDs, channel.Channel.ID)
	a.mu.Unlock()
	if a.completeFn == nil {
		return nil, newError(ErrInternal, "")
	}
	return a.completeFn(ctx, channel, request)
}

// OpenStream 记录渠道后执行注入函数。
func (a *fakeChatAdapter) OpenStream(
	ctx context.Context,
	channel provider.ResolvedChannel,
	request ChatRequest,
) (UpstreamStream, error) {
	// 1. 调用记录不包含凭据或请求正文。
	a.mu.Lock()
	a.openIDs = append(a.openIDs, channel.Channel.ID)
	a.mu.Unlock()
	if a.openFn == nil {
		return nil, newError(ErrInternal, "")
	}
	return a.openFn(ctx, channel, request)
}

// fakeResponseAdapter 使用可注入函数实现 Responses 适配器。
type fakeResponseAdapter struct {
	// completeFn 执行非流式测试调用。
	completeFn func(
		context.Context,
		provider.ResolvedChannel,
		openaiupstream.ResponseRequest,
	) ([]byte, error)
	// openFn 执行流式测试打开。
	openFn func(
		context.Context,
		provider.ResolvedChannel,
		openaiupstream.ResponseRequest,
	) (UpstreamStream, error)
	// completeIDs 记录非流式调用顺序。
	completeIDs []string
}

// Complete 记录渠道后执行注入函数。
func (a *fakeResponseAdapter) Complete(
	ctx context.Context,
	channel provider.ResolvedChannel,
	request openaiupstream.ResponseRequest,
) ([]byte, error) {
	// 1. 测试只记录公开渠道 ID。
	a.completeIDs = append(a.completeIDs, channel.Channel.ID)
	if a.completeFn == nil {
		return nil, newError(ErrInternal, "")
	}
	return a.completeFn(ctx, channel, request)
}

// OpenStream 执行注入的 Responses 流式打开。
func (a *fakeResponseAdapter) OpenStream(
	ctx context.Context,
	channel provider.ResolvedChannel,
	request openaiupstream.ResponseRequest,
) (UpstreamStream, error) {
	// 1. 流式测试由调用点自行记录需要的渠道。
	if a.openFn == nil {
		return nil, newError(ErrInternal, "")
	}
	return a.openFn(ctx, channel, request)
}

// serviceFixture 保存路由服务测试需要检查的依赖。
type serviceFixture struct {
	// service 是被测路由服务。
	service *Service
	// resolver 是候选与解析测试替身。
	resolver *fakeChannelResolver
	// chat 是聊天测试适配器。
	chat *fakeChatAdapter
	// responses 是 Responses 测试适配器。
	responses *fakeResponseAdapter
	// breaker 是被测服务共享的熔断器。
	breaker *CircuitBreaker
	// clock 是熔断器假时钟。
	clock *fakeClock
}

// TestNewServiceValidatesTotalTimeoutRange 验证总预算与配置契约使用相同闭区间。
func TestNewServiceValidatesTotalTimeoutRange(t *testing.T) {
	// 1. 构造所有有效依赖，使结果只由总预算边界决定。
	selector, err := NewSelector(&fixedTicketSource{})
	if err != nil {
		t.Fatalf("NewSelector() error = %v", err)
	}
	clock := &fakeClock{current: time.Unix(900, 0)}
	breaker := newTestCircuit(t, clock, 1)
	adapter := &fakeChatAdapter{}
	responses := &fakeResponseAdapter{}
	options := ServiceOptions{
		Channels: &fakeChannelResolver{
			candidates:    make(map[provider.Kind][]provider.RouteCandidate),
			channels:      make(map[string]provider.ResolvedChannel),
			resolveErrors: make(map[string]error),
		},
		Selector:    selector,
		Circuit:     breaker,
		OpenAI:      adapter,
		Anthropic:   adapter,
		Gemini:      adapter,
		Responses:   responses,
		MaxAttempts: 2,
	}

	// 2. 一秒与五分钟边界有效，边界外时长在启动阶段失败。
	tests := []struct {
		// name 是子测试名称。
		name string
		// timeout 是待校验总预算。
		timeout time.Duration
		// valid 表示构造是否应成功。
		valid bool
	}{
		{name: "below minimum", timeout: time.Second - 1},
		{name: "minimum", timeout: time.Second, valid: true},
		{name: "maximum", timeout: 5 * time.Minute, valid: true},
		{name: "above maximum", timeout: 5*time.Minute + 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			options.TotalTimeout = test.timeout
			service, createErr := NewService(options)
			if test.valid && (createErr != nil || service == nil) {
				t.Fatalf("NewService() = %+v, %v", service, createErr)
			}
			if !test.valid &&
				(service != nil || !errors.Is(createErr, ErrInternal)) {
				t.Fatalf("NewService() = %+v, %v", service, createErr)
			}
		})
	}
}

// TestServiceRetriesChatOnDifferentChannel 验证非流式聊天只切换到未尝试渠道。
func TestServiceRetriesChatOnDifferentChannel(t *testing.T) {
	// 1. 第一个渠道返回 503，不可用错误允许立即切换第二渠道。
	candidates := []provider.RouteCandidate{
		routeCandidate(1, provider.KindOpenAI, 10, 100),
		routeCandidate(2, provider.KindOpenAI, 10, 100),
	}
	fixture := newServiceFixture(t, candidates, 200*time.Millisecond)
	fixture.chat.completeFn = func(
		_ context.Context,
		channel provider.ResolvedChannel,
		_ ChatRequest,
	) ([]byte, error) {
		if channel.Channel.ID == candidates[0].ID {
			return nil, &openaiupstream.Error{
				Kind:       openaiupstream.ErrUnavailable,
				StatusCode: 503,
			}
		}
		return []byte(`{"ok":true}`), nil
	}
	request := mustParseChat(t, false)

	// 2. 结果来自第二渠道，调用顺序中没有重复 ID。
	response, err := fixture.service.CreateChatCompletion(context.Background(), request)
	if err != nil {
		t.Fatalf("CreateChatCompletion() error = %v", err)
	}
	if string(response) != `{"ok":true}` {
		t.Fatalf("response = %s", response)
	}
	if len(fixture.chat.completeIDs) != 2 ||
		fixture.chat.completeIDs[0] != candidates[0].ID ||
		fixture.chat.completeIDs[1] != candidates[1].ID {
		t.Fatalf("complete IDs = %v", fixture.chat.completeIDs)
	}
}

// TestServiceStopsOnProviderRequestRejection 验证普通 4xx 不切换且复位渠道健康。
func TestServiceStopsOnProviderRequestRejection(t *testing.T) {
	// 1. 首渠道的普通 400 必须统一为请求拒绝。
	candidates := []provider.RouteCandidate{
		routeCandidate(3, provider.KindOpenAI, 10, 100),
		routeCandidate(4, provider.KindOpenAI, 10, 100),
	}
	fixture := newServiceFixture(t, candidates, 200*time.Millisecond)
	fixture.chat.completeFn = func(
		context.Context,
		provider.ResolvedChannel,
		ChatRequest,
	) ([]byte, error) {
		return nil, &openaiupstream.Error{
			Kind:       openaiupstream.ErrInvalidResponse,
			StatusCode: 400,
		}
	}

	// 2. 不可切换错误只调用一次，且普通成功许可仍可再次取得。
	_, err := fixture.service.CreateChatCompletion(
		context.Background(),
		mustParseChat(t, false),
	)
	if !errors.Is(err, ErrProviderRejected) {
		t.Fatalf("CreateChatCompletion() error = %v", err)
	}
	if len(fixture.chat.completeIDs) != 1 {
		t.Fatalf("complete calls = %v", fixture.chat.completeIDs)
	}
	permit := acquirePermit(t, fixture.breaker, candidates[0].ID)
	permit.Abandon()
}

// TestServiceRoutesResponsesAcrossOpenAIChannels 验证 Responses 使用相同多渠道编排。
func TestServiceRoutesResponsesAcrossOpenAIChannels(t *testing.T) {
	// 1. 第一个 OpenAI 渠道限流后切换第二渠道。
	candidates := []provider.RouteCandidate{
		routeCandidate(5, provider.KindOpenAI, 10, 100),
		routeCandidate(6, provider.KindOpenAI, 10, 100),
	}
	fixture := newServiceFixture(t, candidates, 200*time.Millisecond)
	fixture.responses.completeFn = func(
		_ context.Context,
		channel provider.ResolvedChannel,
		_ openaiupstream.ResponseRequest,
	) ([]byte, error) {
		if channel.Channel.ID == candidates[0].ID {
			return nil, &openaiupstream.Error{
				Kind:       openaiupstream.ErrRateLimited,
				StatusCode: 429,
			}
		}
		return []byte(`{"id":"resp_test"}`), nil
	}
	request, err := openaiupstream.ParseResponseRequest([]byte(
		`{"model":"gpt-test","input":"hi"}`,
	))
	if err != nil {
		t.Fatalf("ParseResponseRequest() error = %v", err)
	}

	// 2. Responses 成功结果与渠道顺序必须符合聊天相同边界。
	response, err := fixture.service.CreateResponse(context.Background(), request)
	if err != nil {
		t.Fatalf("CreateResponse() error = %v", err)
	}
	if string(response) != `{"id":"resp_test"}` ||
		len(fixture.responses.completeIDs) != 2 {
		t.Fatalf(
			"response = %s, calls = %v",
			response,
			fixture.responses.completeIDs,
		)
	}
}

// TestServiceMakesFinalFailureIndependentOfWeightedOrder 验证混合可切换失败统一收敛为不可用。
func TestServiceMakesFinalFailureIndependentOfWeightedOrder(t *testing.T) {
	// 1. 两个渠道分别返回超时和限流。
	candidates := []provider.RouteCandidate{
		routeCandidate(7, provider.KindOpenAI, 10, 100),
		routeCandidate(8, provider.KindOpenAI, 10, 100),
	}
	fixture := newServiceFixture(t, candidates, 200*time.Millisecond)
	fixture.chat.completeFn = func(
		_ context.Context,
		channel provider.ResolvedChannel,
		_ ChatRequest,
	) ([]byte, error) {
		if channel.Channel.ID == candidates[0].ID {
			return nil, &openaiupstream.Error{Kind: openaiupstream.ErrTimeout}
		}
		return nil, &openaiupstream.Error{
			Kind:       openaiupstream.ErrRateLimited,
			StatusCode: 429,
		}
	}

	// 2. 不同分类不能由随机先后决定公共错误。
	_, err := fixture.service.CreateChatCompletion(
		context.Background(),
		mustParseChat(t, false),
	)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("mixed failure error = %v", err)
	}
}

// TestServiceHonorsTotalBudgetWithoutCircuitFailure 验证总预算耗尽停止尝试且保持熔断中性。
func TestServiceHonorsTotalBudgetWithoutCircuitFailure(t *testing.T) {
	// 1. 唯一调用等待共享上下文结束。
	candidate := routeCandidate(9, provider.KindOpenAI, 10, 100)
	fixture := newServiceFixture(t, []provider.RouteCandidate{candidate}, 20*time.Millisecond)
	fixture.chat.completeFn = func(
		ctx context.Context,
		_ provider.ResolvedChannel,
		_ ChatRequest,
	) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}

	// 2. 返回路由超时后渠道仍处于关闭状态，可以取得普通许可。
	_, err := fixture.service.CreateChatCompletion(
		context.Background(),
		mustParseChat(t, false),
	)
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("budget error = %v", err)
	}
	acquirePermit(t, fixture.breaker, candidate.ID).Abandon()
}

// TestServiceFailsClosedWhenSelectorRandomnessFails 验证随机源失败前不会解密或调用渠道。
func TestServiceFailsClosedWhenSelectorRandomnessFails(t *testing.T) {
	// 1. 使用正常依赖创建服务后替换为固定失败选择器。
	candidate := routeCandidate(10, provider.KindOpenAI, 10, 100)
	fixture := newServiceFixture(t, []provider.RouteCandidate{candidate}, 100*time.Millisecond)
	selector, err := NewSelector(&fixedTicketSource{err: errors.New("rng unavailable")})
	if err != nil {
		t.Fatalf("NewSelector() error = %v", err)
	}
	fixture.service.selector = selector
	fixture.chat.completeFn = func(
		context.Context,
		provider.ResolvedChannel,
		ChatRequest,
	) ([]byte, error) {
		t.Fatal("adapter called after random failure")
		return nil, nil
	}

	// 2. 失败必须脱敏为内部错误，且没有解析或调用记录。
	_, err = fixture.service.CreateChatCompletion(
		context.Background(),
		mustParseChat(t, false),
	)
	if !errors.Is(err, ErrInternal) {
		t.Fatalf("random error = %v", err)
	}
	if len(fixture.resolver.resolvedIDs) != 0 ||
		len(fixture.chat.completeIDs) != 0 {
		t.Fatalf(
			"resolved = %v, complete = %v",
			fixture.resolver.resolvedIDs,
			fixture.chat.completeIDs,
		)
	}
}

// TestServiceRejectsCrossProviderCandidateMetadata 验证仓储协议污染在解密前失败关闭。
func TestServiceRejectsCrossProviderCandidateMetadata(t *testing.T) {
	// 1. 模拟 OpenAI 候选查询错误返回一个结构合法但属于 Anthropic 的渠道。
	candidate := routeCandidate(14, provider.KindAnthropic, 10, 100)
	fixture := newServiceFixture(
		t,
		[]provider.RouteCandidate{candidate},
		200*time.Millisecond,
	)
	fixture.resolver.candidates[provider.KindOpenAI] =
		[]provider.RouteCandidate{candidate}

	// 2. 路由必须返回内部错误，且不得解析凭据或调用任何适配器。
	_, err := fixture.service.CreateChatCompletion(
		context.Background(),
		mustParseChat(t, false),
	)
	if !errors.Is(err, ErrInternal) {
		t.Fatalf("cross-provider candidate error = %v", err)
	}
	if len(fixture.resolver.resolvedIDs) != 0 ||
		len(fixture.chat.completeIDs) != 0 {
		t.Fatalf(
			"resolved = %v, complete = %v",
			fixture.resolver.resolvedIDs,
			fixture.chat.completeIDs,
		)
	}
}

// TestServiceTreatsCredentialResolutionFailureAsAuthentication 验证解密失败切换渠道且不消耗上游尝试。
func TestServiceTreatsCredentialResolutionFailureAsAuthentication(t *testing.T) {
	// 1. 首渠道凭据不可用时立即打开其认证熔断，并继续解析第二渠道。
	candidates := []provider.RouteCandidate{
		routeCandidate(11, provider.KindOpenAI, 10, 100),
		routeCandidate(12, provider.KindOpenAI, 10, 100),
	}
	fixture := newServiceFixture(t, candidates, 200*time.Millisecond)
	fixture.resolver.resolveErrors[candidates[0].ID] = provider.ErrCredentialUnavailable
	fixture.chat.completeFn = func(
		context.Context,
		provider.ResolvedChannel,
		ChatRequest,
	) ([]byte, error) {
		return []byte(`{"ok":true}`), nil
	}
	response, err := fixture.service.CreateChatCompletion(
		context.Background(),
		mustParseChat(t, false),
	)
	if err != nil || string(response) != `{"ok":true}` {
		t.Fatalf("response = %s, error = %v", response, err)
	}
	if len(fixture.chat.completeIDs) != 1 ||
		fixture.chat.completeIDs[0] != candidates[1].ID {
		t.Fatalf("complete IDs = %v", fixture.chat.completeIDs)
	}
	if _, allowed := fixture.breaker.Acquire(candidates[0].ID); allowed {
		t.Fatal("credential failure did not open authentication circuit")
	}

	// 2. 所有候选都解密失败时，即使没有真实上游调用也返回认证错误。
	allFailed := newServiceFixture(t, candidates, 200*time.Millisecond)
	for _, candidate := range candidates {
		allFailed.resolver.resolveErrors[candidate.ID] =
			provider.ErrCredentialUnavailable
	}
	_, err = allFailed.service.CreateChatCompletion(
		context.Background(),
		mustParseChat(t, false),
	)
	if !errors.Is(err, ErrAuthentication) {
		t.Fatalf("all credential failures error = %v", err)
	}
	if len(allFailed.chat.completeIDs) != 0 {
		t.Fatalf("adapter calls = %v", allFailed.chat.completeIDs)
	}

	// 3. 即使解析器错误地以 nil 错误返回空明文，路由仍按认证故障隔离并切换。
	emptyCredential := newServiceFixture(t, candidates, 200*time.Millisecond)
	firstChannel := emptyCredential.resolver.channels[candidates[0].ID]
	firstChannel.Credential = ""
	emptyCredential.resolver.channels[candidates[0].ID] = firstChannel
	emptyCredential.chat.completeFn = func(
		context.Context,
		provider.ResolvedChannel,
		ChatRequest,
	) ([]byte, error) {
		return []byte(`{"ok":true}`), nil
	}
	response, err = emptyCredential.service.CreateChatCompletion(
		context.Background(),
		mustParseChat(t, false),
	)
	if err != nil || string(response) != `{"ok":true}` {
		t.Fatalf("empty credential response = %s, error = %v", response, err)
	}
	if len(emptyCredential.chat.completeIDs) != 1 ||
		emptyCredential.chat.completeIDs[0] != candidates[1].ID {
		t.Fatalf(
			"empty credential adapter calls = %v",
			emptyCredential.chat.completeIDs,
		)
	}
	if _, allowed := emptyCredential.breaker.Acquire(candidates[0].ID); allowed {
		t.Fatal("empty credential did not open authentication circuit")
	}
}

// TestServiceDistinguishesNoChannelFromUpstreamUnavailable 验证 503 候选耗尽与 502 上游故障分类分离。
func TestServiceDistinguishesNoChannelFromUpstreamUnavailable(t *testing.T) {
	// 1. 空候选与存储层明确报告无启用渠道都返回无可用渠道。
	empty := newServiceFixture(t, nil, 200*time.Millisecond)
	_, err := empty.service.CreateChatCompletion(
		context.Background(),
		mustParseChat(t, false),
	)
	if !errors.Is(err, ErrNoAvailableChannel) {
		t.Fatalf("empty candidates error = %v", err)
	}
	empty.resolver.candidateErr = provider.ErrNoActiveChannel
	_, err = empty.service.CreateChatCompletion(
		context.Background(),
		mustParseChat(t, false),
	)
	if !errors.Is(err, ErrNoAvailableChannel) {
		t.Fatalf("no active channel error = %v", err)
	}

	// 2. 已经真正调用上游后的不可用仍保留独立的上游故障分类。
	candidate := routeCandidate(13, provider.KindOpenAI, 10, 100)
	failed := newServiceFixture(
		t,
		[]provider.RouteCandidate{candidate},
		200*time.Millisecond,
	)
	failed.chat.completeFn = func(
		context.Context,
		provider.ResolvedChannel,
		ChatRequest,
	) ([]byte, error) {
		return nil, &openaiupstream.Error{Kind: openaiupstream.ErrUnavailable}
	}
	_, err = failed.service.CreateChatCompletion(
		context.Background(),
		mustParseChat(t, false),
	)
	if !errors.Is(err, ErrUnavailable) ||
		errors.Is(err, ErrNoAvailableChannel) {
		t.Fatalf("upstream unavailable error = %v", err)
	}

	// 3. 首次健康失败打开唯一渠道后，下一次请求是全熔断的无可用渠道。
	_, err = failed.service.CreateChatCompletion(
		context.Background(),
		mustParseChat(t, false),
	)
	if !errors.Is(err, ErrNoAvailableChannel) {
		t.Fatalf("all circuits open error = %v", err)
	}
	if len(failed.chat.completeIDs) != 1 {
		t.Fatalf("adapter calls after open circuit = %v", failed.chat.completeIDs)
	}
}

// newServiceFixture 创建完整且可检查的测试路由服务。
func newServiceFixture(
	t *testing.T,
	candidates []provider.RouteCandidate,
	totalTimeout time.Duration,
) *serviceFixture {
	// 1. 为每个候选构造服务商匹配的启用解析渠道。
	t.Helper()
	resolver := &fakeChannelResolver{
		candidates:    make(map[provider.Kind][]provider.RouteCandidate),
		channels:      make(map[string]provider.ResolvedChannel),
		resolveErrors: make(map[string]error),
	}
	for _, candidate := range candidates {
		resolver.candidates[candidate.Provider] = append(
			resolver.candidates[candidate.Provider],
			candidate,
		)
		resolver.channels[candidate.ID] = provider.ResolvedChannel{
			Channel: provider.Channel{
				ID:       candidate.ID,
				Provider: candidate.Provider,
				Status:   provider.StatusActive,
				Priority: candidate.Priority,
				Weight:   candidate.Weight,
			},
			Credential: "test-secret",
		}
	}

	// 2. 固定零票据按 ID 稳定选择，熔断阈值一便于测试观察失败状态。
	selector, err := NewSelector(&fixedTicketSource{})
	if err != nil {
		t.Fatalf("NewSelector() error = %v", err)
	}
	clock := &fakeClock{current: time.Unix(1000, 0)}
	breaker := newTestCircuit(t, clock, 1)
	chat := &fakeChatAdapter{}
	responses := &fakeResponseAdapter{}
	constructorTimeout := totalTimeout
	if constructorTimeout < time.Second {
		constructorTimeout = time.Second
	}
	service, err := NewService(ServiceOptions{
		Channels:     resolver,
		Selector:     selector,
		Circuit:      breaker,
		OpenAI:       chat,
		Anthropic:    chat,
		Gemini:       chat,
		Responses:    responses,
		MaxAttempts:  2,
		TotalTimeout: constructorTimeout,
	})
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	// 3. 小于生产配置下限的时长只用于快速验证预算状态机。
	service.totalTimeout = totalTimeout
	return &serviceFixture{
		service:   service,
		resolver:  resolver,
		chat:      chat,
		responses: responses,
		breaker:   breaker,
		clock:     clock,
	}
}

// mustParseChat 构造 OpenAI 测试聊天请求。
func mustParseChat(t *testing.T, stream bool) ChatRequest {
	// 1. stream 字段使用固定 JSON 文本，避免测试直接构造受保护请求。
	t.Helper()
	streamValue := "false"
	if stream {
		streamValue = "true"
	}
	request, err := ParseChatRequest([]byte(
		`{"model":"gpt-test","messages":[{"role":"user","content":"hi"}],` +
			`"stream":` + streamValue + `}`,
	))
	if err != nil {
		t.Fatalf("ParseChatRequest() error = %v", err)
	}
	return request
}
