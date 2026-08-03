// Package config 集中读取、解析并校验 Aster Gateway 的运行时配置。
package config

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/mail"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// defaultDevelopmentJWTSecret 是仅供非生产环境本地启动使用的默认 JWT 密钥。
const defaultDevelopmentJWTSecret = "aster-gateway-development-secret-change-me"

// defaultDevelopmentProviderCredentialKey 是仅供非生产环境使用的固定 Base64 主密钥。
const defaultDevelopmentProviderCredentialKey = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="

// defaultDevelopmentProviderCredentialKeyPlaintext 是开发默认主密钥解码后的固定字节。
const defaultDevelopmentProviderCredentialKeyPlaintext = "0123456789abcdef0123456789abcdef"

// LookupFunc 抽象配置键查询函数，便于生产环境读取系统变量并在测试中注入数据。
type LookupFunc func(string) (string, bool)

// Config 汇总应用启动和运行所需的全部配置分组。
type Config struct {
	// App 保存应用身份和运行环境配置。
	App App
	// HTTP 保存 HTTP 服务器生命周期配置。
	HTTP HTTP
	// Logging 保存结构化日志配置。
	Logging Logging
	// Database 保存数据库连接池配置。
	Database Database
	// Auth 保存后台认证和管理员引导配置。
	Auth Auth
	// Security 保存上游凭据加密等安全配置。
	Security Security
	// Upstream 保存模型服务商 HTTP 调用配置。
	Upstream Upstream
	// Routing 保存多渠道选择、故障转移和熔断配置。
	Routing Routing
	// Usage 保存输出额度预留的崩溃恢复租约配置。
	Usage Usage
	// Abuse 保存登录和模型入口的速率及并发保护配置。
	Abuse Abuse
}

// App 描述应用名称、版本和环境。
type App struct {
	// Name 是健康检查和日志使用的服务名称。
	Name string
	// Version 是对外暴露的构建版本。
	Version string
	// Env 标识 development、test 或 production 运行环境。
	Env string
}

// HTTP 描述 HTTP 监听地址及各阶段超时。
type HTTP struct {
	// Addr 是 host:port 格式的监听地址。
	Addr string
	// ReadHeaderTimeout 限制读取请求头的最长时间。
	ReadHeaderTimeout time.Duration
	// ReadTimeout 限制读取完整请求的最长时间。
	ReadTimeout time.Duration
	// WriteTimeout 限制每次实际响应写入占用连接的最长时间。
	WriteTimeout time.Duration
	// IdleTimeout 限制 keep-alive 空闲连接的存活时间。
	IdleTimeout time.Duration
	// ShutdownTimeout 限制优雅关闭等待时间。
	ShutdownTimeout time.Duration
	// AllowedOrigins 保存允许跨域访问的精确浏览器来源。
	AllowedOrigins []string
}

// Logging 描述日志输出策略。
type Logging struct {
	// Level 是允许输出的最低日志级别。
	Level string
}

// Database 描述 SQL 驱动、连接地址和连接池大小。
type Database struct {
	// Driver 是 database/sql 使用的驱动名称。
	Driver string
	// DSN 是数据库驱动使用的连接字符串。
	DSN string
	// MaxOpenConns 是连接池允许同时打开的最大连接数。
	MaxOpenConns int
	// MaxIdleConns 是连接池保留的最大空闲连接数。
	MaxIdleConns int
}

// Auth 描述后台 JWT、密码哈希和首位管理员引导策略。
type Auth struct {
	// Issuer 是 JWT iss 声明的固定值。
	Issuer string
	// JWTSecret 是 HS256 签名密钥，不得写入日志。
	JWTSecret string
	// AccessTokenTTL 是后台访问令牌有效期。
	AccessTokenTTL time.Duration
	// BcryptCost 是密码哈希使用的 bcrypt 成本。
	BcryptCost int
	// BootstrapAdminEmail 是可选的首位管理员邮箱。
	BootstrapAdminEmail string
	// BootstrapAdminPassword 是可选的首位管理员密码。
	BootstrapAdminPassword string
}

