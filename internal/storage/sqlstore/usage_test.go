package sqlstore

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"aster-gateway/internal/apitoken"
	"aster-gateway/internal/identity"
	"aster-gateway/internal/provider"
	"aster-gateway/internal/usage"
)

// TestUsageRepositoryReservationSettlementAndIdempotency 验证额度聚合、结算和内容幂等。
func TestUsageRepositoryReservationSettlementAndIdempotency(t *testing.T) {
	// Arrange：创建输出额度为 10 的启用令牌。
	ctx := context.Background()
	store := openMigratedStore(t)
	token := createUsageToken(t, store, 10)
	now := time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
	maximum := int64(6)
	reservation, err := store.ReserveUsage(ctx, usage.Reservation{
		ID:              "00000000000000000000000000000001",
		TokenID:         token.ID,
		UserID:          token.UserID,
		Operation:       usage.OperationChatCompletions,
		MaxOutputTokens: &maximum,
		CreatedAt:       now,
		ExpiresAt:       now.Add(15 * time.Minute),
	}, now)
	if err != nil {
		t.Fatalf("ReserveUsage() error = %v", err)
	}
	assertUsageCounters(t, store, token.ID, 0, 6, 4)

	// Act：实际输出 3 会释放全部预留并只累加真实输出。
	input := usage.SettlementInput{
		Provider:  provider.KindOpenAI,
		ChannelID: "channel-1",
		Model:     "gpt-test",
		Metrics:   usage.Metrics{InputTokens: 2, OutputTokens: 3, TotalTokens: 5},
	}
	record, err := store.SettleUsage(ctx, usage.Settlement{
		Reservation: reservation,
		Input:       input,
		SettledAt:   now.Add(time.Minute),
	})
	if err != nil || record.Metrics != input.Metrics {
		t.Fatalf("SettleUsage() = %+v, %v", record, err)
	}
	assertUsageCounters(t, store, token.ID, 3, 0, 7)

	// Assert：相同内容重复提交返回原记录，不同内容产生冲突且不重复计数。
	repeated, err := store.SettleUsage(ctx, usage.Settlement{
		Reservation: reservation,
		Input:       input,
		SettledAt:   now.Add(2 * time.Minute),
	})
	if err != nil || !repeated.SettledAt.Equal(record.SettledAt) {
		t.Fatalf("repeated SettleUsage() = %+v, %v", repeated, err)
	}
	conflicting := input
	conflicting.Metrics = usage.Metrics{InputTokens: 2, OutputTokens: 4, TotalTokens: 6}
	if _, err := store.SettleUsage(ctx, usage.Settlement{
		Reservation: reservation,
		Input:       conflicting,
		SettledAt:   now.Add(3 * time.Minute),
	}); !errors.Is(err, usage.ErrSettlementConflict) {
		t.Fatalf("conflicting SettleUsage() error = %v", err)
	}
	assertUsageCounters(t, store, token.ID, 3, 0, 7)

	// Assert：后台查询只返回已结算记录，释放已结算记录保持幂等。
	records, err := store.ListSettledUsage(ctx, usage.ListOptions{APITokenID: token.ID, Limit: 10})
	if err != nil || len(records) != 1 || records[0].ID != reservation.ID {
		t.Fatalf("ListSettledUsage() = %+v, %v", records, err)
	}
	if err := store.ReleaseUsage(ctx, reservation.ID, now.Add(4*time.Minute)); err != nil {
		t.Fatalf("ReleaseUsage(settled) error = %v", err)
	}
}

