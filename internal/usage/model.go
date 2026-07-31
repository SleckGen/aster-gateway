// Package usage 实现模型令牌用量解析、额度预留和幂等结算。
package usage

import (
	"context"
	"errors"
	"time"

	"aster-gateway/internal/apitoken"
	"aster-gateway/internal/provider"
)

// MaxTokenCount 是额度、预留和单次用量允许的最大安全整数。
const MaxTokenCount int64 = apitoken.MaxOutputTokenLimit

// Operation 标识产生用量的公共模型接口。
type Operation string

// 用量操作枚举只包含当前可以形成可结算模型结果的接口。
const (
	// OperationChatCompletions 表示 Chat Completions 调用。
	OperationChatCompletions Operation = "chat_completions"
	// OperationResponses 表示 Responses 调用。
	OperationResponses Operation = "responses"
)

// Valid 判断操作是否属于当前固定枚举。
func (o Operation) Valid() bool {
	// 仅允许已经接入计量解析器的两个公共操作。
	return o == OperationChatCompletions || o == OperationResponses
}

// Status 表示一条用量记录的单向生命周期状态。
type Status string

// 用量状态枚举覆盖预留、成功结算和归还额度三种结果。
const (
	// StatusReserved 表示最大输出额度已占用但尚未取得最终用量。
	StatusReserved Status = "reserved"
	// StatusSettled 表示预留已经转换为实际输出用量。
	StatusSettled Status = "settled"
	// StatusReleased 表示请求未形成可结算结果且预留已经归还。
	StatusReleased Status = "released"
)

// Metrics 保存供应商无关的累计令牌用量。
type Metrics struct {
	// InputTokens 是上游报告的输入或提示令牌数。
	InputTokens int64 `json:"input_tokens"`
	// OutputTokens 是上游报告的输出或完成令牌数。
	OutputTokens int64 `json:"output_tokens"`
	// TotalTokens 是输入与输出令牌之和。
	TotalTokens int64 `json:"total_tokens"`
}

// Valid 判断三个计数是否处于安全范围并满足总量守恒。
func (m Metrics) Valid() bool {
	// 1. 每个计数都必须是非负且不超过持久化安全上限。
	if m.InputTokens < 0 ||
		m.OutputTokens < 0 ||
		m.TotalTokens < 0 ||
		m.InputTokens > MaxTokenCount ||
		m.OutputTokens > MaxTokenCount ||
		m.TotalTokens > MaxTokenCount {
		return false
	}
	// 2. 使用减法比较避免输入和输出相加时发生整数溢出。
	return m.InputTokens <= m.TotalTokens &&
		m.OutputTokens == m.TotalTokens-m.InputTokens
}

// Reservation 保存一次模型请求已经建立的额度租约。
type Reservation struct {
	// ID 是幂等结算使用的随机公开标识。
	ID string
	// TokenID 是本次调用使用的下游 API 令牌 ID。
	TokenID string
	// UserID 是令牌所属的可信用户 ID。
	UserID string
	// Operation 是当前调用的公共模型接口。
	Operation Operation
	// MaxOutputTokens 是调用方声明的可选最大输出令牌数。
	MaxOutputTokens *int64
	// ReservedOutputTokens 是已经计入令牌聚合预留的数量。
	ReservedOutputTokens int64
	// CreatedAt 是预留创建时间。
	CreatedAt time.Time
	// ExpiresAt 是崩溃恢复租约到期时间。
	ExpiresAt time.Time
}

// SettlementInput 描述成功上游结果需要写入的路由和用量元数据。
type SettlementInput struct {
	// Provider 是最终成功渠道使用的服务商协议。
	Provider provider.Kind
	// ChannelID 是最终成功渠道的公开 ID。
	ChannelID string
	// Model 是已经去除保留命名空间的实际上游模型名。
	Model string
	// Metrics 是最终经过协议校验的累计令牌用量。
	Metrics Metrics
}

