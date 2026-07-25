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

// Claims 定义 Aster Gateway 后台 JWT 的完整负载。
type Claims struct {
	// Issuer 标识令牌签发方。
	Issuer string `json:"iss"`
	// Subject 保存令牌所属用户 ID。
	Subject string `json:"sub"`
	// Email 保存签发时的用户邮箱，便于审计上下文使用。
	Email string `json:"email"`
	// Role 保存签发时角色；实际授权仍以数据库当前角色为准。
	Role Role `json:"role"`
	// TokenID 是每次签发生成的唯一随机标识。
	TokenID string `json:"jti"`
	// IssuedAt 是 Unix 秒格式的签发时间。
	IssuedAt int64 `json:"iat"`
	// ExpiresAt 是 Unix 秒格式的失效时间。
	ExpiresAt int64 `json:"exp"`
}

// TokenOptions 描述 JWT 管理器的构造参数及测试注入点。
type TokenOptions struct {
	// Secret 是至少 32 字节的 HS256 签名密钥。
	Secret []byte
	// Issuer 是签发和验证时必须一致的 iss 值。
	Issuer string
	// TTL 是每个后台访问令牌的有效期。
	TTL time.Duration
	// Now 提供当前时间，测试可注入固定时钟。
	Now func() time.Time
}

// Tokens 负责严格签发和验证唯一支持的 HS256 后台 JWT。
type Tokens struct {
	// secret 是构造时复制的签名密钥。
	secret []byte
	// issuer 是允许的唯一签发者。
	issuer string
	// ttl 是签发令牌时使用的固定有效期。
	ttl time.Duration
	// now 提供可测试的当前时间。
	now func() time.Time
}

// NewTokens 校验令牌配置并创建 JWT 管理器。
func NewTokens(options TokenOptions) (*Tokens, error) {
	// 1. 强制足够长的 HMAC 密钥，避免低熵配置。
	if len(options.Secret) < 32 {
		return nil, errors.New("JWT secret must contain at least 32 bytes")
	}
	if strings.TrimSpace(options.Issuer) == "" {
		return nil, errors.New("JWT issuer must not be empty")
	}
	if options.TTL < time.Second {
		return nil, errors.New("JWT TTL must be at least one second")
	}
	// 2. 未注入测试时钟时使用系统时间。
	if options.Now == nil {
		options.Now = time.Now
	}
	// 3. 复制密钥，防止调用方后续修改原始切片影响签名行为。
	return &Tokens{
		secret: append([]byte(nil), options.Secret...),
		issuer: options.Issuer,
		ttl:    options.TTL,
		now:    options.Now,
	}, nil
}

// Issue 为指定用户签发一个带唯一 jti 和固定有效期的 HS256 JWT。
func (t *Tokens) Issue(user User) (string, int64, error) {
	// 1. 固定本次签发时间并生成随机令牌 ID。
	now := t.now().UTC()
	tokenID, err := randomTokenID()
	if err != nil {
		return "", 0, err
	}
	// 2. 构建应用所需的最小声明集合。
	claims := Claims{
		Issuer:    t.issuer,
		Subject:   user.ID,
		Email:     user.Email,
		Role:      user.Role,
		TokenID:   tokenID,
		IssuedAt:  now.Unix(),
		ExpiresAt: now.Add(t.ttl).Unix(),
	}
	// header 固定算法和类型，验证端不会接受其他算法。
	header := struct {
		// Algorithm 是固定的 HMAC-SHA256 算法标识。
		Algorithm string `json:"alg"`
		// Type 是固定的 JWT 类型标识。
		Type string `json:"typ"`
	}{Algorithm: "HS256", Type: "JWT"}

	// 3. 分别编码 Header 与 Claims。
	headerJSON, err := json.Marshal(header)
	if err != nil {
		return "", 0, fmt.Errorf("encode JWT header: %w", err)
	}
	claimsJSON, err := json.Marshal(claims)
	if err != nil {
		return "", 0, fmt.Errorf("encode JWT claims: %w", err)
	}
	// 4. 使用 Base64URL 无填充编码拼接待签名内容。
	unsigned := base64.RawURLEncoding.EncodeToString(headerJSON) + "." + base64.RawURLEncoding.EncodeToString(claimsJSON)
	// 5. 计算 HMAC-SHA256 签名并返回标准三段式 JWT。
	signature := t.sign(unsigned)
	return unsigned + "." + base64.RawURLEncoding.EncodeToString(signature), int64(t.ttl.Seconds()), nil
}

// Parse 严格验证 JWT 结构、算法、签名和全部必需声明。
func (t *Tokens) Parse(token string) (Claims, error) {
	// 1. JWT 必须由三个非空 Base64URL 分段组成。
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return Claims{}, ErrInvalidToken
	}

	// 2. Header 只接受明确的 HS256 JWT，不允许算法降级。
	var header struct {
		// Algorithm 接收待验证令牌声明的签名算法。
		Algorithm string `json:"alg"`
		// Type 接收待验证令牌声明的类型。
		Type string `json:"typ"`
	}
	if err := decodeSegment(parts[0], &header); err != nil || header.Algorithm != "HS256" || header.Type != "JWT" {
		return Claims{}, ErrInvalidToken
	}

	// 3. 在解析 Claims 前完成常量时间签名比较。
	providedSignature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || !hmac.Equal(providedSignature, t.sign(parts[0]+"."+parts[1])) {
		return Claims{}, ErrInvalidToken
	}

	// 4. 严格解码声明并取得统一 UTC 当前时间。
	var claims Claims
	if err := decodeSegment(parts[1], &claims); err != nil {
		return Claims{}, ErrInvalidToken
	}
	now := t.now().UTC()
	// 5. 校验签发者、主体、角色、时间边界和必需标识。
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
	// 6. 仅在全部验证通过后返回可信声明。
	return claims, nil
}

// sign 对指定 JWT 待签名文本计算 HMAC-SHA256。
func (t *Tokens) sign(value string) []byte {
	// 1. 使用管理器私有密钥创建新的 HMAC 状态。
	mac := hmac.New(sha256.New, t.secret)
	// 2. 写入字符串不会返回实际错误，保留返回值仅满足 io.Writer 接口。
	_, _ = mac.Write([]byte(value))
	// 3. 返回独立签名字节切片。
	return mac.Sum(nil)
}

// decodeSegment 严格解码单个 JWT Base64URL JSON 分段。
func decodeSegment(segment string, destination any) error {
	// 1. 拒绝不合法的 Base64URL 内容。
	raw, err := base64.RawURLEncoding.DecodeString(segment)
	if err != nil {
		return err
	}
	// 2. 拒绝声明结构之外的未知字段。
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return err
	}
	// 3. 确保分段只包含一个完整 JSON 值。
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("unexpected JWT JSON data")
		}
		return err
	}
	return nil
}

// randomTokenID 生成 128 位随机 JWT 标识并编码为十六进制字符串。
func randomTokenID() (string, error) {
	// 直接从系统密码学随机源读取，避免可预测的序列 ID。
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate JWT ID: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}
