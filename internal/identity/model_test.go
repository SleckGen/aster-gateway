package identity

import (
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

// TestNormalizeEmail 验证邮箱规范化以及无效格式拒绝行为。
func TestNormalizeEmail(t *testing.T) {
	// Act：规范化包含空白和大写字符的邮箱。
	got, err := NormalizeEmail("  Admin@Example.COM ")
	if err != nil {
		t.Fatalf("NormalizeEmail() error = %v", err)
	}
	if got != "admin@example.com" {
		t.Fatalf("NormalizeEmail() = %q", got)
	}
	for _, invalid := range []string{"", "display <user@example.com>", "not-an-email"} {
		if _, err := NormalizeEmail(invalid); err == nil {
			t.Errorf("NormalizeEmail(%q) error = nil", invalid)
		}
	}
}

// TestNewIDReturnsUUIDv4Shape 验证用户 ID 的 UUID v4 形状和随机性。
func TestNewIDReturnsUUIDv4Shape(t *testing.T) {
	// Act：连续生成两个用户 ID。
	first, err := NewID()
	if err != nil {
		t.Fatalf("NewID() error = %v", err)
	}
	second, err := NewID()
	if err != nil {
		t.Fatalf("NewID() error = %v", err)
	}
	if len(first) != 36 || first[14] != '4' || first == second {
		t.Fatalf("unexpected IDs: %q %q", first, second)
	}
}

// TestPasswordsHashAndCompare 验证 bcrypt 哈希不含明文且只接受正确密码。
func TestPasswordsHashAndCompare(t *testing.T) {
	// Arrange：使用测试最低成本创建密码组件。
	passwords, err := NewPasswords(bcrypt.MinCost)
	if err != nil {
		t.Fatalf("NewPasswords() error = %v", err)
	}
	// Act：生成密码摘要。
	hash, err := passwords.Hash("correct horse battery")
	if err != nil {
		t.Fatalf("Hash() error = %v", err)
	}
	if strings.Contains(hash, "correct horse battery") {
		t.Fatal("hash contains plaintext password")
	}
	if err := passwords.Compare(hash, "correct horse battery"); err != nil {
		t.Fatalf("Compare() correct password error = %v", err)
	}
	if err := passwords.Compare(hash, "incorrect password"); err == nil {
		t.Fatal("Compare() incorrect password error = nil")
	}
}

// TestValidatePasswordBoundaries 验证密码字符下限和字节上限。
func TestValidatePasswordBoundaries(t *testing.T) {
	// Assert：分别覆盖过短、超过 bcrypt 上限和合法密码。
	if err := ValidatePassword("too-short"); err == nil {
		t.Fatal("short password accepted")
	}
	if err := ValidatePassword(strings.Repeat("a", 73)); err == nil {
		t.Fatal("password over bcrypt byte limit accepted")
	}
	if err := ValidatePassword("long-enough-password"); err != nil {
		t.Fatalf("valid password rejected: %v", err)
	}
}

// Assert：结果统一为小写，并逐项拒绝无效格式。
// Assert：长度、版本位和唯一性均符合要求。
// Assert：摘要脱敏，正确密码成功，错误密码失败。
