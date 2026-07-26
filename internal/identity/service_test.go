package identity

import (
	"context"
	"errors"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// loginStore 提供登录服务测试所需的最小用户查询行为。
type loginStore struct {
	// Store 嵌入未使用的仓储方法，测试只覆盖 UserByEmail。
	Store
	// user 是根据邮箱查询返回的固定用户。
	user User
}

// UserByEmail 返回测试预设用户。
func (s *loginStore) UserByEmail(context.Context, string) (User, error) {
	// 登录测试不依赖实际持久化，只需返回指定账户状态。
	return s.user, nil
}

// TestLoginComparesPasswordForDisabledUser 验证禁用账户仍执行密码比较并返回统一凭据错误。
func TestLoginComparesPasswordForDisabledUser(t *testing.T) {
	// Arrange：构造禁用用户和完整身份服务依赖。
	passwords, err := NewPasswords(bcrypt.MinCost)
	if err != nil {
		t.Fatalf("NewPasswords() error = %v", err)
	}
	tokens, err := NewTokens(TokenOptions{
		Secret: []byte("0123456789abcdef0123456789abcdef"),
		Issuer: "aster-gateway",
		TTL:    time.Hour,
	})
	if err != nil {
		t.Fatalf("NewTokens() error = %v", err)
	}
	service, err := NewService(&loginStore{user: User{
		ID:           "disabled-user",
		Email:        "disabled@example.com",
		PasswordHash: "$test-hash",
		Role:         RoleOperator,
		Status:       StatusDisabled,
	}}, passwords, tokens)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	// compareCalls 记录禁用状态检查前是否完成了密码比较。
	compareCalls := 0
	service.comparePassword = func(hash, password string) error {
		compareCalls++
		if hash != "$test-hash" || password != "correct-password" {
			t.Fatalf("comparePassword() arguments = %q, %q", hash, password)
		}
		return nil
	}

	// Act：使用正确密码登录已禁用用户。
	_, err = service.Login(context.Background(), "disabled@example.com", "correct-password")

	// Assert：登录仍统一失败，但密码比较必须恰好执行一次。
	if !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("Login() error = %v", err)
	}
	if compareCalls != 1 {
		t.Fatalf("comparePassword() calls = %d, want 1", compareCalls)
	}
}
