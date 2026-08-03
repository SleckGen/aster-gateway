// Package audit 实现不包含请求正文和凭据的持久化安全审计轨迹。
package audit

import (
	"context"
	"errors"
	"time"
)

// Action 标识可以进入安全审计轨迹的固定业务动作。
type Action string

// 审计动作枚举只包含登录、管理写操作和公共模型调用。
const (
	// ActionLogin 表示后台登录尝试。
	ActionLogin Action = "auth.login"
	// ActionUserCreate 表示管理员创建后台用户。
	ActionUserCreate Action = "user.create"
	// ActionUserStatusUpdate 表示管理员更新后台用户启用状态。
	ActionUserStatusUpdate Action = "user.status.update"
	// ActionAPITokenCreate 表示管理员创建下游 API 令牌。
	ActionAPITokenCreate Action = "api_token.create"
	// ActionAPITokenRevoke 表示管理员撤销下游 API 令牌。
	ActionAPITokenRevoke Action = "api_token.revoke"
	// ActionAPITokenQuotaUpdate 表示管理员更新令牌输出额度。
	ActionAPITokenQuotaUpdate Action = "api_token.quota.update"
	// ActionChannelCreate 表示管理员创建上游渠道。
	ActionChannelCreate Action = "provider_channel.create"
	// ActionChannelStatusUpdate 表示管理员切换上游渠道状态。
	ActionChannelStatusUpdate Action = "provider_channel.status.update"
	// ActionChannelCredentialRotate 表示管理员轮换上游渠道凭据。
	ActionChannelCredentialRotate Action = "provider_channel.credential.rotate"
	// ActionChannelRoutingUpdate 表示管理员更新上游渠道路由参数。
	ActionChannelRoutingUpdate Action = "provider_channel.routing.update"
	// ActionChatCompletions 表示公共 Chat Completions 调用。
	ActionChatCompletions Action = "model.chat_completions"
	// ActionResponses 表示公共 Responses 调用。
	ActionResponses Action = "model.responses"
)

// Valid 判断动作是否属于当前固定审计枚举。
func (a Action) Valid() bool {
	// 显式枚举防止请求控制的路径或参数进入审计动作字段。
	switch a {
	case ActionLogin,
		ActionUserCreate,
		ActionUserStatusUpdate,
		ActionAPITokenCreate,
		ActionAPITokenRevoke,
		ActionAPITokenQuotaUpdate,
		ActionChannelCreate,
		ActionChannelStatusUpdate,
		ActionChannelCredentialRotate,
		ActionChannelRoutingUpdate,
		ActionChatCompletions,
		ActionResponses:
		return true
	default:
		return false
	}
}

// Outcome 表示请求最终在网关边界观察到的安全结果类别。
type Outcome string

// 审计结果枚举把成功、权限拒绝、输入拒绝和服务失败分开。
const (
	// OutcomeSuccess 表示请求以 2xx 完成。
	OutcomeSuccess Outcome = "success"
	// OutcomeDenied 表示请求因认证、授权或流量保护被拒绝。
	OutcomeDenied Outcome = "denied"
	// OutcomeRejected 表示请求因其他客户端输入问题被拒绝。
	OutcomeRejected Outcome = "rejected"
	// OutcomeFailure 表示请求以服务端错误结束。
	OutcomeFailure Outcome = "failure"
)

// Valid 判断结果是否属于固定枚举。
func (o Outcome) Valid() bool {
	return o == OutcomeSuccess || o == OutcomeDenied || o == OutcomeRejected || o == OutcomeFailure
}

// Event 是管理接口可以安全公开的审计事件。
type Event struct {
	// ID 是当前审计事件的 128 位随机十六进制标识。
	ID string `json:"id"`
	// RequestID 是请求响应头携带的关联标识。
	RequestID string `json:"request_id"`
	// ActorUserID 是已认证后台用户或 API 令牌所属用户 ID。
	ActorUserID string `json:"actor_user_id,omitempty"`
	// APITokenID 是公共模型调用使用的有效下游令牌 ID。
	APITokenID string `json:"api_token_id,omitempty"`
	// Action 是由固定方法和路径映射出的业务动作。
	Action Action `json:"action"`
	// Outcome 是由最终 HTTP 状态码映射出的结果。
	Outcome Outcome `json:"outcome"`
	// SubjectType 是被操作资源的固定类型。
	SubjectType string `json:"subject_type,omitempty"`
	// SubjectID 是被操作资源的公开数据库 ID。
	SubjectID string `json:"subject_id,omitempty"`
	// SourceIP 是直接连接来源的规范化地址。
	SourceIP string `json:"source_ip"`
	// HTTPStatus 是请求最终提交的 HTTP 状态码。
	HTTPStatus int `json:"http_status"`
	// CreatedAt 是事件写入时的 UTC 时间。
	CreatedAt time.Time `json:"created_at"`
}

// RecordInput 描述请求完成后创建审计事件所需的非敏感元数据。
type RecordInput struct {
	// RequestID 是请求级关联标识。
	RequestID string
	// ActorUserID 是可选可信用户 ID。
	ActorUserID string
	// APITokenID 是可选可信 API 令牌 ID。
	APITokenID string
	// Action 是固定业务动作。
	Action Action
	// Outcome 是固定结果类别。
	Outcome Outcome
	// SubjectType 是可选固定资源类型。
	SubjectType string
	// SubjectID 是可选公开资源 ID。
	SubjectID string
	// SourceIP 是连接来源地址。
	SourceIP string
	// HTTPStatus 是最终响应状态码。
	HTTPStatus int
}

// ListOptions 描述管理端审计查询的全部可选筛选条件。
type ListOptions struct {
	// Action 可选按固定动作筛选。
	Action Action
	// Outcome 可选按固定结果筛选。
	Outcome Outcome
	// ActorUserID 可选按可信用户 ID 筛选。
	ActorUserID string
	// APITokenID 可选按 API 令牌 ID 筛选。
	APITokenID string
	// Limit 限制单次返回事件数量。
	Limit int
}

// Store 定义审计服务需要的只追加写入和稳定查询能力。
type Store interface {
	// AppendAuditEvent 持久化一条已经校验的完整审计事件。
	AppendAuditEvent(context.Context, Event) error
	// ListAuditEvents 按筛选条件和稳定倒序返回事件。
	ListAuditEvents(context.Context, ListOptions) ([]Event, error)
}

// ValidationError 表示审计记录或查询输入不符合公开边界。
type ValidationError struct {
	// Message 是可以安全返回给管理端的固定校验说明。
	Message string
}

// Error 实现 error 接口。
func (e *ValidationError) Error() string {
	return e.Message
}

// ErrInvalidEvent 表示内部调用方提供了无法安全持久化的事件。
var ErrInvalidEvent = errors.New("audit event is invalid")
