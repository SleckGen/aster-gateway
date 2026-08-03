package sqlstore

import (
	"context"
	"fmt"
	"testing"
	"time"

	"aster-gateway/internal/audit"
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

	// Assert：迁移版本只记录九条且业务表可用。
	var count int
	if err := store.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM schema_migrations").Scan(&count); err != nil {
		t.Fatalf("count migrations: %v", err)
	}
	if count != 9 {
		t.Fatalf("migration count = %d, want 9", count)
	}
	if _, err := store.db.ExecContext(ctx, "INSERT INTO system_metadata(key, value) VALUES (?, ?)", "schema", "ready"); err != nil {
		t.Fatalf("use system_metadata: %v", err)
	}
	var indexCount int
	if err := store.db.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM sqlite_master
		WHERE type = 'index' AND name = 'provider_channels_active_routing_idx'
	`).Scan(&indexCount); err != nil || indexCount != 1 {
		t.Fatalf("routing index count = %d, %v", indexCount, err)
	}
}

// TestMigrateAuditUserStatusActionFromVersionEight 验证扩展审计动作时保留历史事件和索引能力。
func TestMigrateAuditUserStatusActionFromVersionEight(t *testing.T) {
	// Arrange：创建只应用到审计初版的数据库并写入一条既有用户创建事件。
	ctx := context.Background()
	store, err := Open(ctx, Options{
		Driver:       "sqlite",
		DSN:          fmt.Sprintf("file:%s-audit-v8?mode=memory&cache=shared", t.Name()),
		MaxOpenConns: 1,
		MaxIdleConns: 1,
	})
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	applyMigrationPrefix(t, store, 8)
	createdAt := time.Date(2026, 8, 3, 8, 0, 0, 0, time.UTC)
	existing := audit.Event{
		ID: "00000000000000000000000000000001", RequestID: "request-v8",
		ActorUserID: "admin-1", Action: audit.ActionUserCreate, Outcome: audit.OutcomeSuccess,
		SubjectType: "user", SubjectID: "user-1", SourceIP: "192.0.2.1",
		HTTPStatus: 201, CreatedAt: createdAt,
	}
	if err := store.AppendAuditEvent(ctx, existing); err != nil {
		t.Fatalf("append version-eight event: %v", err)
	}

	// Act：执行新迁移并写入新增的用户状态动作。
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("Migrate() error = %v", err)
	}
	updated := audit.Event{
		ID: "00000000000000000000000000000002", RequestID: "request-v9",
		ActorUserID: "admin-1", Action: audit.ActionUserStatusUpdate, Outcome: audit.OutcomeSuccess,
		SubjectType: "user", SubjectID: "user-1", SourceIP: "192.0.2.1",
		HTTPStatus: 200, CreatedAt: createdAt.Add(time.Second),
	}
	if err := store.AppendAuditEvent(ctx, updated); err != nil {
		t.Fatalf("append version-nine event: %v", err)
	}

	// Assert：历史事件完整保留，新增动作可以通过重建后的动作索引筛选。
	all, err := store.ListAuditEvents(ctx, audit.ListOptions{Limit: 10})
	if err != nil || len(all) != 2 || all[1].ID != existing.ID {
		t.Fatalf("all audit events = %+v, %v", all, err)
	}
	filtered, err := store.ListAuditEvents(ctx, audit.ListOptions{
		Action: audit.ActionUserStatusUpdate,
		Limit:  10,
	})
	if err != nil || len(filtered) != 1 || filtered[0].ID != updated.ID {
		t.Fatalf("filtered audit events = %+v, %v", filtered, err)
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

// TestMigrateBackfillsProviderChannelNameKey 验证旧表数据会获得 Unicode 折叠唯一键。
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
	applyMigrationPrefix(t, store, 4)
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
	var priority int
	var weight int
	if err := store.db.QueryRowContext(
		ctx,
		"SELECT name_key, priority, weight FROM provider_channels WHERE id = ?",
		"00112233445566778899aabbccddeeff",
	).Scan(&storedKey, &priority, &weight); err != nil {
		t.Fatalf("read migrated provider channel: %v", err)
	}
	if storedKey != provider.NameKey("äster") {
		t.Fatalf("migrated name key = %q", storedKey)
	}
	if priority != 100 || weight != 100 {
		t.Fatalf("migrated routing = %d/%d", priority, weight)
	}
	if _, err := store.CreateProviderChannel(ctx, provider.Channel{
		ID:                  "ffeeddccbbaa99887766554433221100",
		Name:                "äster",
		Provider:            provider.KindOpenAI,
		BaseURL:             "https://api.openai.com/v1",
		EncryptedCredential: "v1.new-encrypted",
		Status:              provider.StatusDisabled,
		Priority:            100,
		Weight:              100,
	}); err != provider.ErrNameConflict {
		t.Fatalf("Unicode duplicate after migration error = %v", err)
	}
}

// TestMigrateProviderRoutingFromVersionFive 验证直接前序版本升级会保留完整渠道数据。
func TestMigrateProviderRoutingFromVersionFive(t *testing.T) {
	// 1. 创建只应用到第 5 版的内存数据库并插入固定历史渠道。
	ctx := context.Background()
	store, err := Open(ctx, Options{
		Driver:       "sqlite",
		DSN:          fmt.Sprintf("file:%s-v5?mode=memory&cache=shared", t.Name()),
		MaxOpenConns: 1,
		MaxIdleConns: 1,
	})
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	applyMigrationPrefix(t, store, 5)
	const (
		// channelID 是历史渠道使用的固定公开标识。
		channelID = "00112233445566778899aabbccddeeff"
		// createdAt 是需要跨迁移原样保留的创建时间。
		createdAt = "2026-07-29 12:34:56"
		// updatedAt 是需要跨迁移原样保留的修改时间。
		updatedAt = "2026-07-29 13:45:01"
	)
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO provider_channels (
			id, name, name_key, provider, base_url, encrypted_credential,
			status, created_at, updated_at
		)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		channelID,
		"Version five",
		provider.NameKey("Version five"),
		provider.KindGemini,
		"https://generativelanguage.googleapis.com/v1beta",
		"v1.version-five-encrypted",
		provider.StatusActive,
		createdAt,
		updatedAt,
	); err != nil {
		t.Fatalf("insert version-five provider channel: %v", err)
	}

	// 2. 执行当前迁移后，新增字段必须回填默认值。
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("Migrate() error = %v", err)
	}
	// 以下变量逐项接收迁移后渠道的全部历史字段与新增路由字段。
	var (
		name                string
		nameKey             string
		providerKind        provider.Kind
		baseURL             string
		encryptedCredential string
		status              provider.Status
		priority            int
		weight              int
		storedCreatedAt     string
		storedUpdatedAt     string
	)
	if err := store.db.QueryRowContext(ctx, `
		SELECT
			name, name_key, provider, base_url, encrypted_credential,
			status, priority, weight,
			CAST(created_at AS TEXT), CAST(updated_at AS TEXT)
		FROM provider_channels
		WHERE id = ?
	`, channelID).Scan(
		&name,
		&nameKey,
		&providerKind,
		&baseURL,
		&encryptedCredential,
		&status,
		&priority,
		&weight,
		&storedCreatedAt,
		&storedUpdatedAt,
	); err != nil {
		t.Fatalf("read migrated version-five channel: %v", err)
	}

	// 3. 路由默认值之外的全部历史字段必须逐项保持不变。
	if name != "Version five" ||
		nameKey != provider.NameKey(name) ||
		providerKind != provider.KindGemini ||
		baseURL != "https://generativelanguage.googleapis.com/v1beta" ||
		encryptedCredential != "v1.version-five-encrypted" ||
		status != provider.StatusActive ||
		priority != 100 ||
		weight != 100 ||
		storedCreatedAt != createdAt ||
		storedUpdatedAt != updatedAt {
		t.Fatalf(
			"migrated channel = %q/%q/%q/%q/%q/%q/%d/%d/%q/%q",
			name,
			nameKey,
			providerKind,
			baseURL,
			encryptedCredential,
			status,
			priority,
			weight,
			storedCreatedAt,
			storedUpdatedAt,
		)
	}
}

// applyMigrationPrefix 在独立事务中依次应用并记录指定数量的历史迁移。
func applyMigrationPrefix(t *testing.T, store *Store, count int) {
	t.Helper()
	// 1. 测试数据库必须先具备与生产一致的迁移记录表。
	ctx := context.Background()
	if _, err := store.db.ExecContext(ctx, createMigrationsTable); err != nil {
		t.Fatalf("create migrations table: %v", err)
	}
	// 2. 每个历史迁移及其版本记录使用同一事务提交。
	for _, item := range migrations[:count] {
		tx, err := store.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin legacy migration %d: %v", item.version, err)
		}
		// migrationErr 保存 SQL 与 Go 迁移函数的统一执行结果。
		var migrationErr error
		if item.apply != nil {
			migrationErr = item.apply(ctx, tx)
		} else {
			_, migrationErr = tx.ExecContext(ctx, item.query)
		}
		if migrationErr != nil {
			_ = tx.Rollback()
			t.Fatalf("apply legacy migration %d: %v", item.version, migrationErr)
		}
		if _, err := tx.ExecContext(
			ctx,
			"INSERT INTO schema_migrations(version, name) VALUES (?, ?)",
			item.version,
			item.name,
		); err != nil {
			_ = tx.Rollback()
			t.Fatalf("record legacy migration %d: %v", item.version, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit legacy migration %d: %v", item.version, err)
		}
	}
}
