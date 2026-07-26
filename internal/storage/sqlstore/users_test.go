package sqlstore

import (
	"context"
	"errors"
	"fmt"
	"sync"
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

// TestCreateBootstrapAdminIsAtomic 验证并发引导只能插入一个首位管理员。
func TestCreateBootstrapAdminIsAtomic(t *testing.T) {
	// Arrange：创建空数据库和两个使用不同邮箱的管理员候选。
	ctx := context.Background()
	store := openMigratedStore(t)
	candidates := []identity.User{
		{
			ID:           "bootstrap-admin-1",
			Email:        "first-admin@example.com",
			PasswordHash: "$hash-1",
			Role:         identity.RoleAdmin,
			Status:       identity.StatusActive,
		},
		{
			ID:           "bootstrap-admin-2",
			Email:        "second-admin@example.com",
			PasswordHash: "$hash-2",
			Role:         identity.RoleAdmin,
			Status:       identity.StatusActive,
		},
	}
	// result 保存每个并发创建调用的插入状态和错误。
	type result struct {
		// created 表示本次调用是否实际插入用户。
		created bool
		// err 保存仓储调用错误。
		err error
	}
	results := make(chan result, len(candidates))
	start := make(chan struct{})
	var workers sync.WaitGroup

	// Act：让两个候选同时尝试占据首位管理员。
	for _, candidate := range candidates {
		candidate := candidate
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			_, created, err := store.CreateBootstrapAdmin(ctx, candidate)
			results <- result{created: created, err: err}
		}()
	}
	close(start)
	workers.Wait()
	close(results)

	// Assert：所有调用正常结束，并且只有一个调用实际创建。
	createdCount := 0
	for result := range results {
		if result.err != nil {
			t.Fatalf("CreateBootstrapAdmin() error = %v", result.err)
		}
		if result.created {
			createdCount++
		}
	}
	if createdCount != 1 {
		t.Fatalf("created administrators = %d, want 1", createdCount)
	}
	count, err := store.CountUsers(ctx)
	if err != nil {
		t.Fatalf("CountUsers() error = %v", err)
	}
	if count != 1 {
		t.Fatalf("stored users = %d, want 1", count)
	}
}

// Assert：数据库时间已生成且邮箱查询大小写不敏感。
