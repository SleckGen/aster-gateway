package sqlstore

import (
	"context"
	"fmt"
	"testing"

	"aster-gateway/internal/provider"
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

	// Assert：迁移版本只记录五条且业务表可用。
	var count int
	if err := store.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM schema_migrations").Scan(&count); err != nil {
		t.Fatalf("count migrations: %v", err)
	}
	if count != 5 {
		t.Fatalf("migration count = %d, want 5", count)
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

// TestMigrateBackfillsProviderChannelNameKey 验证 Day05 旧表数据会获得 Unicode 折叠唯一键。
func TestMigrateBackfillsProviderChannelNameKey(t *testing.T) {
	// Arrange：创建只应用到版本 4 的内存数据库。
	ctx := context.Background()
	store, err := Open(ctx, Options{
		Driver:       "sqlite",
		DSN:          fmt.Sprintf("file:%s-legacy?mode=memory&cache=shared", t.Name()),
		MaxOpenConns: 1,
		MaxIdleConns: 1,
	})
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.db.ExecContext(ctx, createMigrationsTable); err != nil {
		t.Fatalf("create migrations table: %v", err)
	}
	for _, item := range migrations[:4] {
		if _, err := store.db.ExecContext(ctx, item.query); err != nil {
			t.Fatalf("apply legacy migration %d: %v", item.version, err)
		}
		if _, err := store.db.ExecContext(
			ctx,
			"INSERT INTO schema_migrations(version, name) VALUES (?, ?)",
			item.version,
			item.name,
		); err != nil {
			t.Fatalf("record legacy migration %d: %v", item.version, err)
		}
	}
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO provider_channels (
			id, name, provider, base_url, encrypted_credential, status
		)
		VALUES (?, ?, ?, ?, ?, ?)
	`,
		"00112233445566778899aabbccddeeff",
		"ÄSTER",
		provider.KindOpenAI,
		"https://api.openai.com/v1",
		"v1.legacy-encrypted",
		provider.StatusDisabled,
	); err != nil {
		t.Fatalf("insert legacy provider channel: %v", err)
	}

	// Act：应用新增的 Unicode 名称键迁移。
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("Migrate() error = %v", err)
	}

	// Assert：旧行已回填规范键，并且大小写等价的新名称受到唯一约束。
	var storedKey string
	if err := store.db.QueryRowContext(
		ctx,
		"SELECT name_key FROM provider_channels WHERE id = ?",
		"00112233445566778899aabbccddeeff",
	).Scan(&storedKey); err != nil {
		t.Fatalf("read migrated name key: %v", err)
	}
	if storedKey != provider.NameKey("äster") {
		t.Fatalf("migrated name key = %q", storedKey)
	}
	if _, err := store.CreateProviderChannel(ctx, provider.Channel{
		ID:                  "ffeeddccbbaa99887766554433221100",
		Name:                "äster",
		Provider:            provider.KindOpenAI,
		BaseURL:             "https://api.openai.com/v1",
		EncryptedCredential: "v1.new-encrypted",
		Status:              provider.StatusDisabled,
	}); err != provider.ErrNameConflict {
		t.Fatalf("Unicode duplicate after migration error = %v", err)
	}
}
