package apitoken

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"aster-gateway/internal/identity"
)

// memoryStore 是 API 令牌服务单元测试使用的内存仓储。
type memoryStore struct {
	// tokens 按公开 ID 保存测试令牌。
	tokens map[string]Token
	// ownerStatus 控制查询时返回的所属用户状态。
	ownerStatus identity.Status
	// lastUsedAt 记录最近一次使用更新，供断言使用。
	lastUsedAt *time.Time
}

// newMemoryStore 创建默认用户启用的空内存仓储。
func newMemoryStore() *memoryStore {
	// 使用非 nil map，保证测试创建路径可以直接写入。
	return &memoryStore{tokens: make(map[string]Token), ownerStatus: identity.StatusActive}
}

// CreateAPIToken 模拟只允许启用用户创建令牌的仓储行为。
func (s *memoryStore) CreateAPIToken(_ context.Context, token Token) (Token, error) {
	// 先检查用户状态，再补齐数据库生成字段。
	if s.ownerStatus != identity.StatusActive {
		return Token{}, ErrOwnerUnavailable
	}
	token.OwnerStatus = s.ownerStatus
	token.CreatedAt = time.Date(2026, 7, 26, 10, 0, 0, 0, time.UTC)
	s.tokens[token.ID] = token
	return token, nil
}

// APITokenByID 根据公开 ID 返回令牌和当前用户状态。
func (s *memoryStore) APITokenByID(_ context.Context, id string) (Token, error) {
	// 不存在时转换为令牌领域错误。
	token, ok := s.tokens[id]
	if !ok {
		return Token{}, ErrTokenNotFound
	}
	token.OwnerStatus = s.ownerStatus
	return token, nil
}

// ListAPITokens 按可选用户 ID 过滤内存令牌。
func (s *memoryStore) ListAPITokens(_ context.Context, userID string) ([]Token, error) {
	// result 初始化为空切片以匹配真实仓储 JSON 行为。
	result := make([]Token, 0)
	for _, token := range s.tokens {
		if userID == "" || token.UserID == userID {
			token.OwnerStatus = s.ownerStatus
			result = append(result, token)
		}
	}
	return result, nil
}

// RevokeAPIToken 幂等设置状态并保留首次撤销时间。
func (s *memoryStore) RevokeAPIToken(_ context.Context, id string, revokedAt time.Time) error {
	// 查询目标令牌并处理不存在情况。
	token, ok := s.tokens[id]
	if !ok {
		return ErrTokenNotFound
	}
	token.Status = StatusRevoked
	if token.RevokedAt == nil {
		token.RevokedAt = &revokedAt
	}
	s.tokens[id] = token
	return nil
}

// MarkAPITokenUsed 仅为启用令牌记录使用时间。
func (s *memoryStore) MarkAPITokenUsed(_ context.Context, id string, usedAt time.Time) error {
	// 同时检查存在性和当前令牌状态。
	token, ok := s.tokens[id]
	if !ok || token.Status != StatusActive {
		return ErrInvalidAPIToken
	}
	token.LastUsedAt = &usedAt
	s.tokens[id] = token
	s.lastUsedAt = &usedAt
	return nil
}

// UpdateAPITokenQuota 模拟清理完成后的原子额度更新。
func (s *memoryStore) UpdateAPITokenQuota(
	_ context.Context,
	id string,
	outputTokenLimit *int64,
	_ time.Time,
) (Token, error) {
	// 1. 不存在的令牌返回与真实仓储一致的领域错误。
	token, ok := s.tokens[id]
	if !ok {
		return Token{}, ErrTokenNotFound
	}
	// 2. 有限额度不得低于当前已用量与预留量之和。
	if outputTokenLimit != nil &&
		(token.OutputTokensUsed > *outputTokenLimit ||
			token.OutputTokensReserved > *outputTokenLimit-token.OutputTokensUsed) {
		return Token{}, ErrQuotaConflict
	}
	token.OutputTokenLimit = cloneOutputTokenLimit(outputTokenLimit)
	if outputTokenLimit == nil {
		token.OutputTokensRemaining = nil
	} else {
		remaining := *outputTokenLimit - token.OutputTokensUsed - token.OutputTokensReserved
		token.OutputTokensRemaining = &remaining
	}
	s.tokens[id] = token
	return token, nil
}

