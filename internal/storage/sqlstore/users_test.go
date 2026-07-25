package sqlstore

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"aster-gateway/internal/identity"
)

// TestUserRepositoryLifecycle 验证用户创建、查询、冲突、状态更新和列表。
func TestUserRepositoryLifecycle(t *testing.T) {
	// Arrange：创建并迁移内存数据库。
	ctx := context.Background()
	store, err := Open(ctx, Options{
		Driver:       "sqlite",
		DSN:          fmt.Sprintf("file:%s-users?mode=memory&cache=shared", t.Name()),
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

	// Act：创建管理员用户。
	created, err := store.CreateUser(ctx, identity.User{
		ID:           "user-1",
		Email:        "admin@example.com",
		PasswordHash: "$hash",
		Role:         identity.RoleAdmin,
		Status:       identity.StatusActive,
	})
	if err != nil {
		t.Fatalf("CreateUser() error = %v", err)
	}
	if created.ID != "user-1" || created.CreatedAt.IsZero() {
		t.Fatalf("unexpected created user: %+v", created)
	}

	byEmail, err := store.UserByEmail(ctx, "ADMIN@example.com")
	if err != nil || byEmail.ID != created.ID {
		t.Fatalf("UserByEmail() = %+v, %v", byEmail, err)
	}

	// Assert：重复邮箱映射为领域冲突错误。
	_, err = store.CreateUser(ctx, identity.User{
		ID:           "user-2",
		Email:        "admin@example.com",
		PasswordHash: "$hash",
		Role:         identity.RoleOperator,
		Status:       identity.StatusActive,
	})
	if !errors.Is(err, identity.ErrEmailConflict) {
		t.Fatalf("duplicate CreateUser() error = %v", err)
	}

	// Act / Assert：禁用用户并检查列表和计数。
	disabled, err := store.UpdateUserStatus(ctx, created.ID, identity.StatusDisabled)
	if err != nil || disabled.Status != identity.StatusDisabled {
		t.Fatalf("UpdateUserStatus() = %+v, %v", disabled, err)
	}

	users, err := store.ListUsers(ctx)
	if err != nil || len(users) != 1 {
		t.Fatalf("ListUsers() = %d users, %v", len(users), err)
	}
	count, err := store.CountUsers(ctx)
	if err != nil || count != 1 {
		t.Fatalf("CountUsers() = %d, %v", count, err)
	}
}

// TestUserRepositoryReturnsNotFound 验证查询和更新缺失用户的领域错误。
func TestUserRepositoryReturnsNotFound(t *testing.T) {
	// Arrange：创建没有用户的已迁移数据库。
	ctx := context.Background()
	store, err := Open(ctx, Options{
		Driver:       "sqlite",
		DSN:          fmt.Sprintf("file:%s-not-found?mode=memory&cache=shared", t.Name()),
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
	// Act / Assert：查询和状态更新都返回 ErrUserNotFound。
	if _, err := store.UserByID(ctx, "missing"); !errors.Is(err, identity.ErrUserNotFound) {
		t.Fatalf("UserByID() error = %v", err)
	}
	if _, err := store.UpdateUserStatus(ctx, "missing", identity.StatusDisabled); !errors.Is(err, identity.ErrUserNotFound) {
		t.Fatalf("UpdateUserStatus() error = %v", err)
	}
}

// Assert：数据库时间已生成且邮箱查询大小写不敏感。
