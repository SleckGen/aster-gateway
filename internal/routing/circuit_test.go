package routing

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeClock 提供并发安全且可手动推进的熔断器时间。
type fakeClock struct {
	// mu 保护当前时间。
	mu sync.Mutex
	// current 是当前测试时间。
	current time.Time
}

// Now 返回当前假时间。
func (c *fakeClock) Now() time.Time {
	// 1. 返回锁保护下的完整时间值副本。
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.current
}

// Advance 推进假时间。
func (c *fakeClock) Advance(duration time.Duration) {
	// 1. 时间只向前移动，避免测试引入非生产时钟行为。
	c.mu.Lock()
	c.current = c.current.Add(duration)
	c.mu.Unlock()
}

// TestCircuitBreakerTransitionsAndSingleProbe 验证关闭、打开、半开和成功复位。
func TestCircuitBreakerTransitionsAndSingleProbe(t *testing.T) {
	// 1. 两次连续健康失败触发打开。
	clock := &fakeClock{current: time.Unix(100, 0)}
	breaker := newTestCircuit(t, clock, 2)
	channelID := routeCandidate(1, "openai", 0, 1).ID
	first := acquirePermit(t, breaker, channelID)
	first.Failure(FailureHealth)
	second := acquirePermit(t, breaker, channelID)
	second.Failure(FailureHealth)
	if permit, allowed := breaker.Acquire(channelID); allowed || permit != nil {
		t.Fatal("open circuit allowed request")
	}

	// 2. 冷却到期后只有一个半开探针，成功后重新允许普通请求。
	clock.Advance(30 * time.Second)
	probe := acquirePermit(t, breaker, channelID)
	if permit, allowed := breaker.Acquire(channelID); allowed || permit != nil {
		t.Fatal("half-open circuit allowed second probe")
	}
	probe.Success()
	normal := acquirePermit(t, breaker, channelID)
	normal.Abandon()
}

// TestCircuitBreakerAuthenticationRateLimitAndAbandon 验证立即隔离、独立冷却和探针放弃。
func TestCircuitBreakerAuthenticationRateLimitAndAbandon(t *testing.T) {
	// 1. 认证失败不等待普通阈值，直接进入三十秒打开状态。
	clock := &fakeClock{current: time.Unix(200, 0)}
	breaker := newTestCircuit(t, clock, 3)
	authID := routeCandidate(2, "openai", 0, 1).ID
	acquirePermit(t, breaker, authID).Failure(FailureAuthentication)
	clock.Advance(10 * time.Second)
	if _, allowed := breaker.Acquire(authID); allowed {
		t.Fatal("authentication circuit reopened too early")
	}

	// 2. 限流使用十秒冷却；半开探针放弃后恢复同样的完整冷却。
	rateID := routeCandidate(3, "openai", 0, 1).ID
	acquirePermit(t, breaker, rateID).Failure(FailureRateLimited)
	clock.Advance(10 * time.Second)
	probe := acquirePermit(t, breaker, rateID)
	probe.Abandon()
	if _, allowed := breaker.Acquire(rateID); allowed {
		t.Fatal("abandoned half-open probe did not reopen circuit")
	}
	clock.Advance(10 * time.Second)
	acquirePermit(t, breaker, rateID).Success()
}

// TestCircuitBreakerHalfOpenFailureSelectsItsOwnCooldown 验证半开失败不复用旧故障类型的冷却时长。
func TestCircuitBreakerHalfOpenFailureSelectsItsOwnCooldown(t *testing.T) {
	// 1. 限流冷却结束后的健康失败必须改用普通三十秒冷却。
	clock := &fakeClock{current: time.Unix(250, 0)}
	breaker := newTestCircuit(t, clock, 1)
	healthID := routeCandidate(30, "openai", 0, 1).ID
	acquirePermit(t, breaker, healthID).Failure(FailureRateLimited)
	clock.Advance(10 * time.Second)
	acquirePermit(t, breaker, healthID).Failure(FailureHealth)
	clock.Advance(10 * time.Second)
	if _, allowed := breaker.Acquire(healthID); allowed {
		t.Fatal("health failure reused rate-limit cooldown")
	}
	clock.Advance(20 * time.Second)
	acquirePermit(t, breaker, healthID).Abandon()

	// 2. 相同边界也适用于认证失败，只有放弃才沿用此前的限流冷却。
	authID := routeCandidate(31, "openai", 0, 1).ID
	acquirePermit(t, breaker, authID).Failure(FailureRateLimited)
	clock.Advance(10 * time.Second)
	acquirePermit(t, breaker, authID).Failure(FailureAuthentication)
	clock.Advance(10 * time.Second)
	if _, allowed := breaker.Acquire(authID); allowed {
		t.Fatal("authentication failure reused rate-limit cooldown")
	}
	clock.Advance(20 * time.Second)
	acquirePermit(t, breaker, authID).Abandon()
}

