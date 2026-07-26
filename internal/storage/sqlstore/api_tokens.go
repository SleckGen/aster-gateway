package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"aster-gateway/internal/apitoken"
	"aster-gateway/internal/identity"
)

// apiTokenColumns 统一令牌及所属用户状态的查询字段顺序。
const apiTokenColumns = `
	t.id,
	t.user_id,
	t.name,
	t.prefix,
	t.secret_hash,
	t.status,
	t.expires_at,
	t.last_used_at,
	t.created_at,
	t.revoked_at,
	u.status
`

// CreateAPIToken 仅为当前启用的用户插入 API 令牌。
func (s *Store) CreateAPIToken(ctx context.Context, token apitoken.Token) (apitoken.Token, error) {
	// 1. 使用 INSERT ... SELECT 在单条语句中确认所属用户仍然启用。
	result, err := s.db.ExecContext(ctx, `
		INSERT INTO api_tokens (
			id, user_id, name, prefix, secret_hash, status, expires_at
		)
		SELECT ?, ?, ?, ?, ?, ?, ?
		FROM users
		WHERE id = ? AND status = ?
	`,
		token.ID,
		token.UserID,
		token.Name,
		token.Prefix,
		token.SecretHash,
		token.Status,
		token.ExpiresAt,
		token.UserID,
		identity.StatusActive,
	)
	if err != nil {
		return apitoken.Token{}, fmt.Errorf("insert API token: %w", err)
	}
	// 2. 没有插入行表示用户不存在或已经禁用。
	affected, err := result.RowsAffected()
	if err != nil {
		return apitoken.Token{}, fmt.Errorf("read inserted API token count: %w", err)
	}
	if affected == 0 {
		return apitoken.Token{}, apitoken.ErrOwnerUnavailable
	}
	// 3. 重新读取数据库生成的创建时间和关联用户状态。
	return s.APITokenByID(ctx, token.ID)
}

// APITokenByID 查询令牌元数据并联结所属用户当前状态。
func (s *Store) APITokenByID(ctx context.Context, id string) (apitoken.Token, error) {
	// JOIN 保证验证流程取得实时用户状态。
	row := s.db.QueryRowContext(ctx, `
		SELECT `+apiTokenColumns+`
		FROM api_tokens t
		JOIN users u ON u.id = t.user_id
		WHERE t.id = ?
	`, id)
	return scanAPIToken(row)
}

// ListAPITokens 按可选用户 ID 筛选并稳定排序令牌。
func (s *Store) ListAPITokens(ctx context.Context, userID string) ([]apitoken.Token, error) {
	// 1. 构建固定基础查询，字段顺序与 scanAPIToken 一致。
	query := `
		SELECT ` + apiTokenColumns + `
		FROM api_tokens t
		JOIN users u ON u.id = t.user_id
	`
	// arguments 保存动态筛选条件对应的绑定参数。
	var arguments []any
	// 2. 仅在调用方提供用户 ID 时追加参数化 WHERE 条件。
	if userID != "" {
		query += " WHERE t.user_id = ?"
		arguments = append(arguments, userID)
	}
	query += " ORDER BY t.created_at DESC, t.id ASC"

	// 3. 执行查询并确保结果集最终关闭。
	rows, err := s.db.QueryContext(ctx, query, arguments...)
	if err != nil {
		return nil, fmt.Errorf("query API tokens: %w", err)
	}
	defer rows.Close()

	// 4. 初始化空切片并逐行扫描令牌。
	tokens := make([]apitoken.Token, 0)
	for rows.Next() {
		token, err := scanAPIToken(rows)
		if err != nil {
			return nil, err
		}
		tokens = append(tokens, token)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate API tokens: %w", err)
	}
	// 5. 返回不包含明文 secret 的令牌实体列表。
	return tokens, nil
}

// RevokeAPIToken 幂等撤销令牌并保留首次撤销时间。
func (s *Store) RevokeAPIToken(ctx context.Context, id string, revokedAt time.Time) error {
	// 1. COALESCE 保证重复撤销不会覆盖首次撤销时间。
	result, err := s.db.ExecContext(ctx, `
		UPDATE api_tokens
		SET status = ?, revoked_at = COALESCE(revoked_at, ?)
		WHERE id = ?
	`, apitoken.StatusRevoked, revokedAt, id)
	if err != nil {
		return fmt.Errorf("update revoked API token: %w", err)
	}
	// 2. 根据受影响行数区分令牌不存在。
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read revoked API token count: %w", err)
	}
	if affected == 0 {
		return apitoken.ErrTokenNotFound
	}
	return nil
}

// MarkAPITokenUsed 记录最近使用时间，并再次确认令牌及用户仍然启用。
func (s *Store) MarkAPITokenUsed(ctx context.Context, id string, usedAt time.Time) error {
	// 1. 单条更新语句关闭查询后并发撤销或用户禁用的窗口，并保证使用时间单调前进。
	result, err := s.db.ExecContext(ctx, `
		UPDATE api_tokens
		SET last_used_at = CASE
			WHEN last_used_at IS NULL OR last_used_at < ? THEN ?
			ELSE last_used_at
		END
		WHERE id = ?
			AND status = ?
			AND EXISTS (
				SELECT 1
				FROM users
				WHERE users.id = api_tokens.user_id
					AND users.status = ?
			)
	`, usedAt, usedAt, id, apitoken.StatusActive, identity.StatusActive)
	if err != nil {
		return fmt.Errorf("update API token usage: %w", err)
	}
	// 2. 未更新任何行统一表示令牌当前已经不可验证。
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read used API token count: %w", err)
	}
	if affected == 0 {
		return apitoken.ErrInvalidAPIToken
	}
	return nil
}

// scanAPIToken 按 apiTokenColumns 固定顺序扫描令牌和用户状态。
func scanAPIToken(source scanner) (apitoken.Token, error) {
	// token 接收非空字段，三个 NullTime 接收可选时间列。
	var token apitoken.Token
	var expiresAt sql.NullTime
	var lastUsedAt sql.NullTime
	var revokedAt sql.NullTime
	if err := source.Scan(
		&token.ID,
		&token.UserID,
		&token.Name,
		&token.Prefix,
		&token.SecretHash,
		&token.Status,
		&expiresAt,
		&lastUsedAt,
		&token.CreatedAt,
		&revokedAt,
		&token.OwnerStatus,
	); err != nil {
		// 将 database/sql 未找到错误转换为令牌领域错误。
		if errors.Is(err, sql.ErrNoRows) {
			return apitoken.Token{}, apitoken.ErrTokenNotFound
		}
		return apitoken.Token{}, fmt.Errorf("scan API token: %w", err)
	}
	// 可选时间统一转换为 UTC 指针。
	token.ExpiresAt = nullableTime(expiresAt)
	token.LastUsedAt = nullableTime(lastUsedAt)
	token.RevokedAt = nullableTime(revokedAt)
	return token, nil
}

// nullableTime 把 sql.NullTime 转换为可选 UTC 时间指针。
func nullableTime(value sql.NullTime) *time.Time {
	// 无数据库值时返回 nil，供 JSON 编码为 null 或省略。
	if !value.Valid {
		return nil
	}
	// 复制规范化时间，避免返回指向局部 NullTime 字段的指针。
	normalized := value.Time.UTC()
	return &normalized
}
