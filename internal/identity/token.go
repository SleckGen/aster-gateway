package identity

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

type Claims struct {
	Issuer    string `json:"iss"`
	Subject   string `json:"sub"`
	Email     string `json:"email"`
	Role      Role   `json:"role"`
	TokenID   string `json:"jti"`
	IssuedAt  int64  `json:"iat"`
	ExpiresAt int64  `json:"exp"`
}

type TokenOptions struct {
	Secret []byte
	Issuer string
	TTL    time.Duration
	Now    func() time.Time
}

type Tokens struct {
	secret []byte
	issuer string
	ttl    time.Duration
	now    func() time.Time
}

func NewTokens(options TokenOptions) (*Tokens, error) {
	if len(options.Secret) < 32 {
		return nil, errors.New("JWT secret must contain at least 32 bytes")
	}
	if strings.TrimSpace(options.Issuer) == "" {
		return nil, errors.New("JWT issuer must not be empty")
	}
	if options.TTL < time.Second {
		return nil, errors.New("JWT TTL must be at least one second")
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	return &Tokens{
		secret: append([]byte(nil), options.Secret...),
		issuer: options.Issuer,
		ttl:    options.TTL,
		now:    options.Now,
	}, nil
}

func (t *Tokens) Issue(user User) (string, int64, error) {
	now := t.now().UTC()
	tokenID, err := randomTokenID()
	if err != nil {
		return "", 0, err
	}
	claims := Claims{
		Issuer:    t.issuer,
		Subject:   user.ID,
		Email:     user.Email,
		Role:      user.Role,
		TokenID:   tokenID,
		IssuedAt:  now.Unix(),
		ExpiresAt: now.Add(t.ttl).Unix(),
	}
	header := struct {
		Algorithm string `json:"alg"`
		Type      string `json:"typ"`
	}{Algorithm: "HS256", Type: "JWT"}

	headerJSON, err := json.Marshal(header)
	if err != nil {
		return "", 0, fmt.Errorf("encode JWT header: %w", err)
	}
	claimsJSON, err := json.Marshal(claims)
	if err != nil {
		return "", 0, fmt.Errorf("encode JWT claims: %w", err)
	}
	unsigned := base64.RawURLEncoding.EncodeToString(headerJSON) + "." + base64.RawURLEncoding.EncodeToString(claimsJSON)
	signature := t.sign(unsigned)
	return unsigned + "." + base64.RawURLEncoding.EncodeToString(signature), int64(t.ttl.Seconds()), nil
}

func (t *Tokens) Parse(token string) (Claims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return Claims{}, ErrInvalidToken
	}

	var header struct {
		Algorithm string `json:"alg"`
		Type      string `json:"typ"`
	}
	if err := decodeSegment(parts[0], &header); err != nil || header.Algorithm != "HS256" || header.Type != "JWT" {
		return Claims{}, ErrInvalidToken
	}

	providedSignature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || !hmac.Equal(providedSignature, t.sign(parts[0]+"."+parts[1])) {
		return Claims{}, ErrInvalidToken
	}

	var claims Claims
	if err := decodeSegment(parts[1], &claims); err != nil {
		return Claims{}, ErrInvalidToken
	}
	now := t.now().UTC()
	if claims.Issuer != t.issuer ||
		claims.Subject == "" ||
		claims.Email == "" ||
		!claims.Role.Valid() ||
		claims.TokenID == "" ||
		claims.ExpiresAt <= now.Unix() ||
		claims.ExpiresAt <= claims.IssuedAt ||
		claims.IssuedAt > now.Add(time.Minute).Unix() ||
		claims.IssuedAt <= 0 {
		return Claims{}, ErrInvalidToken
	}
	return claims, nil
}

func (t *Tokens) sign(value string) []byte {
	mac := hmac.New(sha256.New, t.secret)
	_, _ = mac.Write([]byte(value))
	return mac.Sum(nil)
}

func decodeSegment(segment string, destination any) error {
	raw, err := base64.RawURLEncoding.DecodeString(segment)
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("unexpected JWT JSON data")
		}
		return err
	}
	return nil
}

func randomTokenID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate JWT ID: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}
