// Package identity 实现后台用户、密码、JWT 和角色授权领域。
package identity

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"
)

// Role 表示后台用户在管理接口中的权限角色。
type Role string

// 后台用户角色枚举定义当前支持的授权层级。
const (
	// RoleAdmin 允许用户执行全部后台管理操作。
	RoleAdmin Role = "admin"
	// RoleOperator 允许用户登录并访问普通受保护资源。
	RoleOperator Role = "operator"
)

// Valid 判断角色是否属于系统支持的固定枚举。
func (r Role) Valid() bool {
	// 当前仅允许管理员和操作员两种后台角色。
	return r == RoleAdmin || r == RoleOperator
}

// Status 表示后台用户是否允许继续登录和访问。
type Status string

// 后台用户状态枚举控制所有现有凭据是否继续有效。
const (
	// StatusActive 表示用户可以正常认证和访问。
	StatusActive Status = "active"
	// StatusDisabled 表示用户及其现有凭据均应立即失效。
	StatusDisabled Status = "disabled"
)

// Valid 判断用户状态是否属于系统支持的固定枚举。
func (s Status) Valid() bool {
	// 只接受可启用和已禁用两种明确状态。
	return s == StatusActive || s == StatusDisabled
}

// User 是后台用户实体，密码哈希和更新时间不会进入公开 JSON。
type User struct {
	// ID 是由密码学安全随机数生成的 UUID v4。
	ID string `json:"id"`
	// Email 是经过清理并转为小写的唯一登录邮箱。
	Email string `json:"email"`
	// PasswordHash 保存 bcrypt 摘要，任何 API 响应都必须忽略该字段。
	PasswordHash string `json:"-"`
	// Role 决定用户可访问的后台资源。
	Role Role `json:"role"`
	// Status 决定用户是否可以继续使用所有凭据。
	Status Status `json:"status"`
	// CreatedAt 是用户首次写入数据库的时间。
	CreatedAt time.Time `json:"created_at"`
	// UpdatedAt 是用户状态或资料最后更新时间，仅供内部使用。
	UpdatedAt time.Time `json:"-"`
}

// 身份领域错误用于在仓储、服务和 HTTP 层之间进行稳定匹配。
var (
	// ErrEmailConflict 表示规范化后的邮箱已经存在。
	ErrEmailConflict = errors.New("email already exists")
	// ErrInvalidCredentials 表示登录邮箱、密码或用户状态无法通过验证。
	ErrInvalidCredentials = errors.New("invalid credentials")
	// ErrInvalidToken 表示后台 JWT 不合法或所属用户不可用。
	ErrInvalidToken = errors.New("invalid token")
	// ErrUserNotFound 表示无法根据条件找到后台用户。
	ErrUserNotFound = errors.New("user not found")
)

// ValidationError 表示用户输入不符合身份领域规则。
type ValidationError struct {
	// Message 是可以安全返回给管理端调用者的校验提示。
	Message string
}

// Error 实现 error 接口并返回具体校验消息。
func (e *ValidationError) Error() string {
	// 校验消息由领域层生成，不包含数据库或凭据细节。
	return e.Message
}

// Store 定义身份服务所需的用户持久化能力。
type Store interface {
	// CreateUser 保存新用户并返回数据库生成的时间字段。
	CreateUser(context.Context, User) (User, error)
	// CreateBootstrapAdmin 仅在用户表为空时原子创建首位管理员。
	CreateBootstrapAdmin(context.Context, User) (User, bool, error)
	// UserByEmail 根据规范化邮箱查询用户。
	UserByEmail(context.Context, string) (User, error)
	// UserByID 根据稳定用户 ID 查询用户。
	UserByID(context.Context, string) (User, error)
	// ListUsers 按稳定顺序返回全部后台用户。
	ListUsers(context.Context) ([]User, error)
	// CountUsers 返回用户总数，用于首位管理员幂等引导。
	CountUsers(context.Context) (int, error)
	// UpdateUserStatus 更新用户启用状态并返回最新实体。
	UpdateUserStatus(context.Context, string, Status) (User, error)
}

// NormalizeEmail 清理邮箱首尾空白、转换为小写并执行严格地址校验。
func NormalizeEmail(value string) (string, error) {
	// 1. 统一大小写和空白，确保唯一索引与登录查询行为一致。
	normalized := strings.ToLower(strings.TrimSpace(value))
	// 2. 提前拒绝空值和超过通用邮箱最大长度的输入。
	if normalized == "" || len(normalized) > 254 {
		return "", &ValidationError{Message: "email must be a valid address"}
	}
	// 3. 使用标准库解析，并拒绝包含显示名称等扩展格式的地址。
	address, err := mail.ParseAddress(normalized)
	if err != nil || address.Address != normalized {
		return "", &ValidationError{Message: "email must be a valid address"}
	}
	return normalized, nil
}

// NewID 生成符合 UUID v4 位布局的随机用户 ID。
func NewID() (string, error) {
	// 1. 从系统密码学随机源读取 128 位原始值。
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate user ID: %w", err)
	}
	// 2. 设置 UUID v4 版本位和 RFC 4122 变体位。
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	// 3. 编码并按标准 UUID 分组插入连字符。
	encoded := hex.EncodeToString(raw[:])
	return encoded[0:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:32], nil
}
