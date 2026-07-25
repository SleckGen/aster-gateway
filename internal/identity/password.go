package identity

import (
	"fmt"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"
)

// 密码长度常量同时满足产品规则和 bcrypt 算法边界。
const (
	// MinPasswordCharacters 是后台用户密码允许的最少 Unicode 字符数。
	MinPasswordCharacters = 12
	// MaxPasswordBytes 是 bcrypt 算法可以安全处理的最大明文字节数。
	MaxPasswordBytes = 72
)

// Passwords 封装 bcrypt 成本和用于抵抗用户枚举计时分析的虚拟摘要。
type Passwords struct {
	// cost 是生成新密码摘要时使用的 bcrypt 成本。
	cost int
	// dummyHash 用于不存在用户的登录流程，使其仍执行一次 bcrypt 比较。
	dummyHash string
}

// NewPasswords 校验 bcrypt 成本并预生成虚拟密码摘要。
func NewPasswords(cost int) (*Passwords, error) {
	// 1. 拒绝 bcrypt 实现无法处理的成本参数。
	if cost < bcrypt.MinCost || cost > bcrypt.MaxCost {
		return nil, fmt.Errorf("bcrypt cost must be between %d and %d", bcrypt.MinCost, bcrypt.MaxCost)
	}
	// 2. 按相同成本生成虚拟摘要，用于统一未知用户与已知用户的比较开销。
	dummyHash, err := bcrypt.GenerateFromPassword([]byte("aster-gateway-dummy-password"), cost)
	if err != nil {
		return nil, fmt.Errorf("create dummy password hash: %w", err)
	}
	return &Passwords{cost: cost, dummyHash: string(dummyHash)}, nil
}

// ValidatePassword 检查密码字符下限和 bcrypt 字节上限。
func ValidatePassword(password string) error {
	// 1. 按 Unicode 字符数量执行易于用户理解的最小长度限制。
	if utf8.RuneCountInString(password) < MinPasswordCharacters {
		return &ValidationError{Message: "password must contain at least 12 characters"}
	}
	// 2. 按 UTF-8 字节数执行 bcrypt 固有的 72 字节上限。
	if len([]byte(password)) > MaxPasswordBytes {
		return &ValidationError{Message: "password must not exceed 72 bytes"}
	}
	return nil
}

// Hash 校验明文密码并生成 bcrypt 摘要。
func (p *Passwords) Hash(password string) (string, error) {
	// 1. 在耗时哈希前执行领域长度校验。
	if err := ValidatePassword(password); err != nil {
		return "", err
	}
	// 2. 使用服务启动时确定的成本生成带盐摘要。
	hash, err := bcrypt.GenerateFromPassword([]byte(password), p.cost)
	if err != nil {
		return "", fmt.Errorf("hash password: %w", err)
	}
	return string(hash), nil
}

// Compare 使用常量行为的 bcrypt 比较验证明文密码。
func (p *Passwords) Compare(hash, password string) error {
	// bcrypt 会从摘要中读取盐和成本并完成安全比较。
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password))
}

// CompareUnknown 对未知用户执行一次虚拟 bcrypt 比较，以缩小登录计时差异。
func (p *Passwords) CompareUnknown(password string) {
	// 比较结果被有意丢弃，因为该路径始终返回统一凭据错误。
	_ = p.Compare(p.dummyHash, password)
}
