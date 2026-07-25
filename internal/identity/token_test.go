package identity

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

// TestTokensIssueAndParse 验证 JWT 正常签发、有效期和声明解析。
func TestTokensIssueAndParse(t *testing.T) {
	// Arrange：使用固定时钟和用户构造令牌管理器。
	now := time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC)
	manager := newTestTokens(t, "aster-gateway", func() time.Time { return now })
	user := User{ID: "user-1", Email: "admin@example.com", Role: RoleAdmin}

	// Act：签发并立即解析令牌。
	token, expiresIn, err := manager.Issue(user)
	if err != nil {
		t.Fatalf("Issue() error = %v", err)
	}
	if expiresIn != 3600 {
		t.Fatalf("expiresIn = %d", expiresIn)
	}
	claims, err := manager.Parse(token)
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	if claims.Subject != user.ID || claims.Email != user.Email || claims.Role != RoleAdmin || claims.TokenID == "" {
		t.Fatalf("unexpected claims: %+v", claims)
	}
}

// TestTokensRejectInvalidForms 验证篡改、过期和错误签发者令牌均被拒绝。
func TestTokensRejectInvalidForms(t *testing.T) {
	// Arrange：签发一枚初始有效令牌。
	now := time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC)
	manager := newTestTokens(t, "aster-gateway", func() time.Time { return now })
	token, _, err := manager.Issue(User{ID: "user-1", Email: "admin@example.com", Role: RoleAdmin})
	if err != nil {
		t.Fatalf("Issue() error = %v", err)
	}

	// Assert：修改负载但保留旧签名后验证失败。
	parts := strings.Split(token, ".")
	tamperedPayload := base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"aster-gateway","sub":"attacker"}`))
	tampered := parts[0] + "." + tamperedPayload + "." + parts[2]
	if _, err := manager.Parse(tampered); err == nil {
		t.Fatal("tampered token accepted")
	}

	// Assert：推进时钟后令牌过期。
	now = now.Add(2 * time.Hour)
	if _, err := manager.Parse(token); err == nil {
		t.Fatal("expired token accepted")
	}

	// Assert：相同密钥但不同 issuer 仍不能接受令牌。
	now = now.Add(-2 * time.Hour)
	otherIssuer := newTestTokens(t, "other-issuer", func() time.Time { return now })
	if _, err := otherIssuer.Parse(token); err == nil {
		t.Fatal("wrong issuer accepted")
	}
}

// TestTokensRejectFutureIssuedAt 验证异常未来签发时间超过容差时被拒绝。
func TestTokensRejectFutureIssuedAt(t *testing.T) {
	// Arrange：在未来时刻签发令牌。
	issueTime := time.Date(2026, 7, 25, 14, 0, 0, 0, time.UTC)
	manager := newTestTokens(t, "aster-gateway", func() time.Time { return issueTime })
	token, _, err := manager.Issue(User{ID: "user-1", Email: "admin@example.com", Role: RoleAdmin})
	if err != nil {
		t.Fatalf("Issue() error = %v", err)
	}

	// Act / Assert：使用早两分钟的验证时钟解析并期待失败。
	parseTime := issueTime.Add(-2 * time.Minute)
	parser := newTestTokens(t, "aster-gateway", func() time.Time { return parseTime })
	if _, err := parser.Parse(token); err == nil {
		t.Fatal("future issued-at accepted")
	}
}

// newTestTokens 使用固定测试密钥、签发者和时钟创建令牌管理器。
func newTestTokens(t *testing.T, issuer string, now func() time.Time) *Tokens {
	// 标记为测试辅助函数，使构造失败定位到具体测试。
	t.Helper()
	// manager 是本次测试专用的 JWT 管理器。
	manager, err := NewTokens(TokenOptions{
		Secret: []byte("0123456789abcdef0123456789abcdef"),
		Issuer: issuer,
		TTL:    time.Hour,
		Now:    now,
	})
	if err != nil {
		t.Fatalf("NewTokens() error = %v", err)
	}
	return manager
}

// Assert：有效期和全部可信声明正确。
