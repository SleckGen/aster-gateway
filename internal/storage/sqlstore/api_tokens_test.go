package sqlstore

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"aster-gateway/internal/apitoken"
	"aster-gateway/internal/identity"
)

// TestAPITokenRepositoryLifecycle 验证令牌创建、使用、列表和幂等撤销。
func TestAPITokenRepositoryLifecycle(t *testing.T) {
	// Arrange：创建已迁移数据库和启用操作员。
	ctx := context.Background()
	store := openMigratedStore(t)
	user, err := store.CreateUser(ctx, identity.User{
		ID:           "owner-1",
		Email:        "owner@example.com",
		PasswordHash: "$hash",
		Role:         identity.RoleOperator,
		Status:       identity.StatusActive,
	})
	if err != nil {
		t.Fatalf("CreateUser() error = %v", err)
	}
	// Act：为用户创建带过期时间的令牌实体。
	expiresAt := time.Date(2026, 8, 26, 0, 0, 0, 0, time.UTC)
	created, err := store.CreateAPIToken(ctx, apitoken.Token{
		ID:         "AAAAAAAAAAAAAAAA",
		UserID:     user.ID,
		Name:       "development",
		Prefix:     "ag_AAAAAAAAAAAAAAAA",
		SecretHash: "digest",
		Status:     apitoken.StatusActive,
		ExpiresAt:  &expiresAt,
	})
	if err != nil {
		t.Fatalf("CreateAPIToken() error = %v", err)
	}
	if created.SecretHash != "digest" || created.OwnerStatus != identity.StatusActive || created.CreatedAt.IsZero() {
		t.Fatalf("unexpected created token: %+v", created)
	}

	// Act / Assert：记录使用时间并重新查询。
	usedAt := time.Date(2026, 7, 26, 14, 0, 0, 0, time.UTC)
	if err := store.MarkAPITokenUsed(ctx, created.ID, usedAt); err != nil {
		t.Fatalf("MarkAPITokenUsed() error = %v", err)
	}
	loaded, err := store.APITokenByID(ctx, created.ID)
	if err != nil || loaded.LastUsedAt == nil || !loaded.LastUsedAt.Equal(usedAt) {
		t.Fatalf("APITokenByID() = %+v, %v", loaded, err)
	}
	// Act：先写入较新时间，再模拟较早开始但较晚完成的请求写入旧时间。
	latestUsedAt := usedAt.Add(2 * time.Hour)
	if err := store.MarkAPITokenUsed(ctx, created.ID, latestUsedAt); err != nil {
		t.Fatalf("newer MarkAPITokenUsed() error = %v", err)
	}
	if err := store.MarkAPITokenUsed(ctx, created.ID, usedAt); err != nil {
		t.Fatalf("stale MarkAPITokenUsed() error = %v", err)
	}
	loaded, err = store.APITokenByID(ctx, created.ID)
	if err != nil || loaded.LastUsedAt == nil || !loaded.LastUsedAt.Equal(latestUsedAt) {
		t.Fatalf("monotonic APITokenByID() = %+v, %v", loaded, err)
	}

	// Assert：列表筛选返回预期集合。
	tokens, err := store.ListAPITokens(ctx, user.ID)
	if err != nil || len(tokens) != 1 {
		t.Fatalf("ListAPITokens() = %d, %v", len(tokens), err)
	}
	if tokens, err := store.ListAPITokens(ctx, "other"); err != nil || len(tokens) != 0 {
		t.Fatalf("filtered ListAPITokens() = %d, %v", len(tokens), err)
	}

	// Act / Assert：撤销幂等并保留首次撤销时间。
	revokedAt := latestUsedAt.Add(time.Hour)
	if err := store.RevokeAPIToken(ctx, created.ID, revokedAt); err != nil {
		t.Fatalf("RevokeAPIToken() error = %v", err)
	}
	if err := store.RevokeAPIToken(ctx, created.ID, revokedAt.Add(time.Hour)); err != nil {
		t.Fatalf("second RevokeAPIToken() error = %v", err)
	}
	revoked, err := store.APITokenByID(ctx, created.ID)
	if err != nil || revoked.Status != apitoken.StatusRevoked || revoked.RevokedAt == nil || !revoked.RevokedAt.Equal(revokedAt) {
		t.Fatalf("revoked APITokenByID() = %+v, %v", revoked, err)
	}
	// Assert：撤销令牌不能再更新使用时间。
	if err := store.MarkAPITokenUsed(ctx, created.ID, revokedAt); !errors.Is(err, apitoken.ErrInvalidAPIToken) {
		t.Fatalf("revoked MarkAPITokenUsed() error = %v", err)
	}
}

