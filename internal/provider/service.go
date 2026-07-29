package provider

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"unicode/utf8"
)

// 渠道输入边界常量集中描述领域约束。
const (
	// maxNameRunes 是渠道名称允许的最大 Unicode 字符数。
	maxNameRunes = 80
	// minCredentialBytes 是凭据允许的最小字节数。
	minCredentialBytes = 8
	// maxCredentialBytes 是凭据允许的最大字节数。
	maxCredentialBytes = 4096
)

// Service 编排渠道校验、凭据加密和持久化。
type Service struct {
	// store 提供渠道持久化能力。
	store Store
	// protector 提供凭据认证加密能力。
	protector Protector
}

// NewService 校验依赖并创建服务商渠道服务。
func NewService(store Store, protector Protector) (*Service, error) {
	// 仓储和加密器都属于请求处理前必须完成的依赖。
	if store == nil || protector == nil {
		return nil, errors.New("provider channel dependencies must not be nil")
	}
	return &Service{store: store, protector: protector}, nil
}

// Create 校验渠道输入、加密凭据并保存公开元数据。
func (s *Service) Create(ctx context.Context, input CreateInput) (Channel, error) {
	// 1. 规范化并校验不敏感的渠道元数据。
	name, providerKind, baseURL, status, err := normalizeChannel(input)
	if err != nil {
		return Channel{}, err
	}
	// 2. 凭据只检查边界，不在任何错误中回显原值。
	if err := validateCredential(input.Credential); err != nil {
		return Channel{}, err
	}
	// 3. 生成渠道 ID，以便将密文通过 AAD 绑定到唯一实体。
	id, err := newID()
	if err != nil {
		return Channel{}, fmt.Errorf("generate provider channel ID: %w", err)
	}
	// 4. 在进入仓储层前完成认证加密。
	encrypted, err := s.protector.Seal(input.Credential, credentialContext(id))
	if err != nil {
		return Channel{}, fmt.Errorf("encrypt provider credential: %w", err)
	}
	// 5. 只把密文和公开元数据交给仓储层。
	channel, err := s.store.CreateProviderChannel(ctx, Channel{
		ID:                  id,
		Name:                name,
		Provider:            providerKind,
		BaseURL:             baseURL,
		EncryptedCredential: encrypted,
		Status:              status,
	})
	if err != nil {
		return Channel{}, fmt.Errorf("create provider channel: %w", err)
	}
	return channel, nil
}

// List 返回全部渠道的公开元数据。
func (s *Service) List(ctx context.Context) ([]Channel, error) {
	// 仓储层负责稳定排序，服务层补充错误上下文。
	channels, err := s.store.ListProviderChannels(ctx)
	if err != nil {
		return nil, fmt.Errorf("list provider channels: %w", err)
	}
	return channels, nil
}

// SetStatus 校验渠道 ID 和状态并持久化变更。
func (s *Service) SetStatus(ctx context.Context, id string, status Status) (Channel, error) {
	// 1. 在查询数据库前拒绝非法 ID 与状态。
	if !validID(id) {
		return Channel{}, ErrChannelNotFound
	}
	if !status.Valid() {
		return Channel{}, &ValidationError{Message: "status must be active or disabled"}
	}
	// 2. 返回仓储层写入后的最新公开实体。
	channel, err := s.store.UpdateProviderChannelStatus(ctx, id, status)
	if err != nil {
		return Channel{}, fmt.Errorf("update provider channel status: %w", err)
	}
	return channel, nil
}

// RotateCredential 校验并使用新 nonce 原子替换指定渠道凭据。
func (s *Service) RotateCredential(ctx context.Context, id, plaintext string) error {
	// 1. 非法 ID 与不存在渠道使用相同错误。
	if !validID(id) {
		return ErrChannelNotFound
	}
	if err := validateCredential(plaintext); err != nil {
		return err
	}
	// 2. 使用渠道 ID 作为 AAD 生成新的认证密文。
	encrypted, err := s.protector.Seal(plaintext, credentialContext(id))
	if err != nil {
		return fmt.Errorf("encrypt rotated provider credential: %w", err)
	}
	// 3. 仓储层原子替换密文并更新时间。
	if err := s.store.UpdateProviderChannelCredential(ctx, id, encrypted); err != nil {
		return fmt.Errorf("rotate provider channel credential: %w", err)
	}
	return nil
}

// Resolve 读取并解密一个当前启用的可调用渠道。
func (s *Service) Resolve(ctx context.Context, id string) (ResolvedChannel, error) {
	// 1. 只允许格式正确的公开 ID 进入仓储查询。
	if !validID(id) {
		return ResolvedChannel{}, ErrChannelNotFound
	}
	channel, err := s.store.ProviderChannelByID(ctx, id)
	if err != nil {
		return ResolvedChannel{}, fmt.Errorf("load provider channel: %w", err)
	}
	// 2. 禁用渠道在解密前停止，避免向调用层提供可用凭据。
	if channel.Status != StatusActive {
		return ResolvedChannel{}, ErrChannelDisabled
	}
	// 3. 委托统一解密边界构造只供当前调用使用的渠道。
	return s.resolveCredential(channel)
}

