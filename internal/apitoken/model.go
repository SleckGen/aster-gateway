// Package apitoken 实现下游应用访问网关所需的 API 令牌生命周期。
package apitoken

import (
	"context"
	"errors"
	"time"

	"aster-gateway/internal/identity"
)

// Status 表示下游 API 令牌当前是否可以继续验证。
type Status string

// API 令牌状态枚举用于验证和撤销流程。
const (
	// StatusActive 表示令牌处于可验证状态。
	StatusActive Status = "active"
	// StatusRevoked 表示令牌已经永久撤销。
	StatusRevoked Status = "revoked"
	// MaxOutputTokenLimit 是单个 API 令牌可配置的最大累计输出额度。
	MaxOutputTokenLimit int64 = 9_000_000_000_000_000
)

// Token 是 API 令牌的持久化实体；完整令牌和摘要不会进入公开 JSON。
type Token struct {
	// ID 是令牌可公开查询的随机标识。
	ID string `json:"id"`
	// UserID 是令牌所属后台用户 ID。
	UserID string `json:"user_id"`
	// Name 是管理员提供的令牌用途说明。
	Name string `json:"name"`
	// Prefix 是可以在管理界面安全展示的 ag_<public-id>。
	Prefix string `json:"prefix"`
	// SecretHash 是原始 secret 的 SHA-256 摘要，禁止序列化。
	SecretHash string `json:"-"`
	// Status 表示令牌是启用还是已撤销。
	Status Status `json:"status"`
	// ExpiresAt 是可选失效时间；nil 表示不设置固定过期时间。
	ExpiresAt *time.Time `json:"expires_at"`
	// LastUsedAt 是最近一次成功验证时间。
	LastUsedAt *time.Time `json:"last_used_at"`
	// CreatedAt 是令牌创建时间。
	CreatedAt time.Time `json:"created_at"`
	// RevokedAt 是首次撤销时间；未撤销时为空。
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
	// OutputTokenLimit 是令牌全生命周期的输出令牌额度；nil 表示不限制。
	OutputTokenLimit *int64 `json:"output_token_limit"`
	// OutputTokensUsed 是已经成功结算的累计输出令牌数。
	OutputTokensUsed int64 `json:"output_tokens_used"`
	// OutputTokensReserved 是正在执行请求预留的累计输出令牌数。
	OutputTokensReserved int64 `json:"output_tokens_reserved"`
	// OutputTokensRemaining 是扣除已用量与预留量后的可用额度；无限额度时为 nil。
	OutputTokensRemaining *int64 `json:"output_tokens_remaining"`
	// OwnerStatus 是关联用户当前状态，仅供验证流程使用。
	OwnerStatus identity.Status `json:"-"`
}

// Principal 表示下游 API 令牌成功验证后建立的调用身份。
type Principal struct {
	// TokenID 是本次调用使用的令牌 ID。
	TokenID string
	// UserID 是令牌所属用户 ID。
	UserID string
}

// API 令牌领域错误用于跨服务层和 HTTP 层进行稳定匹配。
var (
	// ErrInvalidAPIToken 统一表示格式、摘要、状态、有效期或所属用户校验失败。
	ErrInvalidAPIToken = errors.New("invalid API token")
	// ErrOwnerUnavailable 表示令牌所属用户不存在或已禁用。
	ErrOwnerUnavailable = errors.New("token owner is unavailable")
	// ErrTokenNotFound 表示管理操作指定的令牌不存在。
	ErrTokenNotFound = errors.New("API token not found")
	// ErrQuotaConflict 表示新额度低于已用量与有效预留量之和。
	ErrQuotaConflict = errors.New("API token quota conflicts with current usage")
)

// ValidationError 表示令牌创建输入不符合领域约束。
type ValidationError struct {
	// Message 是可以安全返回给管理员的输入提示。
	Message string
}

// Error 实现 error 接口并返回令牌输入校验消息。
func (e *ValidationError) Error() string {
	// 该消息不包含完整令牌、摘要或数据库细节。
	return e.Message
}

// Store 定义 API 令牌服务所需的持久化能力。
type Store interface {
	// CreateAPIToken 为启用用户保存令牌元数据。
	CreateAPIToken(context.Context, Token) (Token, error)
	// APITokenByID 读取令牌及所属用户当前状态。
	APITokenByID(context.Context, string) (Token, error)
	// ListAPITokens 按可选用户 ID 返回令牌列表。
	ListAPITokens(context.Context, string) ([]Token, error)
	// RevokeAPIToken 幂等设置撤销状态和首次撤销时间。
	RevokeAPIToken(context.Context, string, time.Time) error
	// MarkAPITokenUsed 记录成功使用时间并再次确认令牌和用户状态。
	MarkAPITokenUsed(context.Context, string, time.Time) error
	// UpdateAPITokenQuota 清理过期预留后原子更新令牌输出额度。
	UpdateAPITokenQuota(context.Context, string, *int64, time.Time) (Token, error)
}
