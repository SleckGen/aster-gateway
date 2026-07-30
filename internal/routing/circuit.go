package routing

import (
	"strings"
	"sync"
	"time"
)

// FailureKind 描述一次渠道失败对熔断状态的影响。
type FailureKind uint8

// 熔断失败类型分别覆盖累计健康故障、认证隔离和独立限流冷却。
const (
	// FailureHealth 表示超时、不可用、过载、协议错误或异常断流。
	FailureHealth FailureKind = iota + 1
	// FailureAuthentication 表示渠道凭据或权限失败，应立即打开熔断。
	FailureAuthentication
	// FailureRateLimited 表示上游限流，应使用独立冷却且不增加普通失败计数。
	FailureRateLimited
)

// CircuitOptions 描述进程内熔断器的确定性配置。
type CircuitOptions struct {
	// FailureThreshold 是关闭状态允许的连续健康失败次数。
	FailureThreshold int
	// OpenDuration 是普通故障与认证失败的打开时长。
	OpenDuration time.Duration
	// RateLimitDuration 是限流使用的独立冷却时长。
	RateLimitDuration time.Duration
	// Now 提供当前时间；空值使用 time.Now。
	Now func() time.Time
}

// circuitMode 表示单个渠道当前的内部熔断状态。
type circuitMode uint8

// 熔断器只在获取许可时惰性地从打开状态进入半开。
const (
	// circuitClosed 允许普通并发请求。
	circuitClosed circuitMode = iota
	// circuitOpen 在冷却期内拒绝请求。
	circuitOpen
	// circuitHalfOpen 表示唯一探针已经取得许可。
	circuitHalfOpen
)

// circuitState 保存一个渠道的连续失败、冷却和代际状态。
type circuitState struct {
	// mode 是当前关闭、打开或半开状态。
	mode circuitMode
	// consecutiveFailures 是关闭状态累计的健康失败数。
	consecutiveFailures int
	// openUntil 是当前冷却周期的结束时间。
	openUntil time.Time
	// reopenDuration 是半开探针放弃时恢复的冷却时长。
	reopenDuration time.Duration
	// generation 隔离打开前取得的迟到许可。
	generation uint64
}

// CircuitBreaker 使用互斥锁管理按渠道 ID 隔离的内存状态。
type CircuitBreaker struct {
	// mu 保护配置以外的全部渠道状态。
	mu sync.Mutex
	// states 按不敏感渠道 ID 保存状态。
	states map[string]*circuitState
	// failureThreshold 是触发普通打开状态的连续失败阈值。
	failureThreshold int
	// openDuration 是健康故障、认证失败及普通半开放弃的冷却时长。
	openDuration time.Duration
	// rateLimitDuration 是限流冷却时长。
	rateLimitDuration time.Duration
	// now 提供可注入的当前时间。
	now func() time.Time
}

// NewCircuitBreaker 校验配置并创建不启动后台协程的熔断器。
func NewCircuitBreaker(options CircuitOptions) (*CircuitBreaker, error) {
	// 1. 配置范围与公开环境变量契约一致，非法值在服务启动阶段失败。
	if options.FailureThreshold < 1 ||
		options.FailureThreshold > 20 ||
		options.OpenDuration < time.Second ||
		options.OpenDuration > 10*time.Minute ||
		options.RateLimitDuration < time.Second ||
		options.RateLimitDuration > 10*time.Minute {
		return nil, newError(ErrInternal, "")
	}

	// 2. 空时钟使用标准实现，测试可注入完全受控的假时钟。
	now := options.Now
	if now == nil {
		now = time.Now
	}
	return &CircuitBreaker{
		states:            make(map[string]*circuitState),
		failureThreshold:  options.FailureThreshold,
		openDuration:      options.OpenDuration,
		rateLimitDuration: options.RateLimitDuration,
		now:               now,
	}, nil
}

// Permit 表示一次必须且只能终结一次的渠道调用许可。
type Permit struct {
	// breaker 是许可所属的熔断器。
	breaker *CircuitBreaker
	// channelID 是许可绑定的渠道。
	channelID string
	// generation 是获取许可时观察到的渠道代际。
	generation uint64
	// once 保证 Success、Failure 与 Abandon 只有首个调用生效。
	once sync.Once
}