// TestCreateVerifyAndRevokeLifecycle 验证令牌核心生命周期和公开 JSON 脱敏。
func TestCreateVerifyAndRevokeLifecycle(t *testing.T) {
	// Arrange：固定时钟和随机字节，创建可重复测试服务。
	now := time.Date(2026, 7, 26, 12, 0, 0, 0, time.UTC)
	store := newMemoryStore()
	randomBytes := append(bytes.Repeat([]byte{0x01}, publicIDBytes), bytes.Repeat([]byte{0x02}, secretBytes)...)
	service := newTestService(t, store, bytes.NewReader(randomBytes), func() time.Time { return now })
	expiresAt := now.Add(time.Hour)

	// Act：创建一枚带过期时间的令牌。
	created, err := service.Create(context.Background(), "user-1", " local development ", &expiresAt)
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if !strings.HasPrefix(created.Plaintext, created.Token.Prefix+"_") || created.Token.Name != "local development" {
		t.Fatalf("unexpected created token: %+v", created)
	}
	if len(created.Token.SecretHash) != 64 || strings.Contains(created.Token.SecretHash, created.Plaintext) {
		t.Fatal("token secret was not stored as a digest")
	}
	encoded, err := json.Marshal(created.Token)
	if err != nil {
		t.Fatalf("marshal token: %v", err)
	}
	if strings.Contains(string(encoded), "secret") || strings.Contains(string(encoded), created.Plaintext) {
		t.Fatalf("public token JSON leaked secret data: %s", encoded)
	}

	// Act / Assert：正确明文建立身份并更新时间。
	principal, err := service.Verify(context.Background(), created.Plaintext)
	if err != nil {
		t.Fatalf("Verify() error = %v", err)
	}
	if principal.TokenID != created.Token.ID || principal.UserID != "user-1" || store.lastUsedAt == nil {
		t.Fatalf("unexpected principal or usage update: %+v, %v", principal, store.lastUsedAt)
	}

	// Assert：修改 secret 后统一验证失败。
	secretStart := len(created.Token.Prefix) + 1
	replacement := byte('A')
	if created.Plaintext[secretStart] == replacement {
		replacement = 'B'
	}
	tampered := created.Plaintext[:secretStart] + string(replacement) + created.Plaintext[secretStart+1:]
	if _, err := service.Verify(context.Background(), tampered); !errors.Is(err, ErrInvalidAPIToken) {
		t.Fatalf("tampered Verify() error = %v", err)
	}
	// Act / Assert：撤销幂等，且撤销后验证失败。
	if err := service.Revoke(context.Background(), created.Token.ID); err != nil {
		t.Fatalf("Revoke() error = %v", err)
	}
	if err := service.Revoke(context.Background(), created.Token.ID); err != nil {
		t.Fatalf("second Revoke() error = %v", err)
	}
	if _, err := service.Verify(context.Background(), created.Plaintext); !errors.Is(err, ErrInvalidAPIToken) {
		t.Fatalf("revoked Verify() error = %v", err)
	}
}

// TestCreateGeneratesDistinctTokens 验证连续创建使用不同随机 ID 和 secret。
func TestCreateGeneratesDistinctTokens(t *testing.T) {
	// Arrange：为两次创建提供两组不同确定性随机字节。
	randomBytes := make([]byte, 0, 2*(publicIDBytes+secretBytes))
	randomBytes = append(randomBytes, bytes.Repeat([]byte{0x05}, publicIDBytes+secretBytes)...)
	randomBytes = append(randomBytes, bytes.Repeat([]byte{0x06}, publicIDBytes+secretBytes)...)
	service := newTestService(t, newMemoryStore(), bytes.NewReader(randomBytes), time.Now)

	// Act：连续创建两个令牌。
	first, err := service.Create(context.Background(), "user-1", "first", nil)
	if err != nil {
		t.Fatalf("first Create() error = %v", err)
	}
	second, err := service.Create(context.Background(), "user-1", "second", nil)
	if err != nil {
		t.Fatalf("second Create() error = %v", err)
	}
	if first.Plaintext == second.Plaintext || first.Token.ID == second.Token.ID {
		t.Fatal("generated API tokens are not unique")
	}
}

