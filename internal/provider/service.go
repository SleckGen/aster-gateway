package provider

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"aster-gateway/internal/netguard"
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
	// allowPrivateBaseURLs 仅供隔离测试使用；正式构造路径始终拒绝非公网地址。
	allowPrivateBaseURLs bool
}

// Options 描述服务商渠道服务的可选安全行为。
type Options struct {
	// AllowPrivateBaseURLs 允许测试夹具使用本机 TLS 服务，生产代码不得启用。
	AllowPrivateBaseURLs bool
}

// NewService 校验依赖并创建服务商渠道服务。
func NewService(store Store, protector Protector) (*Service, error) {
	// 1. 默认构造器始终使用拒绝私网地址的生产安全策略。
	return NewServiceWithOptions(store, protector, Options{})
}

// NewServiceWithOptions 校验依赖并创建可为隔离测试显式放宽地址限制的渠道服务。
func NewServiceWithOptions(store Store, protector Protector, options Options) (*Service, error) {
	// 仓储和加密器都属于请求处理前必须完成的依赖。
	if store == nil || protector == nil {
		return nil, errors.New("provider channel dependencies must not be nil")
	}
	return &Service{
		store:                store,
		protector:            protector,
		allowPrivateBaseURLs: options.AllowPrivateBaseURLs,
	}, nil
}

