package apitoken

import (
	"context"
	"errors"
	"time"

	"aster-gateway/internal/identity"
)

type Status string

const (
	StatusActive  Status = "active"
	StatusRevoked Status = "revoked"
)

type Token struct {
	ID          string          `json:"id"`
	UserID      string          `json:"user_id"`
	Name        string          `json:"name"`
	Prefix      string          `json:"prefix"`
	SecretHash  string          `json:"-"`
	Status      Status          `json:"status"`
	ExpiresAt   *time.Time      `json:"expires_at"`
	LastUsedAt  *time.Time      `json:"last_used_at"`
	CreatedAt   time.Time       `json:"created_at"`
	RevokedAt   *time.Time      `json:"revoked_at,omitempty"`
	OwnerStatus identity.Status `json:"-"`
}

type Principal struct {
	TokenID string
	UserID  string
}

var (
	ErrInvalidAPIToken  = errors.New("invalid API token")
	ErrOwnerUnavailable = errors.New("token owner is unavailable")
	ErrTokenNotFound    = errors.New("API token not found")
)

type ValidationError struct {
	Message string
}

func (e *ValidationError) Error() string {
	return e.Message
}

type Store interface {
	CreateAPIToken(context.Context, Token) (Token, error)
	APITokenByID(context.Context, string) (Token, error)
	ListAPITokens(context.Context, string) ([]Token, error)
	RevokeAPIToken(context.Context, string, time.Time) error
	MarkAPITokenUsed(context.Context, string, time.Time) error
}
