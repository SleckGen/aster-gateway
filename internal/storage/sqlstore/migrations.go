package sqlstore

import (
	"context"
	"fmt"
)

// migration 描述一个按版本顺序执行的数据库结构变更。
type migration struct {
	// version 是全局递增且不可复用的迁移版本号。
	version int
	// name 是便于诊断和审计的稳定迁移名称。
	name string
	// query 是在迁移事务中执行的 SQL。
	query string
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
}

// createMigrationsTable 创建用于记录已应用版本的元数据表。
const createMigrationsTable = `CREATE TABLE IF NOT EXISTS schema_migrations (
	version INTEGER PRIMARY KEY,
	name TEXT NOT NULL,
	applied_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
)`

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
		if _, err := tx.ExecContext(ctx, item.query); err != nil {
			return fmt.Errorf("apply migration %d (%s): %w", item.version, item.name, err)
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
