package sqlstore

import (
	"context"
	"database/sql"
	"fmt"

	"aster-gateway/internal/apitoken"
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
	{
		version: 7,
		name:    "add_usage_accounting",
		apply:   migrateUsageAccounting,
	},
	{
		version: 8,
		name:    "create_audit_events",
		query: `CREATE TABLE audit_events (
			id TEXT PRIMARY KEY,
			request_id TEXT NOT NULL,
			actor_user_id TEXT NULL,
			api_token_id TEXT NULL,
			action TEXT NOT NULL CHECK (action IN (
				'auth.login', 'user.create', 'api_token.create', 'api_token.revoke',
				'api_token.quota.update', 'provider_channel.create',
				'provider_channel.status.update', 'provider_channel.credential.rotate',
				'provider_channel.routing.update', 'model.chat_completions', 'model.responses'
			)),
			outcome TEXT NOT NULL CHECK (outcome IN ('success', 'denied', 'rejected', 'failure')),
			subject_type TEXT NULL CHECK (
				subject_type IS NULL OR subject_type IN ('user', 'api_token', 'provider_channel')
			),
			subject_id TEXT NULL,
			source_ip TEXT NOT NULL,
			http_status INTEGER NOT NULL CHECK (http_status BETWEEN 100 AND 599),
			created_at TIMESTAMP NOT NULL
		);
		CREATE INDEX audit_events_created_idx ON audit_events(created_at DESC, id DESC);
		CREATE INDEX audit_events_action_idx ON audit_events(action, created_at DESC, id DESC);
		CREATE INDEX audit_events_actor_idx ON audit_events(actor_user_id, created_at DESC, id DESC)
			WHERE actor_user_id IS NOT NULL;
		CREATE INDEX audit_events_token_idx ON audit_events(api_token_id, created_at DESC, id DESC)
			WHERE api_token_id IS NOT NULL;`,
	},
	// 第九版迁移扩展审计动作约束，并在原子事务中保留已有事件与查询索引。
	{
		version: 9,
		name:    "add_user_status_audit_action",
		query: `CREATE TABLE audit_events_v9 (
			id TEXT PRIMARY KEY,
			request_id TEXT NOT NULL,
			actor_user_id TEXT NULL,
			api_token_id TEXT NULL,
			action TEXT NOT NULL CHECK (action IN (
				'auth.login', 'user.create', 'user.status.update',
				'api_token.create', 'api_token.revoke', 'api_token.quota.update',
				'provider_channel.create', 'provider_channel.status.update',
				'provider_channel.credential.rotate', 'provider_channel.routing.update',
				'model.chat_completions', 'model.responses'
			)),
			outcome TEXT NOT NULL CHECK (outcome IN ('success', 'denied', 'rejected', 'failure')),
			subject_type TEXT NULL CHECK (
				subject_type IS NULL OR subject_type IN ('user', 'api_token', 'provider_channel')
			),
			subject_id TEXT NULL,
			source_ip TEXT NOT NULL,
			http_status INTEGER NOT NULL CHECK (http_status BETWEEN 100 AND 599),
			created_at TIMESTAMP NOT NULL
		);
		INSERT INTO audit_events_v9 (
			id, request_id, actor_user_id, api_token_id, action, outcome,
			subject_type, subject_id, source_ip, http_status, created_at
		)
		SELECT
			id, request_id, actor_user_id, api_token_id, action, outcome,
			subject_type, subject_id, source_ip, http_status, created_at
		FROM audit_events;
		DROP TABLE audit_events;
		ALTER TABLE audit_events_v9 RENAME TO audit_events;
		CREATE INDEX audit_events_created_idx ON audit_events(created_at DESC, id DESC);
		CREATE INDEX audit_events_action_idx ON audit_events(action, created_at DESC, id DESC);
		CREATE INDEX audit_events_actor_idx ON audit_events(actor_user_id, created_at DESC, id DESC)
			WHERE actor_user_id IS NOT NULL;
		CREATE INDEX audit_events_token_idx ON audit_events(api_token_id, created_at DESC, id DESC)
			WHERE api_token_id IS NOT NULL;`,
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

// migrateUsageAccounting 为 API 令牌补充额度计数器并创建用量状态机表。
func migrateUsageAccounting(ctx context.Context, tx *sql.Tx) error {
	// 1. 可选总额度使用 NULL 表示无限，并限制在 JSON 安全整数范围内。
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
		ALTER TABLE api_tokens
		ADD COLUMN output_token_limit INTEGER NULL
		CHECK (
			output_token_limit IS NULL OR
			(typeof(output_token_limit) = 'integer' AND output_token_limit BETWEEN 1 AND %d)
		)
	`, apitoken.MaxOutputTokenLimit)); err != nil {
		return fmt.Errorf("add API token output limit: %w", err)
	}
	// 2. 已结算与执行中预留计数器均从零开始，并保持非负安全整数约束。
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
		ALTER TABLE api_tokens
		ADD COLUMN output_tokens_used INTEGER NOT NULL DEFAULT 0
		CHECK (typeof(output_tokens_used) = 'integer' AND output_tokens_used BETWEEN 0 AND %d)
	`, apitoken.MaxOutputTokenLimit)); err != nil {
		return fmt.Errorf("add API token used output counter: %w", err)
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
		ALTER TABLE api_tokens
		ADD COLUMN output_tokens_reserved INTEGER NOT NULL DEFAULT 0
		CHECK (
			typeof(output_tokens_reserved) = 'integer' AND
			output_tokens_reserved BETWEEN 0 AND %d AND
			(output_token_limit IS NULL OR output_tokens_used <= output_token_limit - output_tokens_reserved)
		)
	`, apitoken.MaxOutputTokenLimit)); err != nil {
		return fmt.Errorf("add API token reserved output counter: %w", err)
	}

	// 3. 用量表冻结请求预留、成功结算和失败释放三种互斥状态。
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
		CREATE TABLE usage_records (
			id TEXT PRIMARY KEY,
			api_token_id TEXT NOT NULL,
			user_id TEXT NOT NULL,
			operation TEXT NOT NULL CHECK (operation IN ('chat_completions', 'responses')),
			max_output_tokens INTEGER NULL CHECK (
				max_output_tokens IS NULL OR
				(typeof(max_output_tokens) = 'integer' AND max_output_tokens BETWEEN 1 AND %d)
			),
			reserved_output_tokens INTEGER NOT NULL CHECK (
				typeof(reserved_output_tokens) = 'integer' AND
				reserved_output_tokens BETWEEN 0 AND %d AND
				reserved_output_tokens = COALESCE(max_output_tokens, 0)
			),
			status TEXT NOT NULL CHECK (status IN ('reserved', 'settled', 'released')),
			provider TEXT NULL CHECK (provider IS NULL OR provider IN ('openai', 'anthropic', 'gemini')),
			channel_id TEXT NULL,
			model TEXT NULL,
			input_tokens INTEGER NULL CHECK (input_tokens IS NULL OR input_tokens BETWEEN 0 AND %d),
			output_tokens INTEGER NULL CHECK (output_tokens IS NULL OR output_tokens BETWEEN 0 AND %d),
			total_tokens INTEGER NULL CHECK (total_tokens IS NULL OR total_tokens BETWEEN 0 AND %d),
			created_at TIMESTAMP NOT NULL,
			expires_at TIMESTAMP NOT NULL CHECK (expires_at > created_at),
			settled_at TIMESTAMP NULL,
			released_at TIMESTAMP NULL,
			CHECK (
				(status = 'reserved' AND provider IS NULL AND channel_id IS NULL AND model IS NULL AND
				 input_tokens IS NULL AND output_tokens IS NULL AND total_tokens IS NULL AND
				 settled_at IS NULL AND released_at IS NULL) OR
				(status = 'settled' AND provider IS NOT NULL AND channel_id IS NOT NULL AND channel_id <> '' AND
				 model IS NOT NULL AND model <> '' AND input_tokens IS NOT NULL AND output_tokens IS NOT NULL AND
				 total_tokens IS NOT NULL AND total_tokens = input_tokens + output_tokens AND
				 settled_at IS NOT NULL AND released_at IS NULL) OR
				(status = 'released' AND provider IS NULL AND channel_id IS NULL AND model IS NULL AND
				 input_tokens IS NULL AND output_tokens IS NULL AND total_tokens IS NULL AND
				 settled_at IS NULL AND released_at IS NOT NULL)
			),
			FOREIGN KEY (api_token_id) REFERENCES api_tokens(id) ON DELETE RESTRICT,
			FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE RESTRICT
		)
	`,
		apitoken.MaxOutputTokenLimit,
		apitoken.MaxOutputTokenLimit,
		apitoken.MaxOutputTokenLimit,
		apitoken.MaxOutputTokenLimit,
		apitoken.MaxOutputTokenLimit,
	)); err != nil {
		return fmt.Errorf("create usage records table: %w", err)
	}
	// 4. 两个索引分别服务过期预留清理和后台已结算用量查询。
	if _, err := tx.ExecContext(ctx, `
		CREATE INDEX usage_records_pending_idx
		ON usage_records(api_token_id, expires_at, id)
		WHERE status = 'reserved'
	`); err != nil {
		return fmt.Errorf("create pending usage index: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE INDEX usage_records_settled_idx
		ON usage_records(settled_at DESC, id DESC)
		WHERE status = 'settled'
	`); err != nil {
		return fmt.Errorf("create settled usage index: %w", err)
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
