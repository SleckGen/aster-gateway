package abuse

import (
	"errors"
	"sync"
)

// ConcurrencyLimiter 同时限制进程总在途数和单个键的在途数。
type ConcurrencyLimiter struct {
	// mu 串行保护全局计数和每键计数。
	mu sync.Mutex
	// globalLimit 是整个进程允许的最大在途请求数。
	globalLimit int
	// keyLimit 是单个 API 令牌允许的最大在途请求数。
	keyLimit int
	// active 是当前进程的在途请求总数。
	active int
	// activeByKey 保存每个令牌当前的在途请求数。
	activeByKey map[string]int
}

// NewConcurrencyLimiter 校验上限并创建空的并发限制器。
func NewConcurrencyLimiter(globalLimit, keyLimit int) (*ConcurrencyLimiter, error) {
	// 单键上限不得超过全局上限，否则配置语义无法实际兑现。
	if globalLimit <= 0 || keyLimit <= 0 || keyLimit > globalLimit {
		return nil, errors.New("concurrency limiter options are invalid")
	}
	return &ConcurrencyLimiter{
		globalLimit: globalLimit,
		keyLimit:    keyLimit,
		activeByKey: make(map[string]int),
	}, nil
}

// Acquire 尝试获取全局和指定键的联合许可，并返回可重复安全调用的释放函数。
func (l *ConcurrencyLimiter) Acquire(key string) (release func(), allowed bool) {
	// 1. nil 限制器或空键采用拒绝优先，避免调用方漏配时失去保护。
	if l == nil || key == "" {
		return func() {}, false
	}
	l.mu.Lock()
	if l.active >= l.globalLimit || l.activeByKey[key] >= l.keyLimit {
		l.mu.Unlock()
		return func() {}, false
	}
	// 2. 两级计数必须在同一临界区一起增加，避免部分获取。
	l.active++
	l.activeByKey[key]++
	l.mu.Unlock()

	// 3. once 保证多个 defer 或异常清理路径不会重复归还许可。
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			l.active--
			l.activeByKey[key]--
			if l.activeByKey[key] == 0 {
				delete(l.activeByKey, key)
			}
			l.mu.Unlock()
		})
	}, true
}
