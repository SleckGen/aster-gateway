package sqlstore

import (
	"context"
	"fmt"
	"testing"
)

// TestOpenPingAndMigrateAreIdempotent 验证连接、探活和重复迁移行为。
func TestOpenPingAndMigrateAreIdempotent(t *testing.T) {
	// Arrange：创建单连接共享内存 SQLite。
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

	// Act：探活并连续执行两次迁移。
	if err := store.Ping(ctx); err != nil {
		t.Fatalf("Ping() error = %v", err)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("first Migrate() error = %v", err)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate() error = %v", err)
	}

	// Assert：迁移版本只记录四条且业务表可用。
	var count int
	if err := store.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM schema_migrations").Scan(&count); err != nil {
		t.Fatalf("count migrations: %v", err)
	}
	if count != 4 {
		t.Fatalf("migration count = %d, want 4", count)
	}
	if _, err := store.db.ExecContext(ctx, "INSERT INTO system_metadata(key, value) VALUES (?, ?)", "schema", "ready"); err != nil {
		t.Fatalf("use system_metadata: %v", err)
	}
}

// TestOpenRejectsUnknownDriver 验证未注册数据库驱动会在启动阶段失败。
func TestOpenRejectsUnknownDriver(t *testing.T) {
	// Act / Assert：使用不存在驱动打开数据库必须返回错误。
	_, err := Open(context.Background(), Options{Driver: "missing", DSN: "unused", MaxOpenConns: 1})
	if err == nil {
		t.Fatal("Open() error = nil, want error")
	}
}
