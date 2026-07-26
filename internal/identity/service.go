package identity

import (
	"context"
	"errors"
	"fmt"
)

// Service 编排用户持久化、密码验证和后台 JWT 生命周期。
type Service struct {
	// store 提供用户数据访问能力。
	store Store
	// passwords 提供 bcrypt 哈希和比较能力。
	passwords *Passwords
	// comparePassword 执行 bcrypt 比较，并允许测试确认所有账户状态都经过相同验证步骤。
	comparePassword func(string, string) error
	// tokens 提供后台 JWT 签发和验证能力。
	tokens *Tokens
}

// LoginResult 是登录成功后返回给 HTTP 层的数据。
type LoginResult struct {
	// AccessToken 是新签发的完整后台 JWT。
	AccessToken string
	// ExpiresIn 是令牌有效秒数。
	ExpiresIn int64
	// User 是已经通过验证的当前用户。
	User User
}

// NewService 校验身份服务依赖并创建服务实例。
func NewService(store Store, passwords *Passwords, tokens *Tokens) (*Service, error) {
	// 身份服务必须完整注入，避免在请求阶段出现空指针。
	if store == nil || passwords == nil || tokens == nil {
		return nil, errors.New("identity dependencies must not be nil")
	}
	return &Service{
		store:           store,
		passwords:       passwords,
		comparePassword: passwords.Compare,
		tokens:          tokens,
	}, nil
}

// CreateUser 校验输入、哈希密码并保存一个启用状态的新用户。
func (s *Service) CreateUser(ctx context.Context, email, password string, role Role) (User, error) {
	// 1. 构建已经完成全部领域校验的用户实体。
	user, err := s.newUser(email, password, role)
	if err != nil {
		return User{}, err
	}
	// 2. 保存用户，并保留可识别的错误链。
	created, err := s.store.CreateUser(ctx, user)
	if err != nil {
		return User{}, fmt.Errorf("create user: %w", err)
	}
	return created, nil
}

// newUser 规范化身份输入、哈希密码并构建启用状态的新用户实体。
func (s *Service) newUser(email, password string, role Role) (User, error) {
	// 1. 规范化邮箱并校验角色。
	normalizedEmail, err := NormalizeEmail(email)
	if err != nil {
		return User{}, err
	}
	if !role.Valid() {
		return User{}, &ValidationError{Message: "role must be admin or operator"}
	}
	// 2. 校验并哈希密码，明文不会进入持久化对象。
	passwordHash, err := s.passwords.Hash(password)
	if err != nil {
		return User{}, err
	}
	// 3. 生成随机用户 ID。
	id, err := NewID()
	if err != nil {
		return User{}, err
	}
	// 4. 返回只包含 bcrypt 摘要、不包含明文密码的待持久化实体。
	return User{
		ID:           id,
		Email:        normalizedEmail,
		PasswordHash: passwordHash,
		Role:         role,
		Status:       StatusActive,
	}, nil
}

// Login 使用统一失败语义验证邮箱、密码和用户状态，并签发后台 JWT。
func (s *Service) Login(ctx context.Context, email, password string) (LoginResult, error) {
	// 1. 无效邮箱与其他凭据失败使用相同公开错误。
	normalizedEmail, err := NormalizeEmail(email)
	if err != nil {
		return LoginResult{}, ErrInvalidCredentials
	}
	// 2. 查询用户；不存在时仍执行一次虚拟 bcrypt 比较以降低计时差异。
	user, err := s.store.UserByEmail(ctx, normalizedEmail)
	if err != nil {
		if errors.Is(err, ErrUserNotFound) {
			s.passwords.CompareUnknown(password)
			return LoginResult{}, ErrInvalidCredentials
		}
		return LoginResult{}, fmt.Errorf("find login user: %w", err)
	}
	// 3. 无论账户是否禁用都执行 bcrypt，避免账户状态形成计时侧信道。
	passwordErr := s.comparePassword(user.PasswordHash, password)
	if passwordErr != nil || user.Status != StatusActive {
		return LoginResult{}, ErrInvalidCredentials
	}
	// 4. 仅为验证成功的启用用户签发访问令牌。
	accessToken, expiresIn, err := s.tokens.Issue(user)
	if err != nil {
		return LoginResult{}, fmt.Errorf("issue access token: %w", err)
	}
	return LoginResult{AccessToken: accessToken, ExpiresIn: expiresIn, User: user}, nil
}

// SetUserStatus 校验并持久化用户启用状态。
func (s *Service) SetUserStatus(ctx context.Context, id string, status Status) (User, error) {
	// 1. 防止非法状态绕过数据库约束进入仓储层。
	if !status.Valid() {
		return User{}, &ValidationError{Message: "status must be active or disabled"}
	}
	// 2. 更新数据库并返回最新用户实体。
	user, err := s.store.UpdateUserStatus(ctx, id, status)
	if err != nil {
		return User{}, fmt.Errorf("update user status: %w", err)
	}
	return user, nil
}

// Resolve 验证后台 JWT，并根据数据库当前状态解析可信用户。
func (s *Service) Resolve(ctx context.Context, token string) (User, error) {
	// 1. 严格验证令牌签名和声明。
	claims, err := s.tokens.Parse(token)
	if err != nil {
		return User{}, ErrInvalidToken
	}
	// 2. 重新查询用户，确保禁用和角色调整无需等待 JWT 过期。
	user, err := s.store.UserByID(ctx, claims.Subject)
	if err != nil {
		if errors.Is(err, ErrUserNotFound) {
			return User{}, ErrInvalidToken
		}
		return User{}, fmt.Errorf("resolve token user: %w", err)
	}
	// 3. 只有当前仍启用的用户可以建立请求身份。
	if user.Status != StatusActive {
		return User{}, ErrInvalidToken
	}
	return user, nil
}

// ListUsers 返回全部后台用户的公开实体列表。
func (s *Service) ListUsers(ctx context.Context) ([]User, error) {
	// 仓储层负责稳定排序，服务层仅补充错误上下文。
	users, err := s.store.ListUsers(ctx)
	if err != nil {
		return nil, fmt.Errorf("list users: %w", err)
	}
	return users, nil
}

// BootstrapAdmin 在空数据库中幂等创建首位管理员。
func (s *Service) BootstrapAdmin(ctx context.Context, email, password string) (User, bool, error) {
	// 1. 数据库已有任意用户时立即跳过引导。
	count, err := s.store.CountUsers(ctx)
	if err != nil {
		return User{}, false, fmt.Errorf("count bootstrap users: %w", err)
	}
	if count > 0 {
		return User{}, false, nil
	}
	// 2. 构建管理员实体，复用普通用户的邮箱、密码和随机 ID 规则。
	user, err := s.newUser(email, password, RoleAdmin)
	if err != nil {
		return User{}, false, err
	}
	// 3. 最终写入必须在单条 SQL 中再次确认用户表为空，关闭并发启动窗口。
	createdUser, created, err := s.store.CreateBootstrapAdmin(ctx, user)
	if err != nil {
		return User{}, false, fmt.Errorf("create bootstrap administrator: %w", err)
	}
	// 4. created=true 仅用于调用方记录一次无敏感信息的启动日志。
	return createdUser, created, nil
}
