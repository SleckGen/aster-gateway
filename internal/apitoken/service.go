package apitoken

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"aster-gateway/internal/identity"
)

// API 令牌格式和输入边界常量集中定义协议约束。
const (
	// publicIDBytes 是令牌公开标识使用的随机字节数。
	publicIDBytes = 12
	// secretBytes 是令牌秘密部分使用的随机字节数。
	secretBytes = 32
	// maxNameRunes 是令牌用途名称允许的最大 Unicode 字符数。
	maxNameRunes = 80
)

// Options 提供 API 令牌服务的随机源和时钟注入点。
type Options struct {
	// Random 是令牌生成使用的密码学随机源。
	Random io.Reader
	// Now 提供当前时间，测试可注入固定时钟。
	Now func() time.Time
}

// Service 编排 API 令牌生成、验证、查询和撤销。
type Service struct {
	// store 提供令牌持久化能力。
	store Store
	// random 提供生成公开 ID 和 secret 的随机字节。
	random io.Reader
	// now 提供可测试的当前时间。
	now func() time.Time
}

// CreatedToken 保存一次性明文令牌及其公开持久化实体。
type CreatedToken struct {
	// Plaintext 是只允许在创建响应中出现一次的完整令牌。
	Plaintext string
	// Token 是不公开摘要的令牌元数据。
	Token Token
}

// NewService 校验仓储依赖并创建 API 令牌服务。
func NewService(store Store, options Options) (*Service, error) {
	// 1. 持久化依赖不能为空。
	if store == nil {
		return nil, errors.New("API token store must not be nil")
	}
	// 2. 默认使用系统密码学随机源和系统时间。
	if options.Random == nil {
		options.Random = rand.Reader
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	// 3. 保存已经规范化的依赖。
	return &Service{store: store, random: options.Random, now: options.Now}, nil
}

// Create 使用无限输出额度创建 API 令牌，保留原有调用方的简洁入口。
func (s *Service) Create(ctx context.Context, userID, name string, expiresAt *time.Time) (CreatedToken, error) {
	// 统一转交带额度入口，确保生成与持久化逻辑只有一份实现。
	return s.CreateWithQuota(ctx, userID, name, expiresAt, nil)
}

// CreateWithQuota 校验输入、生成随机令牌并保存 secret 摘要与可选输出额度。
func (s *Service) CreateWithQuota(
	ctx context.Context,
	userID string,
	name string,
	expiresAt *time.Time,
	outputTokenLimit *int64,
) (CreatedToken, error) {
	// 1. 清理并校验所属用户 ID 和用途名称。
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return CreatedToken{}, &ValidationError{Message: "user_id must not be empty"}
	}
	name = strings.TrimSpace(name)
	if utf8.RuneCountInString(name) == 0 || utf8.RuneCountInString(name) > maxNameRunes {
		return CreatedToken{}, &ValidationError{Message: "name must contain between 1 and 80 characters"}
	}
	// 2. 规范化可选过期时间，并要求其严格晚于当前时间。
	now := s.now().UTC()
	if expiresAt != nil {
		normalized := expiresAt.UTC()
		if !normalized.After(now) {
			return CreatedToken{}, &ValidationError{Message: "expires_at must be in the future"}
		}
		expiresAt = &normalized
	}
	// 3. 有限额度必须是领域允许范围内的正整数，并复制调用方指针避免后续篡改。
	if err := validateOutputTokenLimit(outputTokenLimit); err != nil {
		return CreatedToken{}, err
	}
	outputTokenLimit = cloneOutputTokenLimit(outputTokenLimit)

	// 4. 分别生成 96 位公开 ID 和 256 位秘密值。
	publicID, err := randomPart(s.random, publicIDBytes)
	if err != nil {
		return CreatedToken{}, fmt.Errorf("generate API token ID: %w", err)
	}
	secret, secretRaw, err := randomSecret(s.random)
	if err != nil {
		return CreatedToken{}, fmt.Errorf("generate API token secret: %w", err)
	}
	// 5. 只把 secret 摘要与额度配置放入待持久化实体。
	prefix := "ag_" + publicID
	token := Token{
		ID:               publicID,
		UserID:           userID,
		Name:             name,
		Prefix:           prefix,
		SecretHash:       hashSecret(secretRaw),
		Status:           StatusActive,
		ExpiresAt:        expiresAt,
		OutputTokenLimit: outputTokenLimit,
	}
	// 6. 仓储层再次确认所属用户仍处于启用状态。
	created, err := s.store.CreateAPIToken(ctx, token)
	if err != nil {
		return CreatedToken{}, fmt.Errorf("create API token: %w", err)
	}
	// 7. 完整明文仅通过本次返回值交给创建接口。
	return CreatedToken{Plaintext: prefix + "_" + secret, Token: created}, nil
}

