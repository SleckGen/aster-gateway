package credential

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

// TestCipherRoundTripAndRandomNonce 验证凭据往返以及随机 nonce 语义。
func TestCipherRoundTripAndRandomNonce(t *testing.T) {
	// Arrange：创建固定主密钥的真实 AES-256-GCM 加密器。
	cipher, err := New([]byte("0123456789abcdef0123456789abcdef"), nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	secret := "provider-secret-value"
	context := "provider-channel:channel-a"

	// Act：对同一凭据连续加密两次。
	first, err := cipher.Seal(secret, context)
	if err != nil {
		t.Fatalf("first Seal() error = %v", err)
	}
	second, err := cipher.Seal(secret, context)
	if err != nil {
		t.Fatalf("second Seal() error = %v", err)
	}
	opened, err := cipher.Open(first, context)

	// Assert：密文不同、没有明文且可以恢复原值。
	if first == second || strings.Contains(first, secret) {
		t.Fatalf("unsafe envelopes: %q and %q", first, second)
	}
	if err != nil || opened != secret {
		t.Fatalf("Open() = %q, %v", opened, err)
	}
}

// TestCipherRejectsInvalidEnvelope 验证错误上下文和篡改密文统一失败。
func TestCipherRejectsInvalidEnvelope(t *testing.T) {
	// Arrange：生成一份合法密文。
	cipher, err := New([]byte("0123456789abcdef0123456789abcdef"), nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	envelope, err := cipher.Seal("provider-secret-value", "provider-channel:channel-a")
	if err != nil {
		t.Fatalf("Seal() error = %v", err)
	}

	// Act / Assert：上下文交换、篡改和非法格式均返回稳定错误。
	encoded := strings.TrimPrefix(envelope, "v1.")
	payload, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("decode test envelope: %v", err)
	}
	payload[len(payload)-1] ^= 0x01
	tampered := "v1." + base64.RawURLEncoding.EncodeToString(payload)
	otherCipher, err := New([]byte("abcdef0123456789abcdef0123456789"), nil)
	if err != nil {
		t.Fatalf("new alternate cipher: %v", err)
	}
	for _, candidate := range []struct {
		name     string
		envelope string
		context  string
	}{
		{name: "wrong context", envelope: envelope, context: "provider-channel:channel-b"},
		{name: "tampered", envelope: tampered, context: "provider-channel:channel-a"},
		{name: "unknown version", envelope: "v2.payload", context: "provider-channel:channel-a"},
		{name: "invalid base64", envelope: "v1.***", context: "provider-channel:channel-a"},
	} {
		t.Run(candidate.name, func(t *testing.T) {
			if _, err := cipher.Open(candidate.envelope, candidate.context); !errors.Is(err, ErrInvalidEnvelope) {
				t.Fatalf("Open() error = %v", err)
			}
		})
	}
	// Assert：使用其他主密钥同样无法通过 GCM 认证。
	if _, err := otherCipher.Open(envelope, "provider-channel:channel-a"); !errors.Is(err, ErrInvalidEnvelope) {
		t.Fatalf("alternate key Open() error = %v", err)
	}
}

// TestNewRejectsWrongKeyLength 验证凭据加密器拒绝非 256 位主密钥。
func TestNewRejectsWrongKeyLength(t *testing.T) {
	// Act / Assert：短密钥不能构造加密器。
	if _, err := New([]byte("short"), nil); err == nil {
		t.Fatal("New() error = nil, want key length error")
	}
}
