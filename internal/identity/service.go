package identity

import (
	"context"
	"errors"
	"fmt"
)

type Service struct {
	store     Store
	passwords *Passwords
	tokens    *Tokens
}

type LoginResult struct {
	AccessToken string
	ExpiresIn   int64
	User        User
}

func NewService(store Store, passwords *Passwords, tokens *Tokens) (*Service, error) {
	if store == nil || passwords == nil || tokens == nil {
		return nil, errors.New("identity dependencies must not be nil")
	}
	return &Service{store: store, passwords: passwords, tokens: tokens}, nil
}

func (s *Service) CreateUser(ctx context.Context, email, password string, role Role) (User, error) {
	normalizedEmail, err := NormalizeEmail(email)
	if err != nil {
		return User{}, err
	}
	if !role.Valid() {
		return User{}, &ValidationError{Message: "role must be admin or operator"}
	}
	passwordHash, err := s.passwords.Hash(password)
	if err != nil {
		return User{}, err
	}
	id, err := NewID()
	if err != nil {
		return User{}, err
	}
	user, err := s.store.CreateUser(ctx, User{
		ID:           id,
		Email:        normalizedEmail,
		PasswordHash: passwordHash,
		Role:         role,
		Status:       StatusActive,
	})
	if err != nil {
		return User{}, fmt.Errorf("create user: %w", err)
	}
	return user, nil
}

func (s *Service) Login(ctx context.Context, email, password string) (LoginResult, error) {
	normalizedEmail, err := NormalizeEmail(email)
	if err != nil {
		return LoginResult{}, ErrInvalidCredentials
	}
	user, err := s.store.UserByEmail(ctx, normalizedEmail)
	if err != nil {
		if errors.Is(err, ErrUserNotFound) {
			s.passwords.CompareUnknown(password)
			return LoginResult{}, ErrInvalidCredentials
		}
		return LoginResult{}, fmt.Errorf("find login user: %w", err)
	}
	if user.Status != StatusActive || s.passwords.Compare(user.PasswordHash, password) != nil {
		return LoginResult{}, ErrInvalidCredentials
	}
	accessToken, expiresIn, err := s.tokens.Issue(user)
	if err != nil {
		return LoginResult{}, fmt.Errorf("issue access token: %w", err)
	}
	return LoginResult{AccessToken: accessToken, ExpiresIn: expiresIn, User: user}, nil
}

func (s *Service) SetUserStatus(ctx context.Context, id string, status Status) (User, error) {
	if !status.Valid() {
		return User{}, &ValidationError{Message: "status must be active or disabled"}
	}
	user, err := s.store.UpdateUserStatus(ctx, id, status)
	if err != nil {
		return User{}, fmt.Errorf("update user status: %w", err)
	}
	return user, nil
}

func (s *Service) Resolve(ctx context.Context, token string) (User, error) {
	claims, err := s.tokens.Parse(token)
	if err != nil {
		return User{}, ErrInvalidToken
	}
	user, err := s.store.UserByID(ctx, claims.Subject)
	if err != nil {
		if errors.Is(err, ErrUserNotFound) {
			return User{}, ErrInvalidToken
		}
		return User{}, fmt.Errorf("resolve token user: %w", err)
	}
	if user.Status != StatusActive {
		return User{}, ErrInvalidToken
	}
	return user, nil
}

func (s *Service) ListUsers(ctx context.Context) ([]User, error) {
	users, err := s.store.ListUsers(ctx)
	if err != nil {
		return nil, fmt.Errorf("list users: %w", err)
	}
	return users, nil
}

func (s *Service) BootstrapAdmin(ctx context.Context, email, password string) (User, bool, error) {
	count, err := s.store.CountUsers(ctx)
	if err != nil {
		return User{}, false, fmt.Errorf("count bootstrap users: %w", err)
	}
	if count > 0 {
		return User{}, false, nil
	}
	user, err := s.CreateUser(ctx, email, password, RoleAdmin)
	if err != nil {
		if errors.Is(err, ErrEmailConflict) {
			return User{}, false, nil
		}
		return User{}, false, err
	}
	return user, true, nil
}