// TestVerifyRejectsExpiredAndDisabledOwner 验证时间和所属用户状态检查。
func TestVerifyRejectsExpiredAndDisabledOwner(t *testing.T) {
	// Arrange：创建一分钟后过期的令牌。
	now := time.Date(2026, 7, 26, 12, 0, 0, 0, time.UTC)
	store := newMemoryStore()
	randomBytes := append(bytes.Repeat([]byte{0x03}, publicIDBytes), bytes.Repeat([]byte{0x04}, secretBytes)...)
	service := newTestService(t, store, bytes.NewReader(randomBytes), func() time.Time { return now })
	expiresAt := now.Add(time.Minute)
	created, err := service.Create(context.Background(), "user-1", "test", &expiresAt)
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}

	// Assert：到达过期时刻后验证失败。
	now = expiresAt
	if _, err := service.Verify(context.Background(), created.Plaintext); !errors.Is(err, ErrInvalidAPIToken) {
		t.Fatalf("expired Verify() error = %v", err)
	}
	// Assert：未过期但所属用户禁用时仍验证失败。
	now = expiresAt.Add(-time.Second)
	store.ownerStatus = identity.StatusDisabled
	if _, err := service.Verify(context.Background(), created.Plaintext); !errors.Is(err, ErrInvalidAPIToken) {
		t.Fatalf("disabled owner Verify() error = %v", err)
	}
}

// TestCreateValidatesInputAndOwner 验证创建输入边界和所属用户状态。
func TestCreateValidatesInputAndOwner(t *testing.T) {
	// Arrange：创建固定时间和充足随机字节的服务。
	now := time.Date(2026, 7, 26, 12, 0, 0, 0, time.UTC)
	store := newMemoryStore()
	service := newTestService(t, store, bytes.NewReader(make([]byte, 256)), func() time.Time { return now })

	// tests 覆盖缺少用户、缺少名称、名称过长和过期时间错误。
	tests := []struct {
		// name 是子测试名称。
		name string
		// userID 是令牌所属用户输入。
		userID string
		// tokenName 是令牌用途名称输入。
		tokenName string
		// expiresAt 是可选过期时间输入。
		expiresAt *time.Time
	}{
		{name: "missing user", tokenName: "test"},
		{name: "missing name", userID: "user-1"},
		{name: "long name", userID: "user-1", tokenName: strings.Repeat("a", 81)},
		{name: "past expiry", userID: "user-1", tokenName: "test", expiresAt: timePointer(now)},
	}
	// 逐项验证输入错误。
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := service.Create(context.Background(), test.userID, test.tokenName, test.expiresAt); err == nil {
				t.Fatal("Create() error = nil")
			}
		})
	}

	// Assert：即使输入合法，禁用用户仍不能创建令牌。
	store.ownerStatus = identity.StatusDisabled
	if _, err := service.Create(context.Background(), "user-1", "test", nil); !errors.Is(err, ErrOwnerUnavailable) {
		t.Fatalf("disabled owner Create() error = %v", err)
	}
}

// TestVerifyRejectsMalformedTokens 验证各种非固定格式令牌统一失败。
func TestVerifyRejectsMalformedTokens(t *testing.T) {
	// Arrange：验证格式错误不需要仓储数据。
	service := newTestService(t, newMemoryStore(), bytes.NewReader(make([]byte, 64)), time.Now)
	// Act / Assert：逐项验证错误前缀、长度和分段。
	for _, value := range []string{"", "ag_missing", "other_AAAAAAAAAAAAAAAA_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", "ag_AAAAAAAAAAAAAAAA_short"} {
		if _, err := service.Verify(context.Background(), value); !errors.Is(err, ErrInvalidAPIToken) {
			t.Errorf("Verify(%q) error = %v", value, err)
		}
	}
}

// newTestService 使用指定仓储、随机源和时钟创建测试令牌服务。
func newTestService(t *testing.T, store Store, random *bytes.Reader, now func() time.Time) *Service {
	// 标记为测试辅助函数，使构造失败定位到调用测试。
	t.Helper()
	// service 是本次测试使用的领域服务。
	service, err := NewService(store, Options{Random: random, Now: now})
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	return service
}

// timePointer 返回指定时间的独立指针，便于表驱动测试构造可选值。
func timePointer(value time.Time) *time.Time {
	// value 是按值传入的副本，返回地址不会修改调用方变量。
	return &value
}

// Assert：格式、名称、摘要和 JSON 脱敏符合要求。
// Assert：完整令牌和公开 ID 均不重复。
