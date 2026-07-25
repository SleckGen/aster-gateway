package identity

import (
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

func TestNormalizeEmail(t *testing.T) {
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

func TestNewIDReturnsUUIDv4Shape(t *testing.T) {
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

func TestPasswordsHashAndCompare(t *testing.T) {
	passwords, err := NewPasswords(bcrypt.MinCost)
	if err != nil {
		t.Fatalf("NewPasswords() error = %v", err)
	}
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

func TestValidatePasswordBoundaries(t *testing.T) {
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
