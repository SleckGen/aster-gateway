package routing

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"testing"

	"aster-gateway/internal/provider"
)

// fixedTicketSource 按测试提供的顺序返回确定性票据。
type fixedTicketSource struct {
	// tickets 是每次调用依次返回的原始票据。
	tickets []uint64
	// index 是下一张待读取票据的位置。
	index int
	// err 是可选的固定随机源失败。
	err error
	// uppers 记录选择器请求的每个随机上限。
	uppers []uint64
}

// Uint64n 返回下一张确定性票据。
func (s *fixedTicketSource) Uint64n(upper uint64) (uint64, error) {
	// 1. 记录上限后优先返回注入失败。
	s.uppers = append(s.uppers, upper)
	if s.err != nil {
		return 0, s.err
	}
	// 2. 票据不足时返回零，使单候选组测试保持简单。
	if s.index >= len(s.tickets) {
		return 0, nil
	}
	ticket := s.tickets[s.index]
	s.index++
	return ticket, nil
}

// TestSelectorOrdersPrioritiesAndWeightsWithoutReplacement 验证优先级和固定票据下的完整顺序。
func TestSelectorOrdersPrioritiesAndWeightsWithoutReplacement(t *testing.T) {
	// 1. 输入故意乱序，同优先级 A/B 的权重分别为一和三。
	source := &fixedTicketSource{tickets: []uint64{1, 0, 0}}
	selector, err := NewSelector(source)
	if err != nil {
		t.Fatalf("NewSelector() error = %v", err)
	}
	candidateA := routeCandidate(1, provider.KindOpenAI, 10, 1)
	candidateB := routeCandidate(2, provider.KindOpenAI, 10, 3)
	candidateC := routeCandidate(3, provider.KindOpenAI, 20, 100)

	// 2. 第一张票据命中 B，随后 A；下一优先级 C 只能最后出现。
	ordered, err := selector.Order([]provider.RouteCandidate{
		candidateC,
		candidateA,
		candidateB,
	})
	if err != nil {
		t.Fatalf("Order() error = %v", err)
	}
	gotIDs := []string{ordered[0].ID, ordered[1].ID, ordered[2].ID}
	wantIDs := []string{candidateB.ID, candidateA.ID, candidateC.ID}
	if !reflect.DeepEqual(gotIDs, wantIDs) {
		t.Fatalf("Order() IDs = %v, want %v", gotIDs, wantIDs)
	}
	if !reflect.DeepEqual(source.uppers, []uint64{4, 1, 100}) {
		t.Fatalf("ticket uppers = %v", source.uppers)
	}
}

// TestSelectorFailsClosedOnRandomAndMetadataErrors 验证随机源和非法候选不会静默降级。
func TestSelectorFailsClosedOnRandomAndMetadataErrors(t *testing.T) {
	// 1. 缺失选择器或随机源依赖必须在任何输入上失败关闭。
	var missingSelector *Selector
	if _, err := missingSelector.Order(nil); !errors.Is(err, ErrInternal) {
		t.Fatalf("nil selector error = %v", err)
	}
	if _, err := NewSelector(nil); !errors.Is(err, ErrInternal) {
		t.Fatalf("nil ticket source error = %v", err)
	}

	// 2. 随机源失败必须转换为脱敏内部错误。
	selector, err := NewSelector(&fixedTicketSource{err: errors.New("secret rng failure")})
	if err != nil {
		t.Fatalf("NewSelector() error = %v", err)
	}
	_, err = selector.Order([]provider.RouteCandidate{
		routeCandidate(1, provider.KindOpenAI, 0, 100),
	})
	if !errors.Is(err, ErrInternal) ||
		err.Error() == "secret rng failure" {
		t.Fatalf("random failure = %v", err)
	}

	// 3. 越界票据、重复 ID 和非法权重都必须整体失败。
	tests := []struct {
		// name 是子测试名称。
		name string
		// source 是测试随机源。
		source TicketSource
		// candidates 是待排序候选。
		candidates []provider.RouteCandidate
	}{
		{
			name:   "out of range ticket",
			source: &fixedTicketSource{tickets: []uint64{100}},
			candidates: []provider.RouteCandidate{
				routeCandidate(1, provider.KindOpenAI, 0, 1),
			},
		},
		{
			name:   "duplicate ID",
			source: &fixedTicketSource{},
			candidates: []provider.RouteCandidate{
				routeCandidate(1, provider.KindOpenAI, 0, 1),
				routeCandidate(1, provider.KindOpenAI, 0, 1),
			},
		},
		{
			name:   "zero weight",
			source: &fixedTicketSource{},
			candidates: []provider.RouteCandidate{
				routeCandidate(1, provider.KindOpenAI, 0, 0),
			},
		},
		{
			name:   "malformed channel ID",
			source: &fixedTicketSource{},
			candidates: []provider.RouteCandidate{
				{
					ID:       "not-a-channel-id",
					Provider: provider.KindOpenAI,
					Priority: 0,
					Weight:   1,
				},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			currentSelector, createErr := NewSelector(test.source)
			if createErr != nil {
				t.Fatalf("NewSelector() error = %v", createErr)
			}
			if _, orderErr := currentSelector.Order(test.candidates); !errors.Is(orderErr, ErrInternal) {
				t.Fatalf("Order() error = %v", orderErr)
			}
		})
	}
}

// TestCheckedAddUint64DetectsOverflow 验证权重求和不会发生无符号环绕。
func TestCheckedAddUint64DetectsOverflow(t *testing.T) {
	// 1. 边界内相加保留精确结果。
	if sum, ok := checkedAddUint64(math.MaxUint64-1, 1); !ok || sum != math.MaxUint64 {
		t.Fatalf("checkedAddUint64(boundary) = %d, %t", sum, ok)
	}
	// 2. 超出最大值必须明确失败。
	if sum, ok := checkedAddUint64(math.MaxUint64, 1); ok || sum != 0 {
		t.Fatalf("checkedAddUint64(overflow) = %d, %t", sum, ok)
	}
}

// routeCandidate 构造满足 provider 持久化边界的测试候选。
func routeCandidate(
	number int,
	kind provider.Kind,
	priority int,
	weight int,
) provider.RouteCandidate {
	// 1. 渠道 ID 使用固定 128 位十六进制格式。
	return provider.RouteCandidate{
		ID:       fmt.Sprintf("%032x", number),
		Provider: kind,
		Priority: priority,
		Weight:   weight,
	}
}
