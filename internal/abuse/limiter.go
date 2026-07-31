// Package abuse 提供进程内速率限制和并发隔离能力。
package abuse

import (
	"errors"
	"sync"
	"time"
)

// Decision 描述一次速率限制判定及被拒绝时的建议等待时间。
type Decision struct {
	// Allowed 表示本次请求是否取得当前窗口内的计数名额。
	Allowed bool
	// RetryAfter 是被拒绝请求距离下一次可重试的最短时长。
	RetryAfter time.Duration
}

// FixedWindowOptions 描述固定窗口限制器的容量、周期和测试依赖。
type FixedWindowOptions struct {
	// Limit 是单个键在一个窗口内允许通过的最大次数。
	Limit int
	// Window 是每个计数窗口的持续时间。
	Window time.Duration
	// MaxKeys 是限制器最多同时跟踪的不同键数量。
	MaxKeys int
	// Now 提供当前时间；空值使用 time.Now。
	Now func() time.Time
}

// fixedWindowEntry 保存单个键当前窗口的计数快照。
type fixedWindowEntry struct {
	// count 是当前窗口已经放行的请求数。
	count int
	// resetAt 是当前窗口结束并允许重新计数的时间。
	resetAt time.Time
}

// FixedWindowLimiter 是具有键数量上限的并发安全固定窗口限制器。
type FixedWindowLimiter struct {
	// mu 串行保护所有计数和清理状态。
	mu sync.Mutex
	// entries 按不可逆或非敏感键保存当前窗口状态。
	entries map[string]fixedWindowEntry
	// limit 是每个键每个窗口允许通过的最大请求数。
	limit int
	// window 是新窗口的固定持续时间。
	window time.Duration
	// maxKeys 是防止攻击键造成无界内存增长的硬上限。
	maxKeys int
	// now 提供可测试的当前时间。
	now func() time.Time
}

// NewFixedWindowLimiter 校验配置并创建空的固定窗口限制器。
func NewFixedWindowLimiter(options FixedWindowOptions) (*FixedWindowLimiter, error) {
	// 1. 所有容量必须为正，窗口同时受调用方配置校验和此处防御校验保护。
	if options.Limit <= 0 || options.Window <= 0 || options.MaxKeys <= 0 {
		return nil, errors.New("fixed window limiter options are invalid")
	}
	// 2. 生产环境默认使用带单调时间分量的系统时钟。
	if options.Now == nil {
		options.Now = time.Now
	}
	return &FixedWindowLimiter{
		entries: make(map[string]fixedWindowEntry),
		limit:   options.Limit,
		window:  options.Window,
		maxKeys: options.MaxKeys,
		now:     options.Now,
	}, nil
}

// Allow 原子判断并计入一个键的请求；键容量耗尽时采用拒绝优先策略。
func (l *FixedWindowLimiter) Allow(key string) Decision {
	// 1. nil 限制器和空键不能绕过保护；返回短暂拒绝供调用方安全降级。
	if l == nil || key == "" {
		return Decision{Allowed: false, RetryAfter: time.Second}
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()

	// 2. 已存在且仍有效的窗口直接执行计数或返回准确剩余时长。
	if entry, ok := l.entries[key]; ok && now.Before(entry.resetAt) {
		if entry.count >= l.limit {
			return Decision{Allowed: false, RetryAfter: positiveDuration(entry.resetAt.Sub(now))}
		}
		entry.count++
		l.entries[key] = entry
		return Decision{Allowed: true}
	}

	// 3. 窗口过期或首次出现的键需要新槽位；先惰性移除全部过期项。
	delete(l.entries, key)
	retryAfter := l.window
	if len(l.entries) >= l.maxKeys {
		retryAfter = l.pruneExpired(now)
	}
	if len(l.entries) >= l.maxKeys {
		return Decision{Allowed: false, RetryAfter: retryAfter}
	}
	// 4. 首次请求占用新窗口的第一个名额。
	l.entries[key] = fixedWindowEntry{count: 1, resetAt: now.Add(l.window)}
	return Decision{Allowed: true}
}

// Reset 删除一个键的当前窗口，供成功认证后清除身份组合失败计数。
func (l *FixedWindowLimiter) Reset(key string) {
	// 空键不执行任何宽泛清理。
	if l == nil || key == "" {
		return
	}
	l.mu.Lock()
	delete(l.entries, key)
	l.mu.Unlock()
}

// pruneExpired 删除已经结束的窗口，并返回剩余活动窗口中的最早重试时间。
func (l *FixedWindowLimiter) pruneExpired(now time.Time) time.Duration {
	// 仅在持锁状态调用；容量未满时不遍历整个映射。
	retryAfter := l.window
	for key, entry := range l.entries {
		if !now.Before(entry.resetAt) {
			delete(l.entries, key)
			continue
		}
		remaining := entry.resetAt.Sub(now)
		if remaining < retryAfter {
			retryAfter = remaining
		}
	}
	return positiveDuration(retryAfter)
}

// positiveDuration 把非正重试间隔规范化为一纳秒，调用层随后会向上取整为秒。
func positiveDuration(value time.Duration) time.Duration {
	// 窗口边界竞争时仍必须返回正值，避免生成非法 Retry-After。
	if value <= 0 {
		return time.Nanosecond
	}
	return value
}