// ResolveForKind 读取渠道，并在解密前确认渠道协议与当前操作匹配。
func (s *Service) ResolveForKind(ctx context.Context, id string, expected Kind) (ResolvedChannel, error) {
	// 1. 非法渠道 ID 保持与普通解析一致的不存在语义。
	if !validID(id) {
		return ResolvedChannel{}, ErrChannelNotFound
	}
	// 2. 调用方只能声明当前领域已经支持的协议类型。
	if !expected.Valid() {
		return ResolvedChannel{}, ErrProviderOperationUnsupported
	}
	channel, err := s.store.ProviderChannelByID(ctx, id)
	if err != nil {
		return ResolvedChannel{}, fmt.Errorf("load provider channel for operation: %w", err)
	}
	// 3. 协议不匹配时在状态检查和凭据解密前停止，防止密钥进入错误适配器。
	if channel.Provider != expected {
		return ResolvedChannel{}, ErrProviderOperationUnsupported
	}
	// 4. 匹配协议的禁用渠道继续返回既有渠道状态错误。
	if channel.Status != StatusActive {
		return ResolvedChannel{}, ErrChannelDisabled
	}
	// 5. 只有协议和状态均匹配时才解密当前操作所需凭据。
	return s.resolveCredential(channel)
}

// ResolveSoleActive 读取并解密指定服务商唯一的启用渠道。
func (s *Service) ResolveSoleActive(ctx context.Context, kind Kind) (ResolvedChannel, error) {
	// 1. 非法服务商类型不能进入仓储查询。
	if !kind.Valid() {
		return ResolvedChannel{}, ErrNoActiveChannel
	}
	// 2. 仓储使用单条语句区分没有、唯一和多个启用渠道。
	channel, err := s.store.SoleActiveProviderChannel(ctx, kind)
	if err != nil {
		return ResolvedChannel{}, fmt.Errorf("load sole active provider channel: %w", err)
	}
	// 3. 只在渠道唯一后解密，歧义场景不会暴露任何明文凭据。
	return s.resolveCredential(channel)
}

// resolveCredential 验证渠道密文并构造请求生命周期内的可调用渠道。
func (s *Service) resolveCredential(channel Channel) (ResolvedChannel, error) {
	// 验证密文完整性和渠道 ID 上下文绑定。
	plaintext, err := s.protector.Open(channel.EncryptedCredential, credentialContext(channel.ID))
	if err != nil {
		return ResolvedChannel{}, fmt.Errorf("decrypt provider credential: %w", err)
	}
	return ResolvedChannel{Channel: channel, Credential: plaintext}, nil
}

// normalizeChannel 规范化并校验渠道公开字段。
func normalizeChannel(input CreateInput) (string, Kind, string, Status, error) {
	// 1. 名称按 Unicode 字符计数并清理首尾空白。
	name := strings.TrimSpace(input.Name)
	if utf8.RuneCountInString(name) == 0 || utf8.RuneCountInString(name) > maxNameRunes {
		return "", "", "", "", &ValidationError{Message: "name must contain between 1 and 80 characters"}
	}
	// 2. 当前版本只接受已经实现独立适配器边界的服务商类型。
	if !input.Provider.Valid() {
		return "", "", "", "", &ValidationError{Message: "provider must be openai, anthropic, or gemini"}
	}
	// 3. 地址必须是无凭据、查询和片段的 HTTPS 根地址。
	parsed, err := url.Parse(strings.TrimSpace(input.BaseURL))
	if err != nil ||
		parsed.Scheme != "https" ||
		parsed.Hostname() == "" ||
		parsed.User != nil ||
		parsed.ForceQuery ||
		parsed.RawQuery != "" ||
		parsed.Fragment != "" {
		return "", "", "", "", &ValidationError{Message: "base_url must be an HTTPS URL without credentials, query, or fragment"}
	}
	baseURL := strings.TrimRight(parsed.String(), "/")
	// 4. 空状态使用安全的默认禁用值。
	status := input.Status
	if status == "" {
		status = StatusDisabled
	}
	if !status.Valid() {
		return "", "", "", "", &ValidationError{Message: "status must be active or disabled"}
	}
	return name, input.Provider, baseURL, status, nil
}

// validateCredential 校验凭据字节长度和边界空白。
func validateCredential(value string) error {
	// 不清理凭据，避免管理员输入与真实发送值不一致。
	if strings.TrimSpace(value) != value || len([]byte(value)) < minCredentialBytes || len([]byte(value)) > maxCredentialBytes {
		return &ValidationError{Message: "credential must contain between 8 and 4096 bytes without surrounding whitespace"}
	}
	return nil
}

// newID 生成 128 位随机渠道 ID。
func newID() (string, error) {
	// 直接读取系统密码学随机源并编码为固定长度十六进制。
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

// validID 判断渠道 ID 是否为精确 16 字节十六进制编码。
func validID(value string) bool {
	// 解码成功和字节长度必须同时满足。
	raw, err := hex.DecodeString(value)
	return err == nil && len(raw) == 16
}

// credentialContext 构造绑定密文和渠道实体的附加认证数据。
func credentialContext(id string) string {
	// 固定命名空间防止相同 ID 在其他领域复用密文。
	return "provider-channel:" + id
}
