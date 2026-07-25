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

func (s *Store) CreateAPIToken(ctx context.Context, token apitoken.Token) (apitoken.Token, error) {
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
	affected, err := result.RowsAffected()
	if err != nil {
		return apitoken.Token{}, fmt.Errorf("read inserted API token count: %w", err)
	}
	if affected == 0 {
		return apitoken.Token{}, apitoken.ErrOwnerUnavailable
	}
	return s.APITokenByID(ctx, token.ID)
}

func (s *Store) APITokenByID(ctx context.Context, id string) (apitoken.Token, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT `+apiTokenColumns+`
		FROM api_tokens t
		JOIN users u ON u.id = t.user_id
		WHERE t.id = ?
	`, id)
	return scanAPIToken(row)
}

func (s *Store) ListAPITokens(ctx context.Context, userID string) ([]apitoken.Token, error) {
	query := `
		SELECT ` + apiTokenColumns + `
		FROM api_tokens t
		JOIN users u ON u.id = t.user_id
	`
	var arguments []any
	if userID != "" {
		query += " WHERE t.user_id = ?"
		arguments = append(arguments, userID)
	}
	query += " ORDER BY t.created_at DESC, t.id ASC"

	rows, err := s.db.QueryContext(ctx, query, arguments...)
	if err != nil {
		return nil, fmt.Errorf("query API tokens: %w", err)
	}
	defer rows.Close()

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
	return tokens, nil
}

func (s *Store) RevokeAPIToken(ctx context.Context, id string, revokedAt time.Time) error {
	result, err := s.db.ExecContext(ctx, `
		UPDATE api_tokens
		SET status = ?, revoked_at = COALESCE(revoked_at, ?)
		WHERE id = ?
	`, apitoken.StatusRevoked, revokedAt, id)
	if err != nil {
		return fmt.Errorf("update revoked API token: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read revoked API token count: %w", err)
	}
	if affected == 0 {
		return apitoken.ErrTokenNotFound
	}
	return nil
}

func (s *Store) MarkAPITokenUsed(ctx context.Context, id string, usedAt time.Time) error {
	result, err := s.db.ExecContext(ctx, `
		UPDATE api_tokens
		SET last_used_at = ?
		WHERE id = ?
			AND status = ?
			AND EXISTS (
				SELECT 1
				FROM users
				WHERE users.id = api_tokens.user_id
					AND users.status = ?
			)
	`, usedAt, id, apitoken.StatusActive, identity.StatusActive)
	if err != nil {
		return fmt.Errorf("update API token usage: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read used API token count: %w", err)
	}
	if affected == 0 {
		return apitoken.ErrInvalidAPIToken
	}
	return nil
}

func scanAPIToken(source scanner) (apitoken.Token, error) {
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
		if errors.Is(err, sql.ErrNoRows) {
			return apitoken.Token{}, apitoken.ErrTokenNotFound
		}
		return apitoken.Token{}, fmt.Errorf("scan API token: %w", err)
	}
	token.ExpiresAt = nullableTime(expiresAt)
	token.LastUsedAt = nullableTime(lastUsedAt)
	token.RevokedAt = nullableTime(revokedAt)
	return token, nil
}

func nullableTime(value sql.NullTime) *time.Time {
	if !value.Valid {
		return nil
	}
	normalized := value.Time.UTC()
	return &normalized
}