// Security 描述上游服务商凭据保护配置。
type Security struct {
	// ProviderCredentialKey 是解码后的 32 字节 AES-256-GCM 主密钥。
	ProviderCredentialKey []byte
}

// Upstream 描述模型服务商 HTTP 请求边界。
type Upstream struct {
	// RequestTimeout 限制模型发现和非流式请求总时长，也限制流式请求完整打开阶段。
	RequestTimeout time.Duration
	// StreamIdleTimeout 限制两个完整 SSE 事件之间的等待时长。
	StreamIdleTimeout time.Duration
	// StreamMaxDuration 限制单次 SSE 流的完整生命周期。
	StreamMaxDuration time.Duration
}

// Routing 描述多渠道路由和内存熔断器的运行边界。
type Routing struct {
	// MaxAttempts 限制单个下游请求实际发起的上游调用次数。
	MaxAttempts int
	// TotalTimeout 限制候选选择和首事件提交前的完整故障转移时长。
	TotalTimeout time.Duration
	// FailureThreshold 是普通渠道健康故障触发熔断的连续次数。
	FailureThreshold int
	// OpenDuration 是普通故障或认证失败后的熔断时长。
	OpenDuration time.Duration
	// RateLimitDuration 是渠道受到上游限流后的独立冷却时长。
	RateLimitDuration time.Duration
}

// Usage 描述用量预留在进程异常退出后的自动回收边界。
type Usage struct {
	// ReservationTTL 是未结算预留保持有效的最长时间。
	ReservationTTL time.Duration
}

// Abuse 描述登录与模型入口的固定窗口速率和在途并发上限。
type Abuse struct {
	// LoginIPLimit 是单来源地址在登录窗口内允许的请求数。
	LoginIPLimit int
	// LoginIdentityLimit 是单来源与邮箱组合在登录窗口内允许的请求数。
	LoginIdentityLimit int
	// LoginWindow 是登录速率计数窗口。
	LoginWindow time.Duration
	// ModelIPLimit 是单来源地址在模型窗口内允许的请求数。
	ModelIPLimit int
	// ModelTokenLimit 是单个有效 API 令牌在模型窗口内允许的请求数。
	ModelTokenLimit int
	// ModelWindow 是模型速率计数窗口。
	ModelWindow time.Duration
	// ModelTokenConcurrency 是单个有效 API 令牌允许的在途模型请求数。
	ModelTokenConcurrency int
	// ModelGlobalConcurrency 是当前进程允许的在途模型请求总数。
	ModelGlobalConcurrency int
}

// FromEnv 从当前进程环境变量加载并校验配置。
func FromEnv() (Config, error) {
	// 统一委托给可测试的 Load，避免出现两套解析逻辑。
	return Load(os.LookupEnv)
}