// Create 校验渠道输入、加密凭据并保存公开元数据。
func (s *Service) Create(ctx context.Context, input CreateInput) (Channel, error) {
	// 1. 规范化并校验不敏感的渠道元数据。
	name, providerKind, baseURL, status, priority, weight, err := normalizeChannel(
		input,
		s.allowPrivateBaseURLs,
	)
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
		Priority:            priority,
		Weight:              weight,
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

// RouteCandidates 返回指定服务商全部启用渠道的非敏感路由元数据。
func (s *Service) RouteCandidates(ctx context.Context, kind Kind) ([]RouteCandidate, error) {
	// 1. 非法服务商类型不能进入持久化查询。
	if !kind.Valid() {
		return nil, ErrNoActiveChannel
	}
	// 2. 仓储层只读取路由所需字段，并负责稳定排序。
	candidates, err := s.store.ListActiveRouteCandidates(ctx, kind)
	if err != nil {
		return nil, fmt.Errorf("list active provider route candidates: %w", err)
	}
	// 3. 对持久化结果执行纵深校验，非法数据必须整体失败而不能静默跳过。
	for _, candidate := range candidates {
		if !candidate.ValidFor(kind) {
			return nil, errors.New("provider route candidate is invalid")
		}
	}
	return candidates, nil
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

// SetRouting 校验并原子更新渠道优先级和相对权重。
func (s *Service) SetRouting(
	ctx context.Context,
	id string,
	priority int,
	weight int,
) (Channel, error) {
	// 1. 非法 ID 与不存在渠道使用相同错误，避免无效查询。
	if !validID(id) {
		return Channel{}, ErrChannelNotFound
	}
	// 2. 两个路由字段必须作为一组通过领域约束。
	if err := validateRouting(priority, weight); err != nil {
		return Channel{}, err
	}
	// 3. 仓储层使用单条更新语句写入完整路由配置。
	channel, err := s.store.UpdateProviderChannelRouting(ctx, id, priority, weight)
	if err != nil {
		return Channel{}, fmt.Errorf("update provider channel routing: %w", err)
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
	// 1. 验证密文完整性和渠道 ID 上下文绑定。
	plaintext, err := s.protector.Open(channel.EncryptedCredential, credentialContext(channel.ID))
	if err != nil {
		// 同时包装稳定分类和底层安全原因，供路由决策与内部诊断分别匹配。
		return ResolvedChannel{}, fmt.Errorf(
			"%w: decrypt provider credential: %w",
			ErrCredentialUnavailable,
			err,
		)
	}
	// 2. 解密结果仍需满足凭据领域边界，异常保护器不能返回空明文作为成功结果。
	if err := validateCredential(plaintext); err != nil {
		return ResolvedChannel{}, fmt.Errorf(
			"%w: decrypted provider credential is invalid",
			ErrCredentialUnavailable,
		)
	}
	return ResolvedChannel{Channel: channel, Credential: plaintext}, nil
}

// normalizeChannel 规范化并校验渠道公开字段。
func normalizeChannel(
	input CreateInput,
	allowPrivateBaseURL bool,
) (string, Kind, string, Status, int, int, error) {
	// 1. 名称按 Unicode 字符计数并清理首尾空白。
	name := strings.TrimSpace(input.Name)
	if utf8.RuneCountInString(name) == 0 || utf8.RuneCountInString(name) > maxNameRunes {
		return "", "", "", "", 0, 0, &ValidationError{Message: "name must contain between 1 and 80 characters"}
	}
	for _, character := range name {
		// 控制字符和双向格式字符会制造日志、界面和审计记录歧义，因此名称中一律拒绝。
		if unicode.IsControl(character) || unicode.In(character, unicode.Cf) {
			return "", "", "", "", 0, 0, &ValidationError{Message: "name must not contain control or formatting characters"}
		}
	}
	// 2. 当前版本只接受已经实现独立适配器边界的服务商类型。
	if !input.Provider.Valid() {
		return "", "", "", "", 0, 0, &ValidationError{Message: "provider must be openai, anthropic, or gemini"}
	}
	// 3. 地址必须是无凭据、查询和片段的 HTTPS 根地址。
	parsed, err := url.Parse(strings.TrimSpace(input.BaseURL))
	if err != nil ||
		parsed.Scheme != "https" ||
		parsed.Hostname() == "" ||
		parsed.User != nil ||
		parsed.ForceQuery ||
		parsed.RawQuery != "" ||
		parsed.Fragment != "" ||
		!validProviderPort(parsed.Port()) ||
		!validProviderHost(parsed.Hostname(), allowPrivateBaseURL) {
		return "", "", "", "", 0, 0, &ValidationError{Message: "base_url must be a public HTTPS URL without credentials, query, or fragment"}
	}
	baseURL := strings.TrimRight(parsed.String(), "/")
	// 4. 空状态使用安全的默认禁用值。
	status := input.Status
	if status == "" {
		status = StatusDisabled
	}
	if !status.Valid() {
		return "", "", "", "", 0, 0, &ValidationError{Message: "status must be active or disabled"}
	}
	// 5. 省略的路由字段使用稳定默认值，显式零优先级保持原值。
	priority, weight, err := normalizeRouting(input.Priority, input.Weight)
	if err != nil {
		return "", "", "", "", 0, 0, err
	}
	return name, input.Provider, baseURL, status, priority, weight, nil
}

// normalizeRouting 为可选创建字段补充默认值并校验完整路由配置。
func normalizeRouting(priorityInput *int, weightInput *int) (int, int, error) {
	// 1. 分别使用默认值初始化两个独立字段。
	priority := defaultRoutingPriority
	weight := defaultRoutingWeight
	// 2. 只有调用方明确提供字段时才覆盖默认值。
	if priorityInput != nil {
		priority = *priorityInput
	}
	if weightInput != nil {
		weight = *weightInput
	}
	// 3. 默认值和显式值统一通过同一套领域校验。
	if err := validateRouting(priority, weight); err != nil {
		return 0, 0, err
	}
	return priority, weight, nil
}

// validateRouting 返回路由优先级或权重的安全字段校验错误。
func validateRouting(priority int, weight int) error {
	// 1. 优先级允许显式零值，但不能超出固定整数范围。
	if priority < minRoutingPriority || priority > maxRoutingPriority {
		return &ValidationError{Message: "priority must be between 0 and 1000"}
	}
	// 2. 权重必须为正，停用语义由渠道状态单独承担。
	if weight < minRoutingWeight || weight > maxRoutingWeight {
		return &ValidationError{Message: "weight must be between 1 and 1000"}
	}
	return nil
}

// validRouting 判断完整路由配置是否处于允许范围。
func validRouting(priority int, weight int) bool {
	// 持久化数据校验只返回布尔结果，避免把数据库原值写入错误。
	return priority >= minRoutingPriority &&
		priority <= maxRoutingPriority &&
		weight >= minRoutingWeight &&
		weight <= maxRoutingWeight
}

// validateCredential 校验凭据字节长度和边界空白。
func validateCredential(value string) error {
	// 不清理凭据，避免管理员输入与真实发送值不一致。
	if strings.TrimSpace(value) != value || len([]byte(value)) < minCredentialBytes || len([]byte(value)) > maxCredentialBytes {
		return &ValidationError{Message: "credential must contain between 8 and 4096 bytes without surrounding whitespace"}
	}
	for _, character := range value {
		// 任意 Unicode 控制字符都可能破坏请求头或日志边界，凭据不允许包含。
		if unicode.IsControl(character) {
			return &ValidationError{Message: "credential must not contain control characters"}
		}
	}
	return nil
}

// validProviderPort 判断可选 URL 端口是否处于 TCP 有效范围。
func validProviderPort(port string) bool {
	// 1. 省略端口时由 HTTPS 使用标准 443。
	if port == "" {
		return true
	}
	// 2. 显式端口只接受十进制 1 到 65535。
	value, err := strconv.Atoi(port)
	return err == nil && value >= 1 && value <= 65535
}

// validProviderHost 判断渠道主机是否为可安全保存的公网 IP 或规范 DNS 名称。
func validProviderHost(host string, allowPrivate bool) bool {
	// 1. IP 字面量使用与拨号层相同的公网分类；测试选项只跳过公网限制。
	if address, err := netip.ParseAddr(host); err == nil {
		return allowPrivate || netguard.IsPublicAddress(address)
	}

	// 2. DNS 名称统一小写并去除根标签点，拒绝内部保留后缀和无点主机名。
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == "" || !strings.Contains(host, ".") {
		return false
	}
	internalSuffixes := []string{".localhost", ".local", ".internal", ".home.arpa", ".lan"}
	for _, suffix := range internalSuffixes {
		if strings.HasSuffix(host, suffix) {
			return false
		}
	}

	// 3. 每个 DNS 标签必须使用 ASCII 字母、数字或中划线，且中划线不能出现在边界。
	if len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, character := range label {
			if (character < 'a' || character > 'z') &&
				(character < '0' || character > '9') &&
				character != '-' {
				return false
			}
		}
	}
	return true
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
