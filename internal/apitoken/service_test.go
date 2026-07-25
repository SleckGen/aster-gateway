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

type memoryStore struct {
	tokens      map[string]Token
	ownerStatus identity.Status
	lastUsedAt  *time.Time
}

func newMemoryStore() *memoryStore {
	return &memoryStore{tokens: make(map[string]Token), ownerStatus: identity.StatusActive}
}

func (s *memoryStore) CreateAPIToken(_ context.Context, token Token) (Token, error) {
	if s.ownerStatus != identity.StatusActive {
		return Token{}, ErrOwnerUnavailable
	}
	token.OwnerStatus = s.ownerStatus
	token.CreatedAt = time.Date(2026, 7, 26, 10, 0, 0, 0, time.UTC)
	s.tokens[token.ID] = token
	return token, nil
}

func (s *memoryStore) APITokenByID(_ context.Context, id string) (Token, error) {
	token, ok := s.tokens[id]
	if !ok {
		return Token{}, ErrTokenNotFound
	}
	token.OwnerStatus = s.ownerStatus
	return token, nil
}

func (s *memoryStore) ListAPITokens(_ context.Context, userID string) ([]Token, error) {
	result := make([]Token, 0)
	for _, token := range s.tokens {
		if userID == "" || token.UserID == userID {
			token.OwnerStatus = s.ownerStatus
			result = append(result, token)
		}
	}
	return result, nil
}

func (s *memoryStore) RevokeAPIToken(_ context.Context, id string, revokedAt time.Time) error {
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

func (s *memoryStore) MarkAPITokenUsed(_ context.Context, id string, usedAt time.Time) error {
	token, ok := s.tokens[id]
	if !ok || token.Status != StatusActive {
		return ErrInvalidAPIToken
	}
	token.LastUsedAt = &usedAt
	s.tokens[id] = token
	s.lastUsedAt = &usedAt
	return nil
}

func TestCreateVerifyAndRevokeLifecycle(t *testing.T) {
	now := time.Date(2026, 7, 26, 12, 0, 0, 0, time.UTC)
	store := newMemoryStore()
	randomBytes := append(bytes.Repeat([]byte{0x01}, publicIDBytes), bytes.Repeat([]byte{0x02}, secretBytes)...)
	service := newTestService(t, store, bytes.NewReader(randomBytes), func() time.Time { return now })
	expiresAt := now.Add(time.Hour)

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

	principal, err := service.Verify(context.Background(), created.Plaintext)
	if err != nil {
		t.Fatalf("Verify() error = %v", err)
	}
	if principal.TokenID != created.Token.ID || principal.UserID != "user-1" || store.lastUsedAt == nil {
		t.Fatalf("unexpected principal or usage update: %+v, %v", principal, store.lastUsedAt)
	}

	secretStart := len(created.Token.Prefix) + 1
	replacement := byte('A')
	if created.Plaintext[secretStart] == replacement {
		replacement = 'B'
	}
	tampered := created.Plaintext[:secretStart] + string(replacement) + created.Plaintext[secretStart+1:]
	if _, err := service.Verify(context.Background(), tampered); !errors.Is(err, ErrInvalidAPIToken) {
		t.Fatalf("tampered Verify() error = %v", err)
	}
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

func TestCreateGeneratesDistinctTokens(t *testing.T) {
	randomBytes := make([]byte, 0, 2*(publicIDBytes+secretBytes))
	randomBytes = append(randomBytes, bytes.Repeat([]byte{0x05}, publicIDBytes+secretBytes)...)
	randomBytes = append(randomBytes, bytes.Repeat([]byte{0x06}, publicIDBytes+secretBytes)...)
	service := newTestService(t, newMemoryStore(), bytes.NewReader(randomBytes), time.Now)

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

func TestVerifyRejectsExpiredAndDisabledOwner(t *testing.T) {
	now := time.Date(2026, 7, 26, 12, 0, 0, 0, time.UTC)
	store := newMemoryStore()
	randomBytes := append(bytes.Repeat([]byte{0x03}, publicIDBytes), bytes.Repeat([]byte{0x04}, secretBytes)...)
	service := newTestService(t, store, bytes.NewReader(randomBytes), func() time.Time { return now })
	expiresAt := now.Add(time.Minute)
	created, err := service.Create(context.Background(), "user-1", "test", &expiresAt)
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}

	now = expiresAt
	if _, err := service.Verify(context.Background(), created.Plaintext); !errors.Is(err, ErrInvalidAPIToken) {
		t.Fatalf("expired Verify() error = %v", err)
	}
	now = expiresAt.Add(-time.Second)
	store.ownerStatus = identity.StatusDisabled
	if _, err := service.Verify(context.Background(), created.Plaintext); !errors.Is(err, ErrInvalidAPIToken) {
		t.Fatalf("disabled owner Verify() error = %v", err)
	}
}

func TestCreateValidatesInputAndOwner(t *testing.T) {
	now := time.Date(2026, 7, 26, 12, 0, 0, 0, time.UTC)
	store := newMemoryStore()
	service := newTestService(t, store, bytes.NewReader(make([]byte, 256)), func() time.Time { return now })

	tests := []struct {
		name      string
		userID    string
		tokenName string
		expiresAt *time.Time
	}{
		{name: "missing user", tokenName: "test"},
		{name: "missing name", userID: "user-1"},
		{name: "long name", userID: "user-1", tokenName: strings.Repeat("a", 81)},
		{name: "past expiry", userID: "user-1", tokenName: "test", expiresAt: timePointer(now)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := service.Create(context.Background(), test.userID, test.tokenName, test.expiresAt); err == nil {
				t.Fatal("Create() error = nil")
			}
		})
	}

	store.ownerStatus = identity.StatusDisabled
	if _, err := service.Create(context.Background(), "user-1", "test", nil); !errors.Is(err, ErrOwnerUnavailable) {
		t.Fatalf("disabled owner Create() error = %v", err)
	}
}

func TestVerifyRejectsMalformedTokens(t *testing.T) {
	service := newTestService(t, newMemoryStore(), bytes.NewReader(make([]byte, 64)), time.Now)
	for _, value := range []string{"", "ag_missing", "other_AAAAAAAAAAAAAAAA_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", "ag_AAAAAAAAAAAAAAAA_short"} {
		if _, err := service.Verify(context.Background(), value); !errors.Is(err, ErrInvalidAPIToken) {
			t.Errorf("Verify(%q) error = %v", value, err)
		}
	}
}

func newTestService(t *testing.T, store Store, random *bytes.Reader, now func() time.Time) *Service {
	t.Helper()
	service, err := NewService(store, Options{Random: random, Now: now})
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	return service
}

func timePointer(value time.Time) *time.Time {
	return &value
}