// SetQuota 校验公开 ID 与可选额度并原子更新令牌的输出额度。
func (s *Service) SetQuota(ctx context.Context, id string, outputTokenLimit *int64) (Token, error) {
	// 1. 非法公开 ID 对外统一表现为资源不存在，避免探测内部数据。
	id = strings.TrimSpace(id)
	if !validPublicID(id) {
		return Token{}, ErrTokenNotFound
	}
	// 2. nil 表示取消限制；有限值必须保持在安全整数范围内。
	if err := validateOutputTokenLimit(outputTokenLimit); err != nil {
		return Token{}, err
	}
	// 3. 仓储在同一事务中释放过期预留并校验新额度下界。
	token, err := s.store.UpdateAPITokenQuota(ctx, id, cloneOutputTokenLimit(outputTokenLimit), s.now().UTC())
	if err != nil {
		return Token{}, fmt.Errorf("update API token quota: %w", err)
	}
	return token, nil
}

// validateOutputTokenLimit 校验可选输出令牌额度的数值边界。
func validateOutputTokenLimit(value *int64) error {
	// nil 明确表示无限额度，不参与数值校验。
	if value == nil {
		return nil
	}
	if *value < 1 || *value > MaxOutputTokenLimit {
		return &ValidationError{Message: "output_token_limit must be between 1 and 9000000000000000"}
	}
	return nil
}