// TestUsageRepositoryEnforcesQuotaAndCleansExpiredReservations 验证缺少上限、余额不足和租约回收。
func TestUsageRepositoryEnforcesQuotaAndCleansExpiredReservations(t *testing.T) {
	// Arrange：有限额度令牌要求每个请求声明最大输出。
	ctx := context.Background()
	store := openMigratedStore(t)
	token := createUsageToken(t, store, 10)
	now := time.Date(2026, 7, 31, 13, 0, 0, 0, time.UTC)
	base := usage.Reservation{
		ID:        "00000000000000000000000000000002",
		TokenID:   token.ID,
		UserID:    token.UserID,
		Operation: usage.OperationResponses,
		CreatedAt: now,
		ExpiresAt: now.Add(time.Minute),
	}
	if _, err := store.ReserveUsage(ctx, base, now); !errors.Is(err, usage.ErrOutputLimitRequired) {
		t.Fatalf("unbounded ReserveUsage() error = %v", err)
	}

	// Act：先预留 8，剩余 2 无法再接受上限 3。
	eight := int64(8)
	base.MaxOutputTokens = &eight
	reserved, err := store.ReserveUsage(ctx, base, now)
	if err != nil {
		t.Fatalf("bounded ReserveUsage() error = %v", err)
	}
	three := int64(3)
	second := base
	second.ID = "00000000000000000000000000000003"
	second.MaxOutputTokens = &three
	if _, err := store.ReserveUsage(ctx, second, now); !errors.Is(err, usage.ErrQuotaExceeded) {
		t.Fatalf("excess ReserveUsage() error = %v", err)
	}

	// Assert：租约到期后的下一次预留先归还 8，再成功占用 3。
	second.CreatedAt = now.Add(2 * time.Minute)
	second.ExpiresAt = now.Add(3 * time.Minute)
	if _, err := store.ReserveUsage(ctx, second, now.Add(2*time.Minute)); err != nil {
		t.Fatalf("ReserveUsage(after expiry) error = %v", err)
	}
	assertUsageCounters(t, store, token.ID, 0, 3, 7)
	if err := store.ReleaseUsage(ctx, reserved.ID, now.Add(4*time.Minute)); err != nil {
		t.Fatalf("ReleaseUsage(expired) error = %v", err)
	}
}

// TestUsageRepositorySerializesConcurrentReservations 验证并发预留不会突破有限额度。
func TestUsageRepositorySerializesConcurrentReservations(t *testing.T) {
	// Arrange：多连接数据库中的额度 10 最多允许两个上限 4 的请求成功。
	ctx := context.Background()
	store, err := Open(ctx, Options{
		Driver:       "sqlite",
		DSN:          fmt.Sprintf("file:%s-usage-concurrent?mode=memory&cache=shared", t.Name()),
		MaxOpenConns: 4,
		MaxIdleConns: 4,
	})
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("Migrate() error = %v", err)
	}
	token := createUsageToken(t, store, 10)
	now := time.Date(2026, 7, 31, 14, 0, 0, 0, time.UTC)
	maximum := int64(4)
	start := make(chan struct{})
	results := make(chan error, 4)
	var wait sync.WaitGroup
	for index := 0; index < 4; index++ {
		wait.Add(1)
		go func(index int) {
			defer wait.Done()
			<-start
			_, reserveErr := store.ReserveUsage(ctx, usage.Reservation{
				ID:              fmt.Sprintf("%032d", index+10),
				TokenID:         token.ID,
				UserID:          token.UserID,
				Operation:       usage.OperationChatCompletions,
				MaxOutputTokens: &maximum,
				CreatedAt:       now,
				ExpiresAt:       now.Add(15 * time.Minute),
			}, now)
			results <- reserveErr
		}(index)
	}
	close(start)
	wait.Wait()
	close(results)

	// Assert：恰好两个成功，另外两个稳定归类为余额不足而非数据库竞争错误。
	succeeded := 0
	exceeded := 0
	for reserveErr := range results {
		switch {
		case reserveErr == nil:
			succeeded++
		case errors.Is(reserveErr, usage.ErrQuotaExceeded):
			exceeded++
		default:
			t.Fatalf("concurrent ReserveUsage() error = %v", reserveErr)
		}
	}
	if succeeded != 2 || exceeded != 2 {
		t.Fatalf("concurrent results = success %d, exceeded %d", succeeded, exceeded)
	}
	assertUsageCounters(t, store, token.ID, 0, 8, 2)
}

