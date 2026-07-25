package sqlstore

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"aster-gateway/internal/apitoken"
	"aster-gateway/internal/identity"
)

func TestAPITokenRepositoryLifecycle(t *testing.T) {
	ctx := context.Background()
	store := openMigratedStore(t)
	user, err := store.CreateUser(ctx, identity.User{
		ID:           "owner-1",
		Email:        "owner@example.com",
		PasswordHash: "$hash",
		Role:         identity.RoleOperator,
		Status:       identity.StatusActive,
	})
	if err != nil {
		t.Fatalf("CreateUser() error = %v", err)
	}
	expiresAt := time.Date(2026, 8, 26, 0, 0, 0, 0, time.UTC)
	created, err := store.CreateAPIToken(ctx, apitoken.Token{
		ID:         "AAAAAAAAAAAAAAAA",
		UserID:     user.ID,
		Name:       "development",
		Prefix:     "ag_AAAAAAAAAAAAAAAA",
		SecretHash: "digest",
		Status:     apitoken.StatusActive,
		ExpiresAt:  &expiresAt,
	})
	if err != nil {
		t.Fatalf("CreateAPIToken() error = %v", err)
	}
	if created.SecretHash != "digest" || created.OwnerStatus != identity.StatusActive || created.CreatedAt.IsZero() {
		t.Fatalf("unexpected created token: %+v", created)
	}

	usedAt := time.Date(2026, 7, 26, 14, 0, 0, 0, time.UTC)
	if err := store.MarkAPITokenUsed(ctx, created.ID, usedAt); err != nil {
		t.Fatalf("MarkAPITokenUsed() error = %v", err)
	}
	loaded, err := store.APITokenByID(ctx, created.ID)
	if err != nil || loaded.LastUsedAt == nil || !loaded.LastUsedAt.Equal(usedAt) {
		t.Fatalf("APITokenByID() = %+v, %v", loaded, err)
	}

	tokens, err := store.ListAPITokens(ctx, user.ID)
	if err != nil || len(tokens) != 1 {
		t.Fatalf("ListAPITokens() = %d, %v", len(tokens), err)
	}
	if tokens, err := store.ListAPITokens(ctx, "other"); err != nil || len(tokens) != 0 {
		t.Fatalf("filtered ListAPITokens() = %d, %v", len(tokens), err)
	}

	revokedAt := usedAt.Add(time.Hour)
	if err := store.RevokeAPIToken(ctx, created.ID, revokedAt); err != nil {
		t.Fatalf("RevokeAPIToken() error = %v", err)
	}
	if err := store.RevokeAPIToken(ctx, created.ID, revokedAt.Add(time.Hour)); err != nil {
		t.Fatalf("second RevokeAPIToken() error = %v", err)
	}
	revoked, err := store.APITokenByID(ctx, created.ID)
	if err != nil || revoked.Status != apitoken.StatusRevoked || revoked.RevokedAt == nil || !revoked.RevokedAt.Equal(revokedAt) {
		t.Fatalf("revoked APITokenByID() = %+v, %v", revoked, err)
	}
	if err := store.MarkAPITokenUsed(ctx, created.ID, revokedAt); !errors.Is(err, apitoken.ErrInvalidAPIToken) {
		t.Fatalf("revoked MarkAPITokenUsed() error = %v", err)
	}
}

func TestAPITokenRepositoryRequiresActiveOwner(t *testing.T) {
	ctx := context.Background()
	store := openMigratedStore(t)
	if _, err := store.CreateAPIToken(ctx, apitoken.Token{
		ID:         "AAAAAAAAAAAAAAAA",
		UserID:     "missing",
		Name:       "test",
		Prefix:     "ag_AAAAAAAAAAAAAAAA",
		SecretHash: "digest",
		Status:     apitoken.StatusActive,
	}); !errors.Is(err, apitoken.ErrOwnerUnavailable) {
		t.Fatalf("missing owner CreateAPIToken() error = %v", err)
	}

	user, err := store.CreateUser(ctx, identity.User{
		ID:           "disabled-owner",
		Email:        "disabled@example.com",
		PasswordHash: "$hash",
		Role:         identity.RoleOperator,
		Status:       identity.StatusDisabled,
	})
	if err != nil {
		t.Fatalf("CreateUser() error = %v", err)
	}
	if _, err := store.CreateAPIToken(ctx, apitoken.Token{
		ID:         "BBBBBBBBBBBBBBBB",
		UserID:     user.ID,
		Name:       "test",
		Prefix:     "ag_BBBBBBBBBBBBBBBB",
		SecretHash: "digest",
		Status:     apitoken.StatusActive,
	}); !errors.Is(err, apitoken.ErrOwnerUnavailable) {
		t.Fatalf("disabled owner CreateAPIToken() error = %v", err)
	}
}

func TestMarkAPITokenUsedRequiresActiveOwner(t *testing.T) {
	ctx := context.Background()
	store := openMigratedStore(t)
	user, err := store.CreateUser(ctx, identity.User{
		ID:           "owner-to-disable",
		Email:        "disable-after-create@example.com",
		PasswordHash: "$hash",
		Role:         identity.RoleOperator,
		Status:       identity.StatusActive,
	})
	if err != nil {
		t.Fatalf("CreateUser() error = %v", err)
	}
	token, err := store.CreateAPIToken(ctx, apitoken.Token{
		ID:         "CCCCCCCCCCCCCCCC",
		UserID:     user.ID,
		Name:       "test",
		Prefix:     "ag_CCCCCCCCCCCCCCCC",
		SecretHash: "digest",
		Status:     apitoken.StatusActive,
	})
	if err != nil {
		t.Fatalf("CreateAPIToken() error = %v", err)
	}
	if _, err := store.UpdateUserStatus(ctx, user.ID, identity.StatusDisabled); err != nil {
		t.Fatalf("UpdateUserStatus() error = %v", err)
	}
	if err := store.MarkAPITokenUsed(ctx, token.ID, time.Now()); !errors.Is(err, apitoken.ErrInvalidAPIToken) {
		t.Fatalf("disabled owner MarkAPITokenUsed() error = %v", err)
	}
}

func TestAPITokenRepositoryReturnsNotFound(t *testing.T) {
	ctx := context.Background()
	store := openMigratedStore(t)
	if _, err := store.APITokenByID(ctx, "missing"); !errors.Is(err, apitoken.ErrTokenNotFound) {
		t.Fatalf("APITokenByID() error = %v", err)
	}
	if err := store.RevokeAPIToken(ctx, "missing", time.Now()); !errors.Is(err, apitoken.ErrTokenNotFound) {
		t.Fatalf("RevokeAPIToken() error = %v", err)
	}
}

func openMigratedStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(context.Background(), Options{
		Driver:       "sqlite",
		DSN:          fmt.Sprintf("file:%s-api-tokens?mode=memory&cache=shared", t.Name()),
		MaxOpenConns: 1,
		MaxIdleConns: 1,
	})
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Migrate(context.Background()); err != nil {
		t.Fatalf("Migrate() error = %v", err)
	}
	return store
}
