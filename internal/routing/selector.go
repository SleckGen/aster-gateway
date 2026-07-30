package routing

import (
	cryptorand "crypto/rand"
	"io"
	"math"
	"math/big"
	"sort"
	"sync"

	"aster-gateway/internal/provider"
)

// TicketSource 为加权抽取提供指定上限内的无偏随机票据。
type TicketSource interface {
	// Uint64n 返回范围为 [0, upper) 的随机整数。
	Uint64n(upper uint64) (uint64, error)
}

// CryptoTicketSource 使用密码学安全随机源生成并发安全的无偏票据。
type CryptoTicketSource struct {
	// mu 串行化对随机 Reader 的访问，兼容不保证并发安全的替代实现。
	mu sync.Mutex
	// reader 提供密码学随机字节。
	reader io.Reader
}

// NewCryptoTicketSource 创建使用系统密码学随机源的生产票据源。
func NewCryptoTicketSource() *CryptoTicketSource {
	// 1. crypto/rand.Reader 由操作系统安全随机源支持，具体读取仍由对象互斥保护。
	return &CryptoTicketSource{reader: cryptorand.Reader}
}

// Uint64n 返回指定非零上限内的无偏随机票据。
func (s *CryptoTicketSource) Uint64n(upper uint64) (uint64, error) {
	// 1. 空对象、缺失随机源或零上限均属于内部配置错误。
	if s == nil || s.reader == nil || upper == 0 {
		return 0, newError(ErrInternal, "")
	}

	// 2. crypto/rand.Int 使用拒绝采样避免取模偏差，互斥保护完整读取过程。
	s.mu.Lock()
	randomValue, err := cryptorand.Int(s.reader, new(big.Int).SetUint64(upper))
	s.mu.Unlock()
	if err != nil {
		return 0, newError(ErrInternal, "")
	}
	return randomValue.Uint64(), nil
}

// Selector 按优先级和权重为单次请求生成不放回候选顺序。
type Selector struct {
	// tickets 提供可注入的无偏随机票据。
	tickets TicketSource
}

// NewSelector 校验随机依赖并创建候选选择器。
func NewSelector(tickets TicketSource) (*Selector, error) {
	// 1. 随机源必须显式存在，禁止失败时静默退化为固定首项。
	if tickets == nil {
		return nil, newError(ErrInternal, "")
	}
	return &Selector{tickets: tickets}, nil
}

// Order 按优先级升序和组内加权随机不放回生成完整候选顺序。
func (s *Selector) Order(
	candidates []provider.RouteCandidate,
) ([]provider.RouteCandidate, error) {
	// 1. 选择器依赖必须完整，即使当前候选为空也不能掩盖启动配置错误。
	if s == nil || s.tickets == nil {
		return nil, newError(ErrInternal, "")
	}
	// 2. 空候选是合法输入，返回非 nil 空切片便于调用方稳定遍历。
	if len(candidates) == 0 {
		return []provider.RouteCandidate{}, nil
	}

	// 3. 复制并验证所有不敏感元数据，非法持久化值必须整体失败。
	orderedInput := append([]provider.RouteCandidate(nil), candidates...)
	seenIDs := make(map[string]struct{}, len(orderedInput))
	for _, candidate := range orderedInput {
		if !candidate.ValidFor(candidate.Provider) {
			return nil, newError(ErrInternal, "")
		}
		if _, duplicate := seenIDs[candidate.ID]; duplicate {
			return nil, newError(ErrInternal, "")
		}
		seenIDs[candidate.ID] = struct{}{}
	}

	// 4. 优先级和 ID 的稳定排序使分组边界及固定票据测试完全可重复。
	sort.Slice(orderedInput, func(left, right int) bool {
		if orderedInput[left].Priority != orderedInput[right].Priority {
			return orderedInput[left].Priority < orderedInput[right].Priority
		}
		return orderedInput[left].ID < orderedInput[right].ID
	})

	// 5. 每个优先级组独立执行加权不放回抽取，低优先级组不会提前出现。
	result := make([]provider.RouteCandidate, 0, len(orderedInput))
	for groupStart := 0; groupStart < len(orderedInput); {
		groupEnd := groupStart + 1
		for groupEnd < len(orderedInput) &&
			orderedInput[groupEnd].Priority == orderedInput[groupStart].Priority {
			groupEnd++
		}
		groupOrder, err := s.orderPriorityGroup(orderedInput[groupStart:groupEnd])
		if err != nil {
			return nil, err
		}
		result = append(result, groupOrder...)
		groupStart = groupEnd
	}
	return result, nil
}

// orderPriorityGroup 对同一优先级的一组候选执行加权不放回抽取。
func (s *Selector) orderPriorityGroup(
	group []provider.RouteCandidate,
) ([]provider.RouteCandidate, error) {
	// 1. remaining 是当前请求独占副本，移除选中项不会修改仓储返回值。
	remaining := append([]provider.RouteCandidate(nil), group...)
	result := make([]provider.RouteCandidate, 0, len(remaining))
	for len(remaining) > 0 {
		// 2. 每轮重新计算剩余权重，并通过 checkedAddUint64 显式拒绝溢出。
		totalWeight := uint64(0)
		for _, candidate := range remaining {
			var ok bool
			totalWeight, ok = checkedAddUint64(totalWeight, uint64(candidate.Weight))
			if !ok {
				return nil, newError(ErrInternal, "")
			}
		}
		if totalWeight == 0 {
			return nil, newError(ErrInternal, "")
		}

		// 3. 随机源失败或返回越界值都整体终止，绝不使用可预测的兜底渠道。
		ticket, err := s.tickets.Uint64n(totalWeight)
		if err != nil || ticket >= totalWeight {
			return nil, newError(ErrInternal, "")
		}

		// 4. 累计权重首次超过票据的候选被选中，并从剩余集合中移除。
		selectedIndex := -1
		cumulativeWeight := uint64(0)
		for index, candidate := range remaining {
			var ok bool
			cumulativeWeight, ok = checkedAddUint64(
				cumulativeWeight,
				uint64(candidate.Weight),
			)
			if !ok {
				return nil, newError(ErrInternal, "")
			}
			if ticket < cumulativeWeight {
				selectedIndex = index
				break
			}
		}
		if selectedIndex < 0 {
			return nil, newError(ErrInternal, "")
		}
		result = append(result, remaining[selectedIndex])
		remaining = append(remaining[:selectedIndex], remaining[selectedIndex+1:]...)
	}
	return result, nil
}

// checkedAddUint64 计算两个 uint64 的和并显式报告溢出。
func checkedAddUint64(left, right uint64) (uint64, bool) {
	// 1. 加数大于剩余容量时拒绝运算，避免环绕改变权重分布。
	if right > math.MaxUint64-left {
		return 0, false
	}
	return left + right, true
}