// TestCircuitBreakerGenerationRejectsLateResults 验证旧请求迟到结果不能改变新代际状态。
func TestCircuitBreakerGenerationRejectsLateResults(t *testing.T) {
	// 1. 关闭状态同时取得两个普通许可，其中一个失败打开熔断。
	clock := &fakeClock{current: time.Unix(300, 0)}
	breaker := newTestCircuit(t, clock, 1)
	channelID := routeCandidate(4, "openai", 0, 1).ID
	opener := acquirePermit(t, breaker, channelID)
	stale := acquirePermit(t, breaker, channelID)
	opener.Failure(FailureHealth)

	// 2. 半开探针成功关闭后，旧许可的认证失败必须被代际检查忽略。
	clock.Advance(30 * time.Second)
	probe := acquirePermit(t, breaker, channelID)
	probe.Success()
	stale.Failure(FailureAuthentication)
	current := acquirePermit(t, breaker, channelID)
	current.Abandon()
}

// TestCircuitBreakerAllowsOnlyOneConcurrentHalfOpenProbe 验证并发竞争不会产生探针风暴。
func TestCircuitBreakerAllowsOnlyOneConcurrentHalfOpenProbe(t *testing.T) {
	// 1. 先打开熔断并推进到允许半开探针的时间。
	clock := &fakeClock{current: time.Unix(400, 0)}
	breaker := newTestCircuit(t, clock, 1)
	channelID := routeCandidate(5, "openai", 0, 1).ID
	acquirePermit(t, breaker, channelID).Failure(FailureHealth)
	clock.Advance(30 * time.Second)

	// 2. 多个并发请求中必须恰好一个取得许可。
	var allowedCount atomic.Int32
	var probeMu sync.Mutex
	var probe *Permit
	var waitGroup sync.WaitGroup
	for index := 0; index < 64; index++ {
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			current, allowed := breaker.Acquire(channelID)
			if !allowed {
				return
			}
			allowedCount.Add(1)
			probeMu.Lock()
			probe = current
			probeMu.Unlock()
		}()
	}
	waitGroup.Wait()
	if allowedCount.Load() != 1 {
		t.Fatalf("half-open permits = %d, want 1", allowedCount.Load())
	}
	probeMu.Lock()
	if probe == nil {
		probeMu.Unlock()
		t.Fatal("half-open probe is nil")
	}
	probe.Abandon()
	probeMu.Unlock()
}

// newTestCircuit 创建使用标准测试时长的熔断器。
func newTestCircuit(
	t *testing.T,
	clock *fakeClock,
	threshold int,
) *CircuitBreaker {
	// 1. 测试时长分别为普通三十秒和限流十秒。
	t.Helper()
	breaker, err := NewCircuitBreaker(CircuitOptions{
		FailureThreshold:  threshold,
		OpenDuration:      30 * time.Second,
		RateLimitDuration: 10 * time.Second,
		Now:               clock.Now,
	})
	if err != nil {
		t.Fatalf("NewCircuitBreaker() error = %v", err)
	}
	return breaker
}

// acquirePermit 取得测试期望存在的许可。
func acquirePermit(
	t *testing.T,
	breaker *CircuitBreaker,
	channelID string,
) *Permit {
	// 1. 许可不存在时立即终止当前测试。
	t.Helper()
	permit, allowed := breaker.Acquire(channelID)
	if !allowed || permit == nil {
		t.Fatal("Acquire() did not return permit")
	}
	return permit
}