// Load 使用可注入的键查询函数解析全部配置，并一次性返回所有校验问题。
func Load(lookup LookupFunc) (Config, error) {
	// 1. 缺省查询函数表示没有任何外部覆盖值。
	if lookup == nil {
		lookup = func(string) (string, bool) { return "", false }
	}

	// issues 收集全部配置问题，避免用户逐次启动才能发现下一个错误。
	var issues []string
	// stringValue 读取普通字符串并清理首尾空白。
	stringValue := func(key, fallback string) string {
		value, ok := lookup(key)
		if !ok {
			return fallback
		}
		return strings.TrimSpace(value)
	}
	// rawValue 读取密钥和密码等必须保持原样的敏感字符串。
	rawValue := func(key, fallback string) string {
		value, ok := lookup(key)
		if !ok {
			return fallback
		}
		return value
	}
	// durationValue 解析正时长，并在失败时保留默认值以继续其他校验。
	durationValue := func(key string, fallback time.Duration) time.Duration {
		raw := stringValue(key, fallback.String())
		value, err := time.ParseDuration(raw)
		if err != nil || value <= 0 {
			issues = append(issues, fmt.Sprintf("%s must be a positive duration", key))
			return fallback
		}
		return value
	}
	// intValue 解析整数，并在失败时保留默认值以继续其他校验。
	intValue := func(key string, fallback int) int {
		raw := stringValue(key, strconv.Itoa(fallback))
		value, err := strconv.Atoi(raw)
		if err != nil {
			issues = append(issues, fmt.Sprintf("%s must be an integer", key))
			return fallback
		}
		return value
	}

	// 2. 使用集中默认值构造完整配置，显式环境变量会覆盖对应字段。
	appEnvironment := stringValue("APP_ENV", "development")
	// corsFallback 仅为本地开发前端提供 loopback 来源，生产环境默认关闭跨域访问。
	corsFallback := "http://127.0.0.1:5173"
	if appEnvironment == "production" {
		corsFallback = ""
	}
	allowedOrigins, corsErr := parseAllowedOrigins(
		stringValue("HTTP_CORS_ALLOWED_ORIGINS", corsFallback),
		appEnvironment,
	)
	if corsErr != nil {
		issues = append(issues, corsErr.Error())
	}
	credentialKeyValue := rawValue("PROVIDER_CREDENTIAL_KEY", defaultDevelopmentProviderCredentialKey)
	// credentialEncoding 拒绝非零填充位，重新编码比较同时拒绝会被解码器忽略的换行。
	credentialEncoding := base64.StdEncoding.Strict()
	credentialKey, credentialKeyErr := credentialEncoding.DecodeString(credentialKeyValue)
	// usesDefaultCredentialKey 比较真实密钥字节，防止等价编码绕过生产默认值检查。
	usesDefaultCredentialKey := bytes.Equal(
		credentialKey,
		[]byte(defaultDevelopmentProviderCredentialKeyPlaintext),
	)
	if credentialKeyErr != nil ||
		len(credentialKey) != 32 ||
		credentialEncoding.EncodeToString(credentialKey) != credentialKeyValue {
		issues = append(issues, "PROVIDER_CREDENTIAL_KEY must be standard Base64 encoding of exactly 32 bytes")
		credentialKey = nil
	}
	cfg := Config{
		App: App{
			Name:    stringValue("APP_NAME", "aster-gateway"),
			Version: stringValue("APP_VERSION", "dev"),
			Env:     appEnvironment,
		},
		HTTP: HTTP{
			Addr:              stringValue("HTTP_ADDR", "127.0.0.1:8080"),
			ReadHeaderTimeout: durationValue("HTTP_READ_HEADER_TIMEOUT", 5*time.Second),
			ReadTimeout:       durationValue("HTTP_READ_TIMEOUT", 30*time.Second),
			WriteTimeout:      durationValue("HTTP_WRITE_TIMEOUT", 30*time.Second),
			IdleTimeout:       durationValue("HTTP_IDLE_TIMEOUT", 90*time.Second),
			ShutdownTimeout:   durationValue("HTTP_SHUTDOWN_TIMEOUT", 10*time.Second),
			AllowedOrigins:    allowedOrigins,
		},
		Logging: Logging{Level: stringValue("LOG_LEVEL", "info")},
		Database: Database{
			Driver:       stringValue("DATABASE_DRIVER", "sqlite"),
			DSN:          stringValue("DATABASE_DSN", "file:aster-gateway.db"),
			MaxOpenConns: intValue("DATABASE_MAX_OPEN_CONNS", 1),
			MaxIdleConns: intValue("DATABASE_MAX_IDLE_CONNS", 1),
		},
		Auth: Auth{
			Issuer:                 stringValue("AUTH_ISSUER", "aster-gateway"),
			JWTSecret:              rawValue("AUTH_JWT_SECRET", defaultDevelopmentJWTSecret),
			AccessTokenTTL:         durationValue("AUTH_ACCESS_TOKEN_TTL", time.Hour),
			BcryptCost:             intValue("AUTH_BCRYPT_COST", 12),
			BootstrapAdminEmail:    stringValue("AUTH_BOOTSTRAP_ADMIN_EMAIL", ""),
			BootstrapAdminPassword: rawValue("AUTH_BOOTSTRAP_ADMIN_PASSWORD", ""),
		},
		Security: Security{ProviderCredentialKey: credentialKey},
		Upstream: Upstream{
			RequestTimeout:    durationValue("PROVIDER_REQUEST_TIMEOUT", 15*time.Second),
			StreamIdleTimeout: durationValue("PROVIDER_STREAM_IDLE_TIMEOUT", time.Minute),
			StreamMaxDuration: durationValue("PROVIDER_STREAM_MAX_DURATION", 10*time.Minute),
		},
		Routing: Routing{
			MaxAttempts:      intValue("ROUTING_MAX_ATTEMPTS", 2),
			TotalTimeout:     durationValue("ROUTING_TOTAL_TIMEOUT", 25*time.Second),
			FailureThreshold: intValue("ROUTING_FAILURE_THRESHOLD", 3),
			OpenDuration:     durationValue("ROUTING_OPEN_DURATION", 30*time.Second),
			RateLimitDuration: durationValue(
				"ROUTING_RATE_LIMIT_DURATION",
				10*time.Second,
			),
		},
		Usage: Usage{
			ReservationTTL: durationValue("USAGE_RESERVATION_TTL", 15*time.Minute),
		},
		Abuse: Abuse{
			LoginIPLimit:          intValue("ABUSE_LOGIN_IP_LIMIT", 30),
			LoginIdentityLimit:    intValue("ABUSE_LOGIN_IDENTITY_LIMIT", 5),
			LoginWindow:           durationValue("ABUSE_LOGIN_WINDOW", 15*time.Minute),
			ModelIPLimit:          intValue("ABUSE_MODEL_IP_LIMIT", 300),
			ModelTokenLimit:       intValue("ABUSE_MODEL_TOKEN_LIMIT", 60),
			ModelWindow:           durationValue("ABUSE_MODEL_WINDOW", time.Minute),
			ModelTokenConcurrency: intValue("ABUSE_MODEL_TOKEN_CONCURRENCY", 4),
			ModelGlobalConcurrency: intValue(
				"ABUSE_MODEL_GLOBAL_CONCURRENCY",
				100,
			),
		},
	}

	// 3. 校验应用身份和运行环境枚举。
	if cfg.App.Name == "" {
		issues = append(issues, "APP_NAME must not be empty")
	}
	if cfg.App.Version == "" {
		issues = append(issues, "APP_VERSION must not be empty")
	}
	if !oneOf(cfg.App.Env, "development", "test", "production") {
		issues = append(issues, "APP_ENV must be one of development, test, production")
	}
	// portText 接收 SplitHostPort 返回的端口文本，监听端口只允许十进制有效范围。
	_, portText, addressErr := net.SplitHostPort(cfg.HTTP.Addr)
	portNumber, portErr := strconv.Atoi(portText)
	if addressErr != nil ||
		portErr != nil ||
		portText == "" ||
		portNumber < 1 ||
		portNumber > 65535 {
		issues = append(issues, "HTTP_ADDR must be a valid host:port")
	}
	// 4. 校验日志级别、数据库驱动和连接池边界。
	if !oneOf(cfg.Logging.Level, "debug", "info", "warn", "error") {
		issues = append(issues, "LOG_LEVEL must be one of debug, info, warn, error")
	}
	if cfg.Database.Driver != "sqlite" {
		issues = append(issues, "DATABASE_DRIVER must be sqlite")
	}
	if cfg.Database.DSN == "" {
		issues = append(issues, "DATABASE_DSN must not be empty")
	}
	if cfg.Database.MaxOpenConns <= 0 {
		issues = append(issues, "DATABASE_MAX_OPEN_CONNS must be greater than zero")
	}
	if cfg.Database.MaxIdleConns < 0 || cfg.Database.MaxIdleConns > cfg.Database.MaxOpenConns {
		issues = append(issues, "DATABASE_MAX_IDLE_CONNS must be between zero and DATABASE_MAX_OPEN_CONNS")
	}
	if cfg.Upstream.RequestTimeout < time.Second || cfg.Upstream.RequestTimeout > 2*time.Minute {
		issues = append(issues, "PROVIDER_REQUEST_TIMEOUT must be between 1s and 2m")
	}
	if cfg.Upstream.StreamIdleTimeout < time.Second || cfg.Upstream.StreamIdleTimeout > 5*time.Minute {
		issues = append(issues, "PROVIDER_STREAM_IDLE_TIMEOUT must be between 1s and 5m")
	}
	if cfg.Upstream.StreamMaxDuration < time.Second || cfg.Upstream.StreamMaxDuration > 30*time.Minute {
		issues = append(issues, "PROVIDER_STREAM_MAX_DURATION must be between 1s and 30m")
	}
	if cfg.Upstream.StreamMaxDuration < cfg.Upstream.StreamIdleTimeout {
		issues = append(
			issues,
			"PROVIDER_STREAM_MAX_DURATION must not be shorter than PROVIDER_STREAM_IDLE_TIMEOUT",
		)
	}
	// 5. 校验路由尝试次数、总预算和熔断冷却边界。
	if cfg.Routing.MaxAttempts < 1 || cfg.Routing.MaxAttempts > 5 {
		issues = append(issues, "ROUTING_MAX_ATTEMPTS must be between 1 and 5")
	}
	if cfg.Routing.TotalTimeout < time.Second || cfg.Routing.TotalTimeout > 5*time.Minute {
		issues = append(issues, "ROUTING_TOTAL_TIMEOUT must be between 1s and 5m")
	}
	if cfg.Routing.TotalTimeout < cfg.Upstream.RequestTimeout {
		issues = append(
			issues,
			"ROUTING_TOTAL_TIMEOUT must not be shorter than PROVIDER_REQUEST_TIMEOUT",
		)
	}
	if cfg.Routing.FailureThreshold < 1 || cfg.Routing.FailureThreshold > 20 {
		issues = append(issues, "ROUTING_FAILURE_THRESHOLD must be between 1 and 20")
	}
	if cfg.Routing.OpenDuration < time.Second || cfg.Routing.OpenDuration > 10*time.Minute {
		issues = append(issues, "ROUTING_OPEN_DURATION must be between 1s and 10m")
	}
	if cfg.Routing.RateLimitDuration < time.Second ||
		cfg.Routing.RateLimitDuration > 10*time.Minute {
		issues = append(
			issues,
			"ROUTING_RATE_LIMIT_DURATION must be between 1s and 10m",
		)
	}
	// 6. 用量租约必须覆盖非流式总预算与最长流生命周期，避免合法请求被提前回收。
	if cfg.Usage.ReservationTTL < time.Minute || cfg.Usage.ReservationTTL > time.Hour {
		issues = append(issues, "USAGE_RESERVATION_TTL must be between 1m and 1h")
	}
	minimumUsageTTL := cfg.Routing.TotalTimeout + cfg.Upstream.StreamMaxDuration
	if cfg.Usage.ReservationTTL < minimumUsageTTL {
		issues = append(
			issues,
			"USAGE_RESERVATION_TTL must cover ROUTING_TOTAL_TIMEOUT plus PROVIDER_STREAM_MAX_DURATION",
		)
	}
	// 7. 校验入口限速窗口、计数上限和两级并发关系。
	if cfg.Abuse.LoginWindow < time.Second || cfg.Abuse.LoginWindow > 24*time.Hour {
		issues = append(issues, "ABUSE_LOGIN_WINDOW must be between 1s and 24h")
	}
	if cfg.Abuse.ModelWindow < time.Second || cfg.Abuse.ModelWindow > 24*time.Hour {
		issues = append(issues, "ABUSE_MODEL_WINDOW must be between 1s and 24h")
	}
	// rateLimits 使用固定切片顺序，保证聚合配置错误在每次启动时稳定可读。
	rateLimits := []struct {
		// key 是错误消息使用的环境变量名称。
		key string
		// value 是已经解析的对应请求上限。
		value int
	}{
		{key: "ABUSE_LOGIN_IP_LIMIT", value: cfg.Abuse.LoginIPLimit},
		{key: "ABUSE_LOGIN_IDENTITY_LIMIT", value: cfg.Abuse.LoginIdentityLimit},
		{key: "ABUSE_MODEL_IP_LIMIT", value: cfg.Abuse.ModelIPLimit},
		{key: "ABUSE_MODEL_TOKEN_LIMIT", value: cfg.Abuse.ModelTokenLimit},
	}
	for _, limit := range rateLimits {
		if limit.value < 1 || limit.value > 1000000 {
			issues = append(issues, limit.key+" must be between 1 and 1000000")
		}
	}
	if cfg.Abuse.ModelTokenConcurrency < 1 || cfg.Abuse.ModelTokenConcurrency > 10000 {
		issues = append(issues, "ABUSE_MODEL_TOKEN_CONCURRENCY must be between 1 and 10000")
	}
	if cfg.Abuse.ModelGlobalConcurrency < 1 || cfg.Abuse.ModelGlobalConcurrency > 10000 {
		issues = append(issues, "ABUSE_MODEL_GLOBAL_CONCURRENCY must be between 1 and 10000")
	}
	if cfg.Abuse.ModelTokenConcurrency > cfg.Abuse.ModelGlobalConcurrency {
		issues = append(issues, "ABUSE_MODEL_TOKEN_CONCURRENCY must not exceed ABUSE_MODEL_GLOBAL_CONCURRENCY")
	}
	// 8. 校验认证密钥、令牌有效期和密码哈希强度。
	if cfg.Auth.Issuer == "" {
		issues = append(issues, "AUTH_ISSUER must not be empty")
	}
	if len([]byte(cfg.Auth.JWTSecret)) < 32 || strings.TrimSpace(cfg.Auth.JWTSecret) == "" {
		issues = append(issues, "AUTH_JWT_SECRET must contain at least 32 bytes")
	}
	if cfg.App.Env == "production" && cfg.Auth.JWTSecret == defaultDevelopmentJWTSecret {
		issues = append(issues, "AUTH_JWT_SECRET must be explicitly configured for production")
	}
	if cfg.App.Env == "production" && usesDefaultCredentialKey {
		issues = append(issues, "PROVIDER_CREDENTIAL_KEY must be explicitly configured for production")
	}
	if cfg.Auth.BcryptCost < 10 || cfg.Auth.BcryptCost > 14 {
		issues = append(issues, "AUTH_BCRYPT_COST must be between 10 and 14")
	}
	if cfg.Auth.AccessTokenTTL < time.Second {
		issues = append(issues, "AUTH_ACCESS_TOKEN_TTL must be at least 1s")
	}
	hasBootstrapEmail := cfg.Auth.BootstrapAdminEmail != ""
	hasBootstrapPassword := cfg.Auth.BootstrapAdminPassword != ""
	// 9. 管理员引导邮箱和密码必须成对出现，并分别满足格式要求。
	if hasBootstrapEmail != hasBootstrapPassword {
		issues = append(issues, "AUTH_BOOTSTRAP_ADMIN_EMAIL and AUTH_BOOTSTRAP_ADMIN_PASSWORD must be configured together")
	}
	if hasBootstrapEmail {
		address, err := mail.ParseAddress(strings.ToLower(cfg.Auth.BootstrapAdminEmail))
		if err != nil || address.Address != strings.ToLower(cfg.Auth.BootstrapAdminEmail) {
			issues = append(issues, "AUTH_BOOTSTRAP_ADMIN_EMAIL must be a valid address")
		}
	}
	if hasBootstrapPassword {
		if utf8.RuneCountInString(cfg.Auth.BootstrapAdminPassword) < 12 {
			issues = append(issues, "AUTH_BOOTSTRAP_ADMIN_PASSWORD must contain at least 12 characters")
		}
		if len([]byte(cfg.Auth.BootstrapAdminPassword)) > 72 {
			issues = append(issues, "AUTH_BOOTSTRAP_ADMIN_PASSWORD must not exceed 72 bytes")
		}
	}
	if len(issues) > 0 {
		// 10. 任何问题都会阻止启动，并通过单个错误一次性返回。
		return Config{}, &ValidationError{Issues: issues}
	}
	// 11. 只有完全合法的配置才会交给应用启动流程。
	return cfg, nil
}

