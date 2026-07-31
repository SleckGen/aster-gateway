package abuse

import (
	"strings"
	"sync"
	"testing"
	"time"
)

// testClock 为固定窗口测试提供可控当前时间。
type testClock struct {
	// current 是下一次 Now 返回的时间。
	current time.Time
}

// Now 返回当前测试时间。
func (c *testClock) Now() time.Time {
	return c.current
}

// TestFixedWindowLimiterLifecycle 验证窗口计数、重试时间、重置和滚动行为。
func TestFixedWindowLimiterLifecycle(t *testing.T) {
	// Arrange：创建每十秒允许两次的可控限制器。
	clock := &testClock{current: time.Unix(100, 0)}
	limiter, err := NewFixedWindowLimiter(FixedWindowOptions{
		Limit: 2, Window: 10 * time.Second, MaxKeys: 2, Now: clock.Now,
	})
	if err != nil {
		t.Fatalf("NewFixedWindowLimiter() error = %v", err)
	}

	// Act / Assert：前两次放行，第三次拒绝并返回剩余窗口。
	if !limiter.Allow("alpha").Allowed || !limiter.Allow("alpha").Allowed {
		t.Fatal("first two requests were not allowed")
	}
	decision := limiter.Allow("alpha")
	if decision.Allowed || decision.RetryAfter != 10*time.Second {
		t.Fatalf("third decision = %+v", decision)
	}

	// Reset 立即恢复预算；窗口结束后同样建立全新计数。
	limiter.Reset("alpha")
	if !limiter.Allow("alpha").Allowed {
		t.Fatal("request after Reset() was rejected")
	}
	clock.current = clock.current.Add(11 * time.Second)
	if !limiter.Allow("alpha").Allowed {
		t.Fatal("request after window rollover was rejected")
	}
}

// TestFixedWindowLimiterBoundsTrackedKeys 验证键空间满载时拒绝新键并清理过期项。
func TestFixedWindowLimiterBoundsTrackedKeys(t *testing.T) {
	// Arrange：限制器最多跟踪两个活动键。
	clock := &testClock{current: time.Unix(200, 0)}
	limiter, err := NewFixedWindowLimiter(FixedWindowOptions{
		Limit: 1, Window: time.Minute, MaxKeys: 2, Now: clock.Now,
	})
	if err != nil {
		t.Fatalf("NewFixedWindowLimiter() error = %v", err)
	}
	_ = limiter.Allow("one")
	_ = limiter.Allow("two")

	// 容量耗尽采用拒绝优先；已有窗口过期后新键可以复用槽位。
	if decision := limiter.Allow("three"); decision.Allowed || decision.RetryAfter != time.Minute {
		t.Fatalf("full-key decision = %+v", decision)
	}
	clock.current = clock.current.Add(time.Minute)
	if !limiter.Allow("three").Allowed {
		t.Fatal("expired key slots were not reclaimed")
	}
}

// TestConcurrencyLimiterEnforcesBothLevels 验证单键、全局上限和幂等释放。
func TestConcurrencyLimiterEnforcesBothLevels(t *testing.T) {
	// Arrange：全局允许两个请求，每个键只允许一个。
	limiter, err := NewConcurrencyLimiter(2, 1)
	if err != nil {
		t.Fatalf("NewConcurrencyLimiter() error = %v", err)
	}
	releaseA, allowed := limiter.Acquire("a")
	if !allowed {
		t.Fatal("first key was rejected")
	}
	if _, allowed := limiter.Acquire("a"); allowed {
		t.Fatal("same key exceeded per-key limit")
	}
	releaseB, allowed := limiter.Acquire("b")
	if !allowed {
		t.Fatal("second key was rejected")
	}
	if _, allowed := limiter.Acquire("c"); allowed {
		t.Fatal("third key exceeded global limit")
	}

	// 重复释放 A 只归还一次；B 仍占用另一个全局许可。
	releaseA()
	releaseA()
	releaseC, allowed := limiter.Acquire("c")
	if !allowed {
		t.Fatal("released global slot was not reusable")
	}
	if _, allowed := limiter.Acquire("d"); allowed {
		t.Fatal("idempotent release returned too many slots")
	}
	releaseB()
	releaseC()
}

// TestConcurrencyLimiterIsRaceSafe 验证并发竞争不会突破硬上限或泄漏许可。
func TestConcurrencyLimiterIsRaceSafe(t *testing.T) {
	// Arrange：所有协程竞争同一个键的四个许可。
	limiter, err := NewConcurrencyLimiter(4, 4)
	if err != nil {
		t.Fatalf("NewConcurrencyLimiter() error = %v", err)
	}
	var wait sync.WaitGroup
	start := make(chan struct{})
	acquired := make(chan func(), 32)
	for index := 0; index < 32; index++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			if release, ok := limiter.Acquire("shared"); ok {
				acquired <- release
			}
		}()
	}
	close(start)
	wait.Wait()
	close(acquired)
	if len(acquired) != 4 {
		t.Fatalf("acquired = %d, want 4", len(acquired))
	}
	for release := range acquired {
		release()
	}
	if release, ok := limiter.Acquire("shared"); !ok {
		t.Fatal("all concurrent permits were not released")
	} else {
		release()
	}
}

// TestLoginIdentityKeyNormalizesAndHidesEmail 验证组合键统一大小写且不保存邮箱原文。
func TestLoginIdentityKeyNormalizesAndHidesEmail(t *testing.T) {
	// 同一邮箱的大小写和首尾空白必须共享失败预算。
	first := LoginIdentityKey("192.0.2.1", " User@Example.com ")
	second := LoginIdentityKey("192.0.2.1", "user@example.com")
	if first != second || strings.Contains(first, "user@example.com") {
		t.Fatalf("identity keys = %q, %q", first, second)
	}
}
