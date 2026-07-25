// Package credential 提供上游服务商凭据的认证加密与解密能力。
package credential

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"
)

// envelopeVersion 是当前密文信封的稳定版本前缀。
const envelopeVersion = "v1"

// ErrInvalidEnvelope 统一表示密文格式、版本或认证校验失败。
var ErrInvalidEnvelope = errors.New("invalid credential envelope")

// Cipher 使用 AES-256-GCM 保护上游服务商凭据。
type Cipher struct {
	// aead 实现带认证的加密和解密。
	aead cipher.AEAD
	// random 提供每次加密使用的唯一 nonce。
	random io.Reader
}

// New 创建使用 32 字节主密钥的凭据加密器。
func New(key []byte, random io.Reader) (*Cipher, error) {
	// 1. 只接受 AES-256 所需的精确密钥长度。
	if len(key) != 32 {
		return nil, errors.New("credential encryption key must contain 32 bytes")
	}
	// 2. 从主密钥创建 AES 分组和 GCM 认证加密器。
	block, err := aes.NewCipher(append([]byte(nil), key...))
	if err != nil {
		return nil, fmt.Errorf("create credential cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("create credential GCM: %w", err)
	}
	// 3. 默认使用系统密码学随机源生成 nonce。
	if random == nil {
		random = rand.Reader
	}
	return &Cipher{aead: aead, random: random}, nil
}

// Seal 使用指定上下文作为附加认证数据加密凭据。
func (c *Cipher) Seal(plaintext, context string) (string, error) {
	// 1. 为每次加密读取一个完整且唯一的 GCM nonce。
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := io.ReadFull(c.random, nonce); err != nil {
		return "", fmt.Errorf("generate credential nonce: %w", err)
	}
	// 2. 把 nonce 与认证密文组合成自包含负载。
	payload := make([]byte, 0, len(nonce)+len(plaintext)+c.aead.Overhead())
	payload = append(payload, nonce...)
	payload = c.aead.Seal(payload, nonce, []byte(plaintext), []byte(context))
	// 3. 添加版本前缀，支持未来迁移新的信封格式。
	return envelopeVersion + "." + base64.RawURLEncoding.EncodeToString(payload), nil
}

// Open 校验密文信封、上下文绑定和认证标签后恢复凭据。
func (c *Cipher) Open(envelope, context string) (string, error) {
	// 1. 只接受当前明确支持的信封版本。
	version, encoded, found := strings.Cut(envelope, ".")
	if !found || version != envelopeVersion || encoded == "" {
		return "", ErrInvalidEnvelope
	}
	// 2. 解码 nonce 与认证密文组合负载。
	payload, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || len(payload) < c.aead.NonceSize()+c.aead.Overhead() {
		return "", ErrInvalidEnvelope
	}
	nonce := payload[:c.aead.NonceSize()]
	ciphertext := payload[c.aead.NonceSize():]
	// 3. GCM 同时验证主密钥、AAD 和密文完整性。
	plaintext, err := c.aead.Open(nil, nonce, ciphertext, []byte(context))
	if err != nil {
		return "", ErrInvalidEnvelope
	}
	return string(plaintext), nil
}