// parseAllowedOrigins 解析逗号分隔的精确来源列表并执行环境相关安全校验。
func parseAllowedOrigins(raw string, environment string) ([]string, error) {
	// 1. 空值表示关闭跨域访问，不隐式加入任何通配来源。
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	// 2. 按输入顺序保留来源，重复项和空项视为配置错误而不是静默修正。
	parts := strings.Split(raw, ",")
	origins := make([]string, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for _, part := range parts {
		origin := strings.TrimSpace(part)
		if origin == "" || origin == "*" || origin == "null" {
			return nil, errors.New("HTTP_CORS_ALLOWED_ORIGINS must contain exact non-null origins")
		}
		if _, exists := seen[origin]; exists {
			return nil, errors.New("HTTP_CORS_ALLOWED_ORIGINS must not contain duplicate origins")
		}
		if !validAllowedOrigin(origin, environment) {
			return nil, errors.New("HTTP_CORS_ALLOWED_ORIGINS must contain origin-only HTTPS URLs; development and test may use loopback HTTP")
		}
		seen[origin] = struct{}{}
		origins = append(origins, origin)
	}
	return origins, nil
}

// validAllowedOrigin 判断来源是否只有 scheme、host 和可选端口，并满足当前环境的传输要求。
func validAllowedOrigin(origin string, environment string) bool {
	// 1. 浏览器 Origin 不包含路径、认证信息、查询或片段，配置也必须保持同一规范。
	parsed, err := url.Parse(origin)
	if err != nil ||
		parsed.Opaque != "" ||
		parsed.User != nil ||
		parsed.Hostname() == "" ||
		parsed.Path != "" ||
		parsed.RawPath != "" ||
		parsed.ForceQuery ||
		parsed.RawQuery != "" ||
		parsed.Fragment != "" ||
		!validOriginPort(parsed.Port()) {
		return false
	}
	// 2. HTTPS 在所有环境允许；生产环境不接受任何明文来源。
	if parsed.Scheme == "https" {
		return true
	}
	if parsed.Scheme != "http" || environment == "production" {
		return false
	}
	// 3. 非生产环境的明文来源只允许 localhost 或字面量 loopback 地址。
	host := strings.TrimSuffix(strings.ToLower(parsed.Hostname()), ".")
	if host == "localhost" {
		return true
	}
	address := net.ParseIP(host)
	return address != nil && address.IsLoopback()
}

// validOriginPort 判断来源中的可选端口是否处于浏览器可连接的有效范围。
func validOriginPort(port string) bool {
	// 1. 缺省端口由 scheme 决定；显式端口只接受十进制有效范围。
	if port == "" {
		return true
	}
	value, err := strconv.Atoi(port)
	return err == nil && value >= 1 && value <= 65535
}

// ValidationError 表示一个或多个配置字段不合法。
type ValidationError struct {
	// Issues 按解析和校验顺序保存可定位的配置问题。
	Issues []string
}

// Error 实现 error 接口，并把全部配置问题组合为一条启动错误。
func (e *ValidationError) Error() string {
	// 使用分号分隔问题，便于终端中一次查看并修复所有配置。
	return "invalid configuration: " + strings.Join(e.Issues, "; ")
}

// oneOf 判断字符串是否精确匹配允许值集合中的任意一项。
func oneOf(value string, allowed ...string) bool {
	// 顺序遍历短枚举集合，比额外构造 map 更直接。
	for _, candidate := range allowed {
		if value == candidate {
			return true
		}
	}
	return false
}
