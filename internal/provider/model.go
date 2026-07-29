// Package provider 管理上游模型服务商渠道及其加密凭据。
package provider

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode"
)

// Kind 标识渠道使用的上游服务商协议。
type Kind string

// 支持的服务商协议枚举。
const (
	// KindOpenAI 表示 OpenAI 官方 API 协议。
	KindOpenAI Kind = "openai"
	// KindAnthropic 表示 Anthropic Messages API 协议。
	KindAnthropic Kind = "anthropic"
	// KindGemini 表示 Google Gemini GenerateContent API 协议。
	KindGemini Kind = "gemini"
)

// Valid 判断服务商协议是否受当前版本支持。
func (k Kind) Valid() bool {
	// 1. 当前允许配置已经具备独立适配器边界的 OpenAI、Anthropic 与 Gemini 渠道。
	return k == KindOpenAI || k == KindAnthropic || k == KindGemini
}

// Status 表示渠道是否允许进入后续路由候选集。
type Status string

// 渠道启停状态枚举。
const (
	// StatusActive 表示渠道可以被内部适配器解析。
	StatusActive Status = "active"
	// StatusDisabled 表示渠道已停用且不能取得明文凭据。
	StatusDisabled Status = "disabled"
)

// Valid 判断渠道状态是否属于允许枚举。
func (s Status) Valid() bool {
	// 只接受显式启用或禁用状态。
	return s == StatusActive || s == StatusDisabled
}

// Channel 是上游服务商连接配置的持久化和公开实体。
type Channel struct {
	// ID 是渠道的 128 位随机公开标识。
	ID string `json:"id"`
	// Name 是管理员用于识别渠道的唯一名称。
	Name string `json:"name"`
	// Provider 标识渠道采用的服务商协议。
	Provider Kind `json:"provider"`
	// BaseURL 是模型 API 的 HTTPS 根地址。
	BaseURL string `json:"base_url"`
	// EncryptedCredential 是只能写入数据库的认证密文。
	EncryptedCredential string `json:"-"`
	// Status 表示渠道是否允许被后续调用。
	Status Status `json:"status"`
	// CredentialConfigured 只公开渠道是否已经配置凭据。
	CredentialConfigured bool `json:"credential_configured"`
	// CreatedAt 是渠道创建时间。
	CreatedAt time.Time `json:"created_at"`
	// UpdatedAt 是渠道最近修改时间。
	UpdatedAt time.Time `json:"updated_at"`
}

// ResolvedChannel 是只允许在内部适配器边界使用的可调用渠道。
type ResolvedChannel struct {
	// Channel 保存已经确认启用的公开渠道配置。
	Channel Channel `json:"-"`
	// Credential 保存解密后的上游凭据，禁止序列化。
	Credential string `json:"-"`
}

// CreateInput 描述创建渠道所需的管理员输入。
type CreateInput struct {
	// Name 是渠道显示名称。
	Name string
	// Provider 是服务商协议。
	Provider Kind
	// BaseURL 是上游 API 根地址。
	BaseURL string
	// Credential 是待加密的上游凭据。
	Credential string
	// Status 是初始启停状态；空值表示禁用。
	Status Status
}

// 渠道领域错误用于服务层、仓储层和 HTTP 层稳定匹配。
var (
	// ErrChannelNotFound 表示指定渠道不存在。
	ErrChannelNotFound = errors.New("provider channel not found")
	// ErrNameConflict 表示渠道名称已被占用。
	ErrNameConflict = errors.New("provider channel name already exists")
	// ErrChannelDisabled 表示禁用渠道不能解析为可调用配置。
	ErrChannelDisabled = errors.New("provider channel is disabled")
	// ErrNoActiveChannel 表示当前服务商没有启用的可调用渠道。
	ErrNoActiveChannel = errors.New("no active provider channel")
	// ErrAmbiguousActiveChannels 表示多个启用渠道需要由后续路由策略选择。
	ErrAmbiguousActiveChannels = errors.New("multiple active provider channels")
	// ErrProviderOperationUnsupported 表示渠道协议不支持调用方要求的操作。
	ErrProviderOperationUnsupported = errors.New("provider operation is unsupported")
)

// ValidationError 表示渠道输入不符合领域约束。
type ValidationError struct {
	// Message 是不包含凭据内容的安全输入提示。
	Message string
}

// Error 实现 error 接口并返回安全校验消息。
func (e *ValidationError) Error() string {
	// 消息只描述字段约束，不拼接原始输入。
	return e.Message
}

// Protector 定义服务层所需的凭据认证加密能力。
type Protector interface {
	// Seal 使用渠道上下文加密明文凭据。
	Seal(string, string) (string, error)
	// Open 验证渠道上下文并解密凭据。
	Open(string, string) (string, error)
}

// Store 定义渠道服务所需的持久化能力。
type Store interface {
	// CreateProviderChannel 保存一个新渠道。
	CreateProviderChannel(context.Context, Channel) (Channel, error)
	// ListProviderChannels 返回全部渠道。
	ListProviderChannels(context.Context) ([]Channel, error)
	// ProviderChannelByID 按 ID 返回一个渠道及其密文。
	ProviderChannelByID(context.Context, string) (Channel, error)
	// SoleActiveProviderChannel 返回指定服务商唯一的启用渠道。
	SoleActiveProviderChannel(context.Context, Kind) (Channel, error)
	// UpdateProviderChannelStatus 更新渠道启停状态。
	UpdateProviderChannelStatus(context.Context, string, Status) (Channel, error)
	// UpdateProviderChannelCredential 原子替换渠道认证密文。
	UpdateProviderChannelCredential(context.Context, string, string) error
}

// NameKey 把渠道名称转换为稳定的 Unicode 简单大小写折叠键。
func NameKey(value string) string {
	// 1. 预分配原字符串字节容量，常见 ASCII 名称无需再次扩容。
	var builder strings.Builder
	builder.Grow(len(value))
	for _, character := range value {
		// 2. 在当前字符的 SimpleFold 等价环中选择最小码点作为规范代表。
		canonical := character
		for folded := unicode.SimpleFold(character); folded != character; folded = unicode.SimpleFold(folded) {
			if folded < canonical {
				canonical = folded
			}
		}
		builder.WriteRune(canonical)
	}
	// 3. 同一简单大小写折叠集合中的名称会得到完全相同的持久化键。
	return builder.String()
}
