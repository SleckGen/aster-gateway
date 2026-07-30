package sqlstore

import (
	"context"
	"database/sql"
	"fmt"

	"aster-gateway/internal/provider"
)

// migrationApply 定义需要使用 Go 逻辑完成的数据迁移步骤。
type migrationApply func(context.Context, *sql.Tx) error

// migration 描述一个按版本顺序执行的数据库结构变更。
type migration struct {
	// version 是全局递增且不可复用的迁移版本号。
	version int
	// name 是便于诊断和审计的稳定迁移名称。
	name string
	// query 是在迁移事务中执行的 SQL。
	query string
	// apply 在迁移需要数据规范化时替代单一 SQL 文本执行。
	apply migrationApply
}

// migrations 按版本升序列出应用当前全部结构迁移。
var migrations = []migration{
	{
		version: 1,
		name:    "create_system_metadata",
		query: `CREATE TABLE system_metadata (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
	},
	{
		version: 2,
		name:    "create_users",
		query: `CREATE TABLE users (
			id TEXT PRIMARY KEY,
			email TEXT NOT NULL UNIQUE COLLATE NOCASE,
			password_hash TEXT NOT NULL,
			role TEXT NOT NULL CHECK (role IN ('admin', 'operator')),
			status TEXT NOT NULL CHECK (status IN ('active', 'disabled')),
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
	},
	{
		version: 3,
		name:    "create_api_tokens",
		query: `CREATE TABLE api_tokens (
			id TEXT PRIMARY KEY,
			user_id TEXT NOT NULL,
			name TEXT NOT NULL,
			prefix TEXT NOT NULL,
			secret_hash TEXT NOT NULL,
			status TEXT NOT NULL CHECK (status IN ('active', 'revoked')),
			expires_at TIMESTAMP NULL,
			last_used_at TIMESTAMP NULL,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			revoked_at TIMESTAMP NULL,
			FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
		)`,
	},
	{
		version: 4,
		name:    "create_provider_channels",
		query: `CREATE TABLE provider_channels (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL UNIQUE COLLATE NOCASE,
			provider TEXT NOT NULL,
			base_url TEXT NOT NULL,
			encrypted_credential TEXT NOT NULL,
			status TEXT NOT NULL CHECK (status IN ('active', 'disabled')),
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
	},
	{
		version: 5,
		name:    "add_provider_channel_name_key",
		apply:   migrateProviderChannelNameKey,
	},
	{
		version: 6,
		name:    "add_provider_channel_routing",
		apply:   migrateProviderChannelRouting,
	},
}

const (
	// createMigrationsTable 创建用于记录已应用版本的元数据表。
	createMigrationsTable = `CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY,
		name TEXT NOT NULL,
		applied_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
	)`
	// legacyProviderChannelColumnsV4 冻结第 4 版渠道表的精确列顺序。
	legacyProviderChannelColumnsV4 = `
		id,
		name,
		provider,
		base_url,
		encrypted_credential,
		status,
		created_at,
		updated_at
	`
)

// migrateProviderChannelNameKey 用 Go Unicode 折叠键重建渠道表并保持迁移原子性。
func migrateProviderChannelNameKey(ctx context.Context, tx *sql.Tx) error {
	// 1. 新表使用 name_key 唯一约束替代 SQLite 仅支持 ASCII 的 NOCASE。
	if _, err := tx.ExecContext(ctx, `CREATE TABLE provider_channels_v5 (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		name_key TEXT NOT NULL UNIQUE,
		provider TEXT NOT NULL,
		base_url TEXT NOT NULL,
		encrypted_credential TEXT NOT NULL,
		status TEXT NOT NULL CHECK (status IN ('active', 'disabled')),
		created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
		updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
	)`); err != nil {
		return fmt.Errorf("create provider channel name-key table: %w", err)
	}

	// 2. 先把旧数据完整读入内存，避免在活动结果集上同时重建同一数据库结构。
	rows, err := tx.QueryContext(ctx, "SELECT "+legacyProviderChannelColumnsV4+" FROM provider_channels ORDER BY id")
	if err != nil {
		return fmt.Errorf("read provider channels for name-key migration: %w", err)
	}
	// channels 保存等待写入新表的旧渠道实体，凭据始终保持密文形态。
	channels := make([]provider.Channel, 0)
	for rows.Next() {
		channel, err := scanLegacyProviderChannelV4(rows)
		if err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan provider channel for name-key migration: %w", err)
		}
		channels = append(channels, channel)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close provider channel migration rows: %w", err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate provider channel migration rows: %w", err)
	}

	// 3. 使用与新建渠道完全相同的 Unicode 折叠算法回填唯一键。
	for _, channel := range channels {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO provider_channels_v5 (
				id, name, name_key, provider, base_url, encrypted_credential,
				status, created_at, updated_at
			)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			channel.ID,
			channel.Name,
			provider.NameKey(channel.Name),
			channel.Provider,
			channel.BaseURL,
			channel.EncryptedCredential,
			channel.Status,
			channel.CreatedAt,
			channel.UpdatedAt,
		); err != nil {
			return fmt.Errorf("backfill provider channel name key: %w", err)
		}
	}

	// 4. 只有全部旧数据通过唯一约束后才替换正式表。
	if _, err := tx.ExecContext(ctx, "DROP TABLE provider_channels"); err != nil {
		return fmt.Errorf("drop legacy provider channel table: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "ALTER TABLE provider_channels_v5 RENAME TO provider_channels"); err != nil {
		return fmt.Errorf("activate provider channel name-key table: %w", err)
	}
	return nil
}

// scanLegacyProviderChannelV4 只扫描第 4 版表的八个历史字段。
func scanLegacyProviderChannelV4(source scanner) (provider.Channel, error) {
	// 该扫描器不得依赖最新渠道列，确保历史迁移不会随领域实体演进而失效。
	var channel provider.Channel
	if err := source.Scan(
		&channel.ID,
		&channel.Name,
		&channel.Provider,
		&channel.BaseURL,
		&channel.EncryptedCredential,
		&channel.Status,
		&channel.CreatedAt,
		&channel.UpdatedAt,
	); err != nil {
		return provider.Channel{}, fmt.Errorf("scan legacy provider channel: %w", err)
	}
	return channel, nil
}

// migrateProviderChannelRouting 为既有渠道补充优先级、权重和启用候选索引。
func migrateProviderChannelRouting(ctx context.Context, tx *sql.Tx) error {
	// 1. 默认优先级保证既有渠道升级后处于相同路由层级。
	if _, err := tx.ExecContext(ctx, `
		ALTER TABLE provider_channels
		ADD COLUMN priority INTEGER NOT NULL DEFAULT 100
		CHECK (typeof(priority) = 'integer' AND priority BETWEEN 0 AND 1000)
	`); err != nil {
		return fmt.Errorf("add provider channel priority: %w", err)
	}
	// 2. 默认权重保持既有渠道之间的等权行为，并拒绝零权重停用语义。
	if _, err := tx.ExecContext(ctx, `
		ALTER TABLE provider_channels
		ADD COLUMN weight INTEGER NOT NULL DEFAULT 100
		CHECK (typeof(weight) = 'integer' AND weight BETWEEN 1 AND 1000)
	`); err != nil {
		return fmt.Errorf("add provider channel weight: %w", err)
	}
	// 3. 部分索引覆盖按服务商、优先级和 ID 读取启用候选的稳定查询。
	if _, err := tx.ExecContext(ctx, `
		CREATE INDEX provider_channels_active_routing_idx
		ON provider_channels(provider, priority, id)
		WHERE status = 'active'
	`); err != nil {
		return fmt.Errorf("create active provider channel routing index: %w", err)
	}
	return nil
}

// Migrate 在单个事务中按版本顺序应用尚未执行的数据库迁移。
func (s *Store) Migrate(ctx context.Context) error {
	// 1. 开始事务，任意迁移失败都会触发延迟回滚。
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin migrations: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// 2. 确保迁移记录表存在。
	if _, err := tx.ExecContext(ctx, createMigrationsTable); err != nil {
		return fmt.Errorf("create migrations table: %w", err)
	}

	// 3. 读取已经应用的版本并建立快速查找集合。
	rows, err := tx.QueryContext(ctx, "SELECT version FROM schema_migrations")
	if err != nil {
		return fmt.Errorf("list migrations: %w", err)
	}
	// applied 记录数据库中已经完成的版本号。
	applied := make(map[int]bool)
	for rows.Next() {
		var version int
		if err := rows.Scan(&version); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan migration: %w", err)
		}
		applied[version] = true
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close migration rows: %w", err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate migrations: %w", err)
	}

	// 4. 依次执行缺失迁移，并在同一事务中写入版本记录。
	for _, item := range migrations {
		if applied[item.version] {
			continue
		}
		// migrationErr 保存 SQL 迁移或 Go 数据迁移的统一结果。
		var migrationErr error
		if item.apply != nil {
			migrationErr = item.apply(ctx, tx)
		} else {
			_, migrationErr = tx.ExecContext(ctx, item.query)
		}
		if migrationErr != nil {
			return fmt.Errorf("apply migration %d (%s): %w", item.version, item.name, migrationErr)
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO schema_migrations(version, name) VALUES (?, ?)",
			item.version, item.name,
		); err != nil {
			return fmt.Errorf("record migration %d (%s): %w", item.version, item.name, err)
		}
	}

	// 5. 只有全部迁移和记录成功后才一次性提交。
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migrations: %w", err)
	}
	return nil
}