// Acquire 尝试为渠道取得普通调用或唯一半开探针许可。
func (b *CircuitBreaker) Acquire(channelID string) (*Permit, bool) {
	// 1. 空熔断器或非法渠道 ID 必须拒绝，不能创建无法回收的状态。
	if b == nil || strings.TrimSpace(channelID) == "" || b.now == nil {
		return nil, false
	}

	// 2. 在锁内惰性创建关闭状态，并读取单一当前时间快照。
	b.mu.Lock()
	defer b.mu.Unlock()
	state := b.states[channelID]
	if state == nil {
		state = &circuitState{
			mode:           circuitClosed,
			generation:     1,
			reopenDuration: b.openDuration,
		}
		b.states[channelID] = state
	}
	now := b.now()

	// 3. 打开状态只有冷却到期的首个请求可以转为半开探针。
	switch state.mode {
	case circuitOpen:
		if now.Before(state.openUntil) {
			return nil, false
		}
		state.mode = circuitHalfOpen
	case circuitHalfOpen:
		return nil, false
	case circuitClosed:
		// 关闭状态允许多个并发普通许可共享当前代际。
	default:
		return nil, false
	}

	return &Permit{
		breaker:    b,
		channelID:  channelID,
		generation: state.generation,
	}, true
}

// Success 报告完整成功或证明渠道可达的普通上游拒绝。
func (p *Permit) Success() {
	// 1. 只有首个终结调用可以更新状态。
	if p == nil {
		return
	}
	p.once.Do(func() {
		p.breaker.finishPermit(p, permitSuccess, 0)
	})
}

// Failure 按认证、限流或健康故障策略报告渠道失败。
func (p *Permit) Failure(kind FailureKind) {
	// 1. 非法失败类型按中性放弃处理，避免意外打开渠道。
	if p == nil {
		return
	}
	p.once.Do(func() {
		if kind != FailureHealth &&
			kind != FailureAuthentication &&
			kind != FailureRateLimited {
			p.breaker.finishPermit(p, permitAbandon, 0)
			return
		}
		p.breaker.finishPermit(p, permitFailure, kind)
	})
}

// Abandon 报告取消、并发停用、下游写失败或其他中性提前退出。
func (p *Permit) Abandon() {
	// 1. 普通许可不改变状态，半开探针则恢复一个完整冷却周期。
	if p == nil {
		return
	}
	p.once.Do(func() {
		p.breaker.finishPermit(p, permitAbandon, 0)
	})
}

// permitResult 表示许可的三个互斥终结路径。
type permitResult uint8

// 许可结果只供熔断器内部状态机使用。
const (
	// permitSuccess 表示完整成功。
	permitSuccess permitResult = iota + 1
	// permitFailure 表示具有熔断影响的失败。
	permitFailure
	// permitAbandon 表示中性退出。
	permitAbandon
)

// finishPermit 在锁内应用仍属于当前代际的许可结果。
func (b *CircuitBreaker) finishPermit(
	permit *Permit,
	result permitResult,
	failureKind FailureKind,
) {
	// 1. 空依赖或已经不存在的状态不再产生副作用。
	if b == nil || permit == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	state := b.states[permit.channelID]
	if state == nil || state.generation != permit.generation {
		return
	}

	// 2. 成功关闭半开状态并递增代际，关闭状态成功清零连续失败。
	if result == permitSuccess {
		if state.mode == circuitHalfOpen {
			state.generation++
			state.mode = circuitClosed
			state.openUntil = time.Time{}
		}
		if state.mode == circuitClosed {
			state.consecutiveFailures = 0
			state.reopenDuration = b.openDuration
		}
		return
	}

	// 3. 半开探针的失败或放弃都必须重新打开，防止并发探针风暴。
	if state.mode == circuitHalfOpen {
		duration := state.reopenDuration
		if result == permitFailure {
			switch failureKind {
			case FailureRateLimited:
				duration = b.rateLimitDuration
			case FailureAuthentication, FailureHealth:
				duration = b.openDuration
			}
		}
		if duration <= 0 {
			duration = b.openDuration
		}
		b.openState(state, duration)
		return
	}

	// 4. 普通许可放弃不代表渠道健康变化。
	if result == permitAbandon || state.mode != circuitClosed {
		return
	}

	// 5. 认证与限流立即打开；限流不会增加普通连续失败计数。
	switch failureKind {
	case FailureAuthentication:
		b.openState(state, b.openDuration)
	case FailureRateLimited:
		b.openState(state, b.rateLimitDuration)
	case FailureHealth:
		state.consecutiveFailures++
		if state.consecutiveFailures >= b.failureThreshold {
			b.openState(state, b.openDuration)
		}
	}
}

// openState 进入新的打开代际并设置冷却结束时间。
func (b *CircuitBreaker) openState(state *circuitState, duration time.Duration) {
	// 1. 每次打开都递增代际，使此前取得的并发许可全部失效。
	state.generation++
	state.mode = circuitOpen
	state.openUntil = b.now().Add(duration)
	state.reopenDuration = duration
}