// TestAPITokenRepositoryRequiresActiveOwner 验证不存在或禁用用户不能创建令牌。
func TestAPITokenRepositoryRequiresActiveOwner(t *testing.T) {
	// Arrange：创建空的已迁移数据库。
	ctx := context.Background()
	store := openMigratedStore(t)
	// Act / Assert：不存在用户返回 OwnerUnavailable。
	if _, err := store.CreateAPIToken(ctx, apitoken.Token{
		ID:         "AAAAAAAAAAAAAAAA",
		UserID:     "missing",
		Name:       "test",
		Prefix:     "ag_AAAAAAAAAAAAAAAA",
		SecretHash: "digest",
		Status:     apitoken.StatusActive,
	}); !errors.Is(err, apitoken.ErrOwnerUnavailable) {
		t.Fatalf("missing owner CreateAPIToken() error = %v", err)
	}

	// Arrange：创建禁用用户。
	user, err := store.CreateUser(ctx, identity.User{
		ID:           "disabled-owner",
		Email:        "disabled@example.com",
		PasswordHash: "$hash",
		Role:         identity.RoleOperator,
		Status:       identity.StatusDisabled,
	})
	if err != nil {
		t.Fatalf("CreateUser() error = %v", err)
	}
	// Act / Assert：禁用用户同样不能成为令牌所有者。
	if _, err := store.CreateAPIToken(ctx, apitoken.Token{
		ID:         "BBBBBBBBBBBBBBBB",
		UserID:     user.ID,
		Name:       "test",
		Prefix:     "ag_BBBBBBBBBBBBBBBB",
		SecretHash: "digest",
		Status:     apitoken.StatusActive,
	}); !errors.Is(err, apitoken.ErrOwnerUnavailable) {
		t.Fatalf("disabled owner CreateAPIToken() error = %v", err)
	}
}

// TestMarkAPITokenUsedRequiresActiveOwner 验证用户禁用后现有令牌不能记录成功使用。
func TestMarkAPITokenUsedRequiresActiveOwner(t *testing.T) {
	// Arrange：创建启用用户及其令牌。
	ctx := context.Background()
	store := openMigratedStore(t)
	user, err := store.CreateUser(ctx, identity.User{
		ID:           "owner-to-disable",
		Email:        "disable-after-create@example.com",
		PasswordHash: "$hash",
		Role:         identity.RoleOperator,
		Status:       identity.StatusActive,
	})
	if err != nil {
		t.Fatalf("CreateUser() error = %v", err)
	}
	token, err := store.CreateAPIToken(ctx, apitoken.Token{
		ID:         "CCCCCCCCCCCCCCCC",
		UserID:     user.ID,
		Name:       "test",
		Prefix:     "ag_CCCCCCCCCCCCCCCC",
		SecretHash: "digest",
		Status:     apitoken.StatusActive,
	})
	if err != nil {
		t.Fatalf("CreateAPIToken() error = %v", err)
	}
	// Act：创建完成后禁用所属用户。
	if _, err := store.UpdateUserStatus(ctx, user.ID, identity.StatusDisabled); err != nil {
		t.Fatalf("UpdateUserStatus() error = %v", err)
	}
	// Assert：并发安全更新条件拒绝记录使用时间。
	if err := store.MarkAPITokenUsed(ctx, token.ID, time.Now()); !errors.Is(err, apitoken.ErrInvalidAPIToken) {
		t.Fatalf("disabled owner MarkAPITokenUsed() error = %v", err)
	}
}

// TestAPITokenRepositoryReturnsNotFound 验证缺失令牌的查询和撤销错误。
func TestAPITokenRepositoryReturnsNotFound(t *testing.T) {
	// Arrange：创建无令牌数据库。
	ctx := context.Background()
	store := openMigratedStore(t)
	// Act / Assert：查询和撤销均返回 ErrTokenNotFound。
	if _, err := store.APITokenByID(ctx, "missing"); !errors.Is(err, apitoken.ErrTokenNotFound) {
		t.Fatalf("APITokenByID() error = %v", err)
	}
	if err := store.RevokeAPIToken(ctx, "missing", time.Now()); !errors.Is(err, apitoken.ErrTokenNotFound) {
		t.Fatalf("RevokeAPIToken() error = %v", err)
	}
}

// openMigratedStore 为每个测试创建独立且已完成迁移的内存数据库。
func openMigratedStore(t *testing.T) *Store {
	// 标记为测试辅助函数，使失败位置指向调用方。
	t.Helper()
	// 1. 使用测试名称构造唯一共享内存 DSN。
	store, err := Open(context.Background(), Options{
		Driver:       "sqlite",
		DSN:          fmt.Sprintf("file:%s-api-tokens?mode=memory&cache=shared", t.Name()),
		MaxOpenConns: 1,
		MaxIdleConns: 1,
	})
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	// 2. 注册清理并应用全部迁移。
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Migrate(context.Background()); err != nil {
		t.Fatalf("Migrate() error = %v", err)
	}
	return store
}

// Assert：摘要、用户状态和数据库创建时间正确。
