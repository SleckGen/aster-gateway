package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"aster-gateway/internal/provider"
	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// providerChannelColumns 统一渠道查询和扫描字段顺序。
const providerChannelColumns = `
	id,
	name,
	provider,
	base_url,
	encrypted_credential,
	status,
	created_at,
	updated_at
`

// CreateProviderChannel 插入渠道并转换名称唯一约束错误。
func (s *Store) CreateProviderChannel(ctx context.Context, channel provider.Channel) (provider.Channel, error) {
	// 1. 数据库只接收认证密文，不存在明文凭据参数。
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO provider_channels (
			id, name, name_key, provider, base_url, encrypted_credential, status
		)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`,
		channel.ID,
		channel.Name,
		provider.NameKey(channel.Name),
		channel.Provider,
		channel.BaseURL,
		channel.EncryptedCredential,
		channel.Status,
	)
	if err != nil {
		// 2. 把大小写不敏感的名称冲突转换为稳定领域错误。
		var sqliteErr *sqlite.Error
		if errors.As(err, &sqliteErr) && sqliteErr.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE {
			return provider.Channel{}, provider.ErrNameConflict
		}
		return provider.Channel{}, fmt.Errorf("insert provider channel: %w", err)
	}
	// 3. 重新读取数据库生成的时间字段。
	return s.ProviderChannelByID(ctx, channel.ID)
}

// ListProviderChannels 按创建时间倒序和 ID 升序返回全部渠道。
func (s *Store) ListProviderChannels(ctx context.Context) ([]provider.Channel, error) {
	// 1. 使用固定字段和稳定顺序执行列表查询。
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+providerChannelColumns+`
		FROM provider_channels
		ORDER BY created_at DESC, id ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("query provider channels: %w", err)
	}
	defer rows.Close()

	// 2. 空切片确保 API 在没有渠道时返回 []。
	channels := make([]provider.Channel, 0)
	for rows.Next() {
		channel, err := scanProviderChannel(rows)
		if err != nil {
			return nil, err
		}
		channels = append(channels, channel)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate provider channels: %w", err)
	}
	return channels, nil
}

// ProviderChannelByID 按公开 ID 查询渠道及其认证密文。
func (s *Store) ProviderChannelByID(ctx context.Context, id string) (provider.Channel, error) {
	// 参数绑定确保渠道 ID 不进入 SQL 文本。
	row := s.db.QueryRowContext(ctx, `
		SELECT `+providerChannelColumns+`
		FROM provider_channels
		WHERE id = ?
	`, id)
	return scanProviderChannel(row)
}

// SoleActiveProviderChannel 返回指定服务商唯一的启用渠道。
func (s *Store) SoleActiveProviderChannel(ctx context.Context, kind provider.Kind) (provider.Channel, error) {
	// 1. 单条查询最多读取两个候选，既建立一致快照也能识别歧义。
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+providerChannelColumns+`
		FROM provider_channels
		WHERE provider = ? AND status = ?
		ORDER BY created_at ASC, id ASC
		LIMIT 2
	`, kind, provider.StatusActive)
	if err != nil {
		return provider.Channel{}, fmt.Errorf("query active provider channels: %w", err)
	}
	defer rows.Close()

	// candidates 最多保存两个带密文的内部渠道，不会进入公开序列化。
	candidates := make([]provider.Channel, 0, 2)
	for rows.Next() {
		channel, err := scanProviderChannel(rows)
		if err != nil {
			return provider.Channel{}, err
		}
		candidates = append(candidates, channel)
	}
	if err := rows.Err(); err != nil {
		return provider.Channel{}, fmt.Errorf("iterate active provider channels: %w", err)
	}

	// 2. 只有唯一候选可以离开仓储层，避免隐式选择任意渠道。
	switch len(candidates) {
	case 0:
		return provider.Channel{}, provider.ErrNoActiveChannel
	case 1:
		return candidates[0], nil
	default:
		return provider.Channel{}, provider.ErrAmbiguousActiveChannels
	}
}

// UpdateProviderChannelStatus 更新渠道状态和修改时间。
func (s *Store) UpdateProviderChannelStatus(ctx context.Context, id string, status provider.Status) (provider.Channel, error) {
	// 1. 单条参数化语句完成状态更新。
	result, err := s.db.ExecContext(ctx, `
		UPDATE provider_channels
		SET status = ?, updated_at = CURRENT_TIMESTAMP
		WHERE id = ?
	`, status, id)
	if err != nil {
		return provider.Channel{}, fmt.Errorf("update provider channel status: %w", err)
	}
	// 2. 根据受影响行数区分渠道不存在。
	affected, err := result.RowsAffected()
	if err != nil {
		return provider.Channel{}, fmt.Errorf("read updated provider channel count: %w", err)
	}
	if affected == 0 {
		return provider.Channel{}, provider.ErrChannelNotFound
	}
	return s.ProviderChannelByID(ctx, id)
}

// UpdateProviderChannelCredential 原子替换渠道认证密文。
func (s *Store) UpdateProviderChannelCredential(ctx context.Context, id, encrypted string) error {
	// 1. 更新语句只接收新密文和公开渠道 ID。
	result, err := s.db.ExecContext(ctx, `
		UPDATE provider_channels
		SET encrypted_credential = ?, updated_at = CURRENT_TIMESTAMP
		WHERE id = ?
	`, encrypted, id)
	if err != nil {
		return fmt.Errorf("update provider channel credential: %w", err)
	}
	// 2. 不存在的渠道返回稳定领域错误。
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read rotated provider channel count: %w", err)
	}
	if affected == 0 {
		return provider.ErrChannelNotFound
	}
	return nil
}

// scanProviderChannel 按固定字段顺序扫描渠道并设置公开凭据状态。
func scanProviderChannel(source scanner) (provider.Channel, error) {
	// channel 接收数据库中的完整持久化实体。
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
		if errors.Is(err, sql.ErrNoRows) {
			return provider.Channel{}, provider.ErrChannelNotFound
		}
		return provider.Channel{}, fmt.Errorf("scan provider channel: %w", err)
	}
	// 只公开是否存在凭据，不公开密文内容或格式。
	channel.CredentialConfigured = channel.EncryptedCredential != ""
	return channel, nil
}