// TestUpdateAPITokenQuotaRejectsUnboundedReservation 验证无限令牌存在无界请求时不能收紧额度。
func TestUpdateAPITokenQuotaRejectsUnboundedReservation(t *testing.T) {
	// Arrange：创建无限令牌和未声明最大输出的活动请求。
	ctx := context.Background()
	store := openMigratedStore(t)
	token := createUsageToken(t, store, 0)
	now := time.Date(2026, 7, 31, 15, 0, 0, 0, time.UTC)
	reservation, err := store.ReserveUsage(ctx, usage.Reservation{
		ID:        "00000000000000000000000000000004",
		TokenID:   token.ID,
		UserID:    token.UserID,
		Operation: usage.OperationResponses,
		CreatedAt: now,
		ExpiresAt: now.Add(15 * time.Minute),
	}, now)
	if err != nil {
		t.Fatalf("ReserveUsage(unlimited) error = %v", err)
	}
	limit := int64(100)
	if _, err := store.UpdateAPITokenQuota(ctx, token.ID, &limit, now); !errors.Is(err, apitoken.ErrQuotaConflict) {
		t.Fatalf("UpdateAPITokenQuota(active unbounded) error = %v", err)
	}
	if err := store.ReleaseUsage(ctx, reservation.ID, now.Add(time.Minute)); err != nil {
		t.Fatalf("ReleaseUsage() error = %v", err)
	}
	updated, err := store.UpdateAPITokenQuota(ctx, token.ID, &limit, now.Add(time.Minute))
	if err != nil || updated.OutputTokensRemaining == nil || *updated.OutputTokensRemaining != limit {
		t.Fatalf("UpdateAPITokenQuota() = %+v, %v", updated, err)
	}
}

// createUsageToken 创建用量仓储测试需要的启用用户和令牌。
func createUsageToken(t *testing.T, store *Store, limit int64) apitoken.Token {
	// 1. 每个测试数据库只创建一组固定身份，便于直接断言聚合字段。
	t.Helper()
	ctx := context.Background()
	user, err := store.CreateUser(ctx, identity.User{
		ID:           "usage-owner",
		Email:        "usage-owner@example.com",
		PasswordHash: "$hash",
		Role:         identity.RoleOperator,
		Status:       identity.StatusActive,
	})
	if err != nil {
		t.Fatalf("CreateUser() error = %v", err)
	}
	var outputLimit *int64
	if limit > 0 {
		value := limit
		outputLimit = &value
	}
	token, err := store.CreateAPIToken(ctx, apitoken.Token{
		ID:               "VVVVVVVVVVVVVVVV",
		UserID:           user.ID,
		Name:             "usage test",
		Prefix:           "ag_VVVVVVVVVVVVVVVV",
		SecretHash:       "digest",
		Status:           apitoken.StatusActive,
		OutputTokenLimit: outputLimit,
	})
	if err != nil {
		t.Fatalf("CreateAPIToken() error = %v", err)
	}
	return token
}

// assertUsageCounters 断言令牌已用、预留和剩余额度保持聚合守恒。
func assertUsageCounters(t *testing.T, store *Store, tokenID string, used, reserved, remaining int64) {
	// 重新读取公开实体，验证扫描层派生的剩余额度与数据库计数器一致。
	t.Helper()
	token, err := store.APITokenByID(context.Background(), tokenID)
	if err != nil || token.OutputTokensRemaining == nil ||
		token.OutputTokensUsed != used ||
		token.OutputTokensReserved != reserved ||
		*token.OutputTokensRemaining != remaining {
		t.Fatalf("usage counters = %+v, %v", token, err)
	}
}
