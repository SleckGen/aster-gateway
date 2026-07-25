package identity

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

func TestTokensIssueAndParse(t *testing.T) {
	now := time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC)
	manager := newTestTokens(t, "aster-gateway", func() time.Time { return now })
	user := User{ID: "user-1", Email: "admin@example.com", Role: RoleAdmin}

	token, expiresIn, err := manager.Issue(user)
	if err != nil {
		t.Fatalf("Issue() error = %v", err)
	}
	if expiresIn != 3600 {
		t.Fatalf("expiresIn = %d", expiresIn)
	}
	claims, err := manager.Parse(token)
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	if claims.Subject != user.ID || claims.Email != user.Email || claims.Role != RoleAdmin || claims.TokenID == "" {
		t.Fatalf("unexpected claims: %+v", claims)
	}
}

func TestTokensRejectInvalidForms(t *testing.T) {
	now := time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC)
	manager := newTestTokens(t, "aster-gateway", func() time.Time { return now })
	token, _, err := manager.Issue(User{ID: "user-1", Email: "admin@example.com", Role: RoleAdmin})
	if err != nil {
		t.Fatalf("Issue() error = %v", err)
	}

	parts := strings.Split(token, ".")
	tamperedPayload := base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"aster-gateway","sub":"attacker"}`))
	tampered := parts[0] + "." + tamperedPayload + "." + parts[2]
	if _, err := manager.Parse(tampered); err == nil {
		t.Fatal("tampered token accepted")
	}

	now = now.Add(2 * time.Hour)
	if _, err := manager.Parse(token); err == nil {
		t.Fatal("expired token accepted")
	}

	now = now.Add(-2 * time.Hour)
	otherIssuer := newTestTokens(t, "other-issuer", func() time.Time { return now })
	if _, err := otherIssuer.Parse(token); err == nil {
		t.Fatal("wrong issuer accepted")
	}
}

func TestTokensRejectFutureIssuedAt(t *testing.T) {
	issueTime := time.Date(2026, 7, 25, 14, 0, 0, 0, time.UTC)
	manager := newTestTokens(t, "aster-gateway", func() time.Time { return issueTime })
	token, _, err := manager.Issue(User{ID: "user-1", Email: "admin@example.com", Role: RoleAdmin})
	if err != nil {
		t.Fatalf("Issue() error = %v", err)
	}

	parseTime := issueTime.Add(-2 * time.Minute)
	parser := newTestTokens(t, "aster-gateway", func() time.Time { return parseTime })
	if _, err := parser.Parse(token); err == nil {
		t.Fatal("future issued-at accepted")
	}
}

func newTestTokens(t *testing.T, issuer string, now func() time.Time) *Tokens {
	t.Helper()
	manager, err := NewTokens(TokenOptions{
		Secret: []byte("0123456789abcdef0123456789abcdef"),
		Issuer: issuer,
		TTL:    time.Hour,
		Now:    now,
	})
	if err != nil {
		t.Fatalf("NewTokens() error = %v", err)
	}
	return manager
}