// Settlement 是仓储层执行幂等结算所需的完整命令。
type Settlement struct {
	// Reservation 保存预留时可信且不可由 HTTP 调用方覆盖的字段。
	Reservation Reservation
	// Input 保存最终路由和用量元数据。
	Input SettlementInput
	// SettledAt 是本次首次结算时间。
	SettledAt time.Time
}

// Record 是管理接口可以公开的已结算用量实体。
type Record struct {
	// ID 是当前记录的幂等结算标识。
	ID string `json:"id"`
	// APITokenID 是产生用量的下游 API 令牌 ID。
	APITokenID string `json:"api_token_id"`
	// UserID 是令牌所属用户 ID。
	UserID string `json:"user_id"`
	// Operation 是产生用量的公共接口。
	Operation Operation `json:"operation"`
	// Provider 是最终成功服务商协议。
	Provider provider.Kind `json:"provider"`
	// ChannelID 是最终成功渠道的公开 ID。
	ChannelID string `json:"channel_id"`
	// Model 是最终发送给上游的模型名。
	Model string `json:"model"`
	// Metrics 保存输入、输出和总令牌数。
	Metrics Metrics `json:"usage"`
	// SettledAt 是用量首次成功结算时间。
	SettledAt time.Time `json:"settled_at"`
}

// ListOptions 描述管理端已结算用量查询条件。
type ListOptions struct {
	// UserID 可选按令牌所属用户筛选。
	UserID string
	// APITokenID 可选按下游 API 令牌筛选。
	APITokenID string
	// Limit 限制单次返回记录数。
	Limit int
}

// ReserveInput 描述建立用量预留所需的可信身份和请求上限。
type ReserveInput struct {
	// Principal 是下游 API 令牌验证成功后建立的可信身份。
	Principal apitoken.Principal
	// Operation 是本次请求使用的公共模型接口。
	Operation Operation
	// MaxOutputTokens 是调用方声明的可选最大输出令牌数。
	MaxOutputTokens *int64
}

// 用量领域错误供仓储、服务、路由和 HTTP 层稳定匹配。
var (
	// ErrInvalidMetrics 表示上游用量缺失、类型错误或不满足总量守恒。
	ErrInvalidMetrics = errors.New("invalid provider usage")
	// ErrQuotaExceeded 表示有限输出额度不足以建立本次预留。
	ErrQuotaExceeded = errors.New("output token quota exceeded")
	// ErrOutputLimitRequired 表示有限额度请求没有声明最大输出令牌数。
	ErrOutputLimitRequired = errors.New("maximum output tokens are required")
	// ErrInvalidOutputLimit 表示声明上限超出持久化安全范围。
	ErrInvalidOutputLimit = errors.New("maximum output tokens are invalid")
	// ErrPrincipalUnavailable 表示令牌、所属用户、状态或过期时间已经变化。
	ErrPrincipalUnavailable = errors.New("usage principal is unavailable")
	// ErrReservationNotFound 表示结算 ID 不存在。
	ErrReservationNotFound = errors.New("usage reservation not found")
	// ErrReservationClosed 表示已释放预留不能再次结算。
	ErrReservationClosed = errors.New("usage reservation is closed")
	// ErrSettlementConflict 表示同一结算 ID 收到了不同的最终内容。
	ErrSettlementConflict = errors.New("usage settlement conflicts with existing record")
	// ErrUsageExceedsReservation 表示有限额度实际输出超过声明并预留的上限。
	ErrUsageExceedsReservation = errors.New("usage exceeds reserved output tokens")
)

// Store 定义用量服务所需的事务持久化能力。
type Store interface {
	// ReserveUsage 原子清理过期租约、占用额度并写入预留记录。
	ReserveUsage(context.Context, Reservation, time.Time) (Reservation, error)
	// SettleUsage 幂等地把预留转换为实际已用并返回公开记录。
	SettleUsage(context.Context, Settlement) (Record, error)
	// ReleaseUsage 幂等归还尚未结算的预留额度。
	ReleaseUsage(context.Context, string, time.Time) error
	// ListSettledUsage 按稳定顺序返回已结算记录。
	ListSettledUsage(context.Context, ListOptions) ([]Record, error)
}
