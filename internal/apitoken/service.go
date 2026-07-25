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

const (
	publicIDBytes = 12
	secretBytes   = 32
	maxNameRunes  = 80
)

type Options struct {
	Random io.Reader
	Now    func() time.Time
}

type Service struct {
	store  Store
	random io.Reader
	now    func() time.Time
}

type CreatedToken struct {
	Plaintext string
	Token     Token
}

func NewService(store Store, options Options) (*Service, error) {
	if store == nil {
		return nil, errors.New("API token store must not be nil")
	}
	if options.Random == nil {
		options.Random = rand.Reader
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	return &Service{store: store, random: options.Random, now: options.Now}, nil
}

func (s *Service) Create(ctx context.Context, userID, name string, expiresAt *time.Time) (CreatedToken, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return CreatedToken{}, &ValidationError{Message: "user_id must not be empty"}
	}
	name = strings.TrimSpace(name)
	if utf8.RuneCountInString(name) == 0 || utf8.RuneCountInString(name) > maxNameRunes {
		return CreatedToken{}, &ValidationError{Message: "name must contain between 1 and 80 characters"}
	}
	now := s.now().UTC()
	if expiresAt != nil {
		normalized := expiresAt.UTC()
		if !normalized.After(now) {
			return CreatedToken{}, &ValidationError{Message: "expires_at must be in the future"}
		}
		expiresAt = &normalized
	}

	publicID, err := randomPart(s.random, publicIDBytes)
	if err != nil {
		return CreatedToken{}, fmt.Errorf("generate API token ID: %w", err)
	}
	secret, secretRaw, err := randomSecret(s.random)
	if err != nil {
		return CreatedToken{}, fmt.Errorf("generate API token secret: %w", err)
	}
	prefix := "ag_" + publicID
	token := Token{
		ID:         publicID,
		UserID:     userID,
		Name:       name,
		Prefix:     prefix,
		SecretHash: hashSecret(secretRaw),
		Status:     StatusActive,
		ExpiresAt:  expiresAt,
	}
	created, err := s.store.CreateAPIToken(ctx, token)
	if err != nil {
		return CreatedToken{}, fmt.Errorf("create API token: %w", err)
	}
	return CreatedToken{Plaintext: prefix + "_" + secret, Token: created}, nil
}

func (s *Service) Verify(ctx context.Context, plaintext string) (Principal, error) {
	publicID, secretRaw, err := parsePlaintext(plaintext)
	if err != nil {
		return Principal{}, ErrInvalidAPIToken
	}
	token, err := s.store.APITokenByID(ctx, publicID)
	if err != nil {
		if errors.Is(err, ErrTokenNotFound) {
			return Principal{}, ErrInvalidAPIToken
		}
		return Principal{}, fmt.Errorf("load API token: %w", err)
	}
	providedHash := hashSecret(secretRaw)
	if subtle.ConstantTimeCompare([]byte(providedHash), []byte(token.SecretHash)) != 1 ||
		token.Status != StatusActive ||
		token.OwnerStatus != identity.StatusActive {
		return Principal{}, ErrInvalidAPIToken
	}
	now := s.now().UTC()
	if token.ExpiresAt != nil && !token.ExpiresAt.After(now) {
		return Principal{}, ErrInvalidAPIToken
	}
	if err := s.store.MarkAPITokenUsed(ctx, token.ID, now); err != nil {
		if errors.Is(err, ErrInvalidAPIToken) {
			return Principal{}, ErrInvalidAPIToken
		}
		return Principal{}, fmt.Errorf("mark API token used: %w", err)
	}
	return Principal{TokenID: token.ID, UserID: token.UserID}, nil
}

func (s *Service) List(ctx context.Context, userID string) ([]Token, error) {
	tokens, err := s.store.ListAPITokens(ctx, strings.TrimSpace(userID))
	if err != nil {
		return nil, fmt.Errorf("list API tokens: %w", err)
	}
	return tokens, nil
}

func (s *Service) Revoke(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if !validPublicID(id) {
		return ErrTokenNotFound
	}
	if err := s.store.RevokeAPIToken(ctx, id, s.now().UTC()); err != nil {
		return fmt.Errorf("revoke API token: %w", err)
	}
	return nil
}

func randomPart(source io.Reader, length int) (string, error) {
	raw := make([]byte, length)
	if _, err := io.ReadFull(source, raw); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func randomSecret(source io.Reader) (string, []byte, error) {
	raw := make([]byte, secretBytes)
	if _, err := io.ReadFull(source, raw); err != nil {
		return "", nil, err
	}
	return base64.RawURLEncoding.EncodeToString(raw), raw, nil
}

func parsePlaintext(value string) (string, []byte, error) {
	const publicIDLength = 16
	const secretLength = 43
	if len(value) != len("ag_")+publicIDLength+1+secretLength ||
		!strings.HasPrefix(value, "ag_") ||
		value[len("ag_")+publicIDLength] != '_' {
		return "", nil, ErrInvalidAPIToken
	}
	publicID := value[len("ag_") : len("ag_")+publicIDLength]
	if !validPublicID(publicID) {
		return "", nil, ErrInvalidAPIToken
	}
	secret, err := base64.RawURLEncoding.DecodeString(value[len("ag_")+publicIDLength+1:])
	if err != nil || len(secret) != secretBytes {
		return "", nil, ErrInvalidAPIToken
	}
	return publicID, secret, nil
}

func validPublicID(value string) bool {
	raw, err := base64.RawURLEncoding.DecodeString(value)
	return err == nil && len(raw) == publicIDBytes
}

func hashSecret(secret []byte) string {
	sum := sha256.Sum256(secret)
	return hex.EncodeToString(sum[:])
}
