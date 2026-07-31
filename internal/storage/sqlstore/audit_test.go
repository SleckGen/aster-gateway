package sqlstore

import (
	"context"
	"fmt"
	"testing"
	"time"

	"aster-gateway/internal/audit"
)

// TestAuditStoreAppendsAndFiltersEvents 验证只追加写入、可选字段和组合筛选。
func TestAuditStoreAppendsAndFiltersEvents(t *testing.T) {
	// Arrange：创建并迁移独享内存数据库。
	ctx := context.Background()
	store, err := Open(ctx, Options{
		Driver:       "sqlite",
		DSN:          fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name()),
		MaxOpenConns: 1,
		MaxIdleConns: 1,
	})
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("Migrate() error = %v", err)
	}

	// 两条事件使用不同时间和主体，验证倒序及筛选。
	createdAt := time.Date(2026, 7, 31, 15, 0, 0, 0, time.UTC)
	events := []audit.Event{
		{
			ID: "00000000000000000000000000000001", RequestID: "request-1",
			Action: audit.ActionLogin, Outcome: audit.OutcomeDenied,
			SourceIP: "192.0.2.1", HTTPStatus: 401, CreatedAt: createdAt,
		},
		{
			ID: "00000000000000000000000000000002", RequestID: "request-2",
			ActorUserID: "user-1", APITokenID: "token-1",
			Action: audit.ActionResponses, Outcome: audit.OutcomeSuccess,
			SourceIP: "2001:db8::1", HTTPStatus: 200, CreatedAt: createdAt.Add(time.Second),
		},
	}
	for _, event := range events {
		if err := store.AppendAuditEvent(ctx, event); err != nil {
			t.Fatalf("AppendAuditEvent() error = %v", err)
		}
	}

	// Act / Assert：完整查询倒序返回，令牌筛选只返回关联模型事件。
	listed, err := store.ListAuditEvents(ctx, audit.ListOptions{Limit: 10})
	if err != nil || len(listed) != 2 || listed[0].ID != events[1].ID || listed[1].ActorUserID != "" {
		t.Fatalf("ListAuditEvents() = %+v, %v", listed, err)
	}
	filtered, err := store.ListAuditEvents(ctx, audit.ListOptions{
		Action: audit.ActionResponses, Outcome: audit.OutcomeSuccess,
		ActorUserID: "user-1", APITokenID: "token-1", Limit: 10,
	})
	if err != nil || len(filtered) != 1 || filtered[0].APITokenID != "token-1" {
		t.Fatalf("filtered ListAuditEvents() = %+v, %v", filtered, err)
	}
}

// TestAuditStoreRejectsUnknownAction 验证数据库约束为领域校验提供第二道防线。
func TestAuditStoreRejectsUnknownAction(t *testing.T) {
	// Arrange：创建已迁移数据库并绕过服务层构造非法动作。
	ctx := context.Background()
	store, err := Open(ctx, Options{
		Driver: "sqlite", DSN: fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name()),
		MaxOpenConns: 1, MaxIdleConns: 1,
	})
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("Migrate() error = %v", err)
	}
	err = store.AppendAuditEvent(ctx, audit.Event{
		ID: "00000000000000000000000000000001", RequestID: "request",
		Action: "unsafe.action", Outcome: audit.OutcomeFailure,
		SourceIP: "unknown", HTTPStatus: 500, CreatedAt: time.Now().UTC(),
	})
	if err == nil {
		t.Fatal("AppendAuditEvent() accepted unknown action")
	}
}