// cloneOutputTokenLimit 复制可选额度，隔离调用方对原始变量的后续修改。
func cloneOutputTokenLimit(value *int64) *int64 {
	// 无限额度不需要分配新指针。
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

// Verify 严格验证完整 API 令牌并返回可信下游调用身份。
func (s *Service) Verify(ctx context.Context, plaintext string) (Principal, error) {
	// 1. 解析固定格式并提取公开 ID 与原始 secret。
	publicID, secretRaw, err := parsePlaintext(plaintext)
	if err != nil {
		return Principal{}, ErrInvalidAPIToken
	}
	// 2. 根据公开 ID 查询令牌；不存在与其他无效状态使用统一错误。
	token, err := s.store.APITokenByID(ctx, publicID)
	if err != nil {
		if errors.Is(err, ErrTokenNotFound) {
			return Principal{}, ErrInvalidAPIToken
		}
		return Principal{}, fmt.Errorf("load API token: %w", err)
	}
	// 3. 常量时间比较摘要，并检查令牌及所属用户状态。
	providedHash := hashSecret(secretRaw)
	if subtle.ConstantTimeCompare([]byte(providedHash), []byte(token.SecretHash)) != 1 ||
		token.Status != StatusActive ||
		token.OwnerStatus != identity.StatusActive {
		return Principal{}, ErrInvalidAPIToken
	}
	// 4. 检查可选过期时间。
	now := s.now().UTC()
	if token.ExpiresAt != nil && !token.ExpiresAt.After(now) {
		return Principal{}, ErrInvalidAPIToken
	}
	// 5. 记录成功使用时间；仓储层会再次检查并发撤销或禁用。
	if err := s.store.MarkAPITokenUsed(ctx, token.ID, now); err != nil {
		if errors.Is(err, ErrInvalidAPIToken) {
			return Principal{}, ErrInvalidAPIToken
		}
		return Principal{}, fmt.Errorf("mark API token used: %w", err)
	}
	// 6. 仅在全部检查成功后建立调用身份。
	return Principal{TokenID: token.ID, UserID: token.UserID}, nil
}

// List 按可选用户 ID 返回令牌公开元数据。
func (s *Service) List(ctx context.Context, userID string) ([]Token, error) {
	// 清理筛选值并由仓储层负责稳定排序。
	tokens, err := s.store.ListAPITokens(ctx, strings.TrimSpace(userID))
	if err != nil {
		return nil, fmt.Errorf("list API tokens: %w", err)
	}
	return tokens, nil
}

// Revoke 校验公开 ID 并幂等撤销指定 API 令牌。
func (s *Service) Revoke(ctx context.Context, id string) error {
	// 1. 只允许符合固定随机 ID 格式的管理请求进入数据库。
	id = strings.TrimSpace(id)
	if !validPublicID(id) {
		return ErrTokenNotFound
	}
	// 2. 仓储层保留首次撤销时间并把重复撤销视为成功。
	if err := s.store.RevokeAPIToken(ctx, id, s.now().UTC()); err != nil {
		return fmt.Errorf("revoke API token: %w", err)
	}
	return nil
}

// randomPart 从指定随机源读取固定字节数并编码为 Base64URL 字符串。
func randomPart(source io.Reader, length int) (string, error) {
	// io.ReadFull 确保随机源必须返回完整长度，否则生成失败。
	raw := make([]byte, length)
	if _, err := io.ReadFull(source, raw); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// randomSecret 生成 API 令牌秘密部分，同时返回编码值和原始字节。
func randomSecret(source io.Reader) (string, []byte, error) {
	// 原始字节用于计算摘要，编码值只用于一次性明文令牌。
	raw := make([]byte, secretBytes)
	if _, err := io.ReadFull(source, raw); err != nil {
		return "", nil, err
	}
	return base64.RawURLEncoding.EncodeToString(raw), raw, nil
}

// parsePlaintext 严格解析 ag_<public-id>_<secret> 固定长度格式。
func parsePlaintext(value string) (string, []byte, error) {
	// publicIDLength 和 secretLength 是无填充 Base64URL 的固定编码长度。
	const publicIDLength = 16
	const secretLength = 43
	// 1. 通过固定位置解析，避免 Base64URL 自身的下划线与分隔符冲突。
	if len(value) != len("ag_")+publicIDLength+1+secretLength ||
		!strings.HasPrefix(value, "ag_") ||
		value[len("ag_")+publicIDLength] != '_' {
		return "", nil, ErrInvalidAPIToken
	}
	// 2. 校验并提取公开 ID。
	publicID := value[len("ag_") : len("ag_")+publicIDLength]
	if !validPublicID(publicID) {
		return "", nil, ErrInvalidAPIToken
	}
	// 3. 解码 secret 并验证其必须恰好为 256 位。
	secret, err := base64.RawURLEncoding.DecodeString(value[len("ag_")+publicIDLength+1:])
	if err != nil || len(secret) != secretBytes {
		return "", nil, ErrInvalidAPIToken
	}
	return publicID, secret, nil
}

// validPublicID 判断字符串是否为恰好 12 字节的 Base64URL 编码。
func validPublicID(value string) bool {
	// 解码成功且长度精确匹配时才接受。
	raw, err := base64.RawURLEncoding.DecodeString(value)
	return err == nil && len(raw) == publicIDBytes
}

// hashSecret 计算 secret 的 SHA-256 十六进制摘要。
func hashSecret(secret []byte) string {
	// secret 拥有 256 位随机熵，单向摘要可安全用于后续比较。
	sum := sha256.Sum256(secret)
	return hex.EncodeToString(sum[:])
}
