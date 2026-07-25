package identity

import (
	"fmt"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"
)

const (
	MinPasswordCharacters = 12
	MaxPasswordBytes      = 72
)

type Passwords struct {
	cost      int
	dummyHash string
}

func NewPasswords(cost int) (*Passwords, error) {
	if cost < bcrypt.MinCost || cost > bcrypt.MaxCost {
		return nil, fmt.Errorf("bcrypt cost must be between %d and %d", bcrypt.MinCost, bcrypt.MaxCost)
	}
	dummyHash, err := bcrypt.GenerateFromPassword([]byte("aster-gateway-dummy-password"), cost)
	if err != nil {
		return nil, fmt.Errorf("create dummy password hash: %w", err)
	}
	return &Passwords{cost: cost, dummyHash: string(dummyHash)}, nil
}

func ValidatePassword(password string) error {
	if utf8.RuneCountInString(password) < MinPasswordCharacters {
		return &ValidationError{Message: "password must contain at least 12 characters"}
	}
	if len([]byte(password)) > MaxPasswordBytes {
		return &ValidationError{Message: "password must not exceed 72 bytes"}
	}
	return nil
}

func (p *Passwords) Hash(password string) (string, error) {
	if err := ValidatePassword(password); err != nil {
		return "", err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), p.cost)
	if err != nil {
		return "", fmt.Errorf("hash password: %w", err)
	}
	return string(hash), nil
}

func (p *Passwords) Compare(hash, password string) error {
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password))
}

func (p *Passwords) CompareUnknown(password string) {
	_ = p.Compare(p.dummyHash, password)
}
