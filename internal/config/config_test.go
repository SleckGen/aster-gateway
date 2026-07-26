package config

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// TestLoadDefaults 验证没有环境覆盖时会生成完整且合法的默认配置。
func TestLoadDefaults(t *testing.T) {
	// Act：使用空查询源加载配置。
	cfg, err := Load(nil)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.App.Name != "aster-gateway" || cfg.App.Env != "development" {
		t.Fatalf("unexpected app config: %+v", cfg.App)
	}
	if cfg.HTTP.Addr != "127.0.0.1:8080" || cfg.HTTP.ShutdownTimeout != 10*time.Second {
		t.Fatalf("unexpected HTTP config: %+v", cfg.HTTP)
	}
	if cfg.Database.Driver != "sqlite" || cfg.Database.MaxOpenConns != 1 {
		t.Fatalf("unexpected database config: %+v", cfg.Database)
	}
	if cfg.Auth.Issuer != "aster-gateway" || cfg.Auth.AccessTokenTTL != time.Hour || cfg.Auth.BcryptCost != 12 {
		t.Fatalf("unexpected auth config: %+v", cfg.Auth)
	}
	if len(cfg.Security.ProviderCredentialKey) != 32 {
		t.Fatalf("unexpected provider credential key length: %d", len(cfg.Security.ProviderCredentialKey))
	}
	if cfg.Upstream.RequestTimeout != 15*time.Second {
		t.Fatalf("unexpected upstream config: %+v", cfg.Upstream)
	}
}

// TestLoadOverrides 验证显式环境值会覆盖对应默认配置。
func TestLoadOverrides(t *testing.T) {
	// Arrange：构造生产环境所需的合法覆盖集合。
	values := map[string]string{
		"APP_ENV":                  "production",
		"AUTH_JWT_SECRET":          "production-secret-with-at-least-32-bytes",
		"PROVIDER_CREDENTIAL_KEY":  "YWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4eXowMTIzNDU=",
		"PROVIDER_REQUEST_TIMEOUT": "45s",
		"HTTP_ADDR":                "0.0.0.0:9000",
		"HTTP_SHUTDOWN_TIMEOUT":    "15s",
		"LOG_LEVEL":                "debug",
		"DATABASE_DSN":             "file:data/gateway.db",
		"DATABASE_MAX_OPEN_CONNS":  "4",
		"DATABASE_MAX_IDLE_CONNS":  "2",
	}
	// Act：通过可注入查询函数加载覆盖值。
	cfg, err := Load(func(key string) (string, bool) {
		value, ok := values[key]
		return value, ok
	})
	// Assert：普通配置和连接池配置均使用覆盖值。
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.App.Env != "production" || cfg.HTTP.Addr != "0.0.0.0:9000" || cfg.Logging.Level != "debug" {
		t.Fatalf("overrides not applied: %+v", cfg)
	}
	if cfg.Database.MaxOpenConns != 4 || cfg.Database.MaxIdleConns != 2 {
		t.Fatalf("database overrides not applied: %+v", cfg.Database)
	}
	if string(cfg.Security.ProviderCredentialKey) != "abcdefghijklmnopqrstuvwxyz012345" {
		t.Fatal("provider credential key was not decoded")
	}
	if cfg.Upstream.RequestTimeout != 45*time.Second {
		t.Fatalf("upstream override not applied: %+v", cfg.Upstream)
	}
}

// TestLoadRequiresProductionJWTSecret 验证生产环境禁止使用开发默认 JWT 密钥。
func TestLoadRequiresProductionJWTSecret(t *testing.T) {
	// Act：仅把运行环境切换为 production，不提供显式密钥。
	_, err := Load(func(key string) (string, bool) {
		if key == "APP_ENV" {
			return "production", true
		}
		return "", false
	})
	// Assert：聚合错误必须包含 JWT 密钥字段。
	if err == nil ||
		!strings.Contains(err.Error(), "AUTH_JWT_SECRET") ||
		!strings.Contains(err.Error(), "PROVIDER_CREDENTIAL_KEY") {
		t.Fatalf("Load() error = %v, want production secret errors", err)
	}
}

// TestLoadRejectsInvalidProviderCredentialKey 验证凭据主密钥必须是 32 字节标准 Base64。
func TestLoadRejectsInvalidProviderCredentialKey(t *testing.T) {
	// Arrange：准备非法编码和错误长度两种主密钥。
	for _, value := range []string{"not-base64", "c2hvcnQ="} {
		// Act：加载包含错误主密钥的配置。
		_, err := Load(func(key string) (string, bool) {
			if key == "PROVIDER_CREDENTIAL_KEY" {
				return value, true
			}
			return "", false
		})
		// Assert：错误只说明配置约束。
		if err == nil || !strings.Contains(err.Error(), "PROVIDER_CREDENTIAL_KEY") {
			t.Fatalf("Load() error = %v", err)
		}
	}
}

// TestLoadValidatesProviderRequestTimeout 验证上游请求时限边界。
func TestLoadValidatesProviderRequestTimeout(t *testing.T) {
	// Arrange：准备无法解析、过短和过长三类配置。
	for _, value := range []string{"later", "500ms", "3m"} {
		// Act：加载单一错误覆盖值。
		_, err := Load(func(key string) (string, bool) {
			if key == "PROVIDER_REQUEST_TIMEOUT" {
				return value, true
			}
			return "", false
		})
		// Assert：聚合错误必须标识对应配置键。
		if err == nil || !strings.Contains(err.Error(), "PROVIDER_REQUEST_TIMEOUT") {
			t.Fatalf("Load(%q) error = %v", value, err)
		}
	}
}

// TestLoadValidatesBootstrapPair 验证管理员引导邮箱和密码必须成对配置。
func TestLoadValidatesBootstrapPair(t *testing.T) {
	// Act：只提供管理员邮箱。
	_, err := Load(func(key string) (string, bool) {
		if key == "AUTH_BOOTSTRAP_ADMIN_EMAIL" {
			return "admin@example.com", true
		}
		return "", false
	})
	// Assert：配置加载必须失败并说明成对约束。
	if err == nil || !strings.Contains(err.Error(), "configured together") {
		t.Fatalf("Load() error = %v, want bootstrap pair error", err)
	}
}

// TestLoadPreservesSecretWhitespace 验证密钥和密码不会被普通字符串清理逻辑修改。
func TestLoadPreservesSecretWhitespace(t *testing.T) {
	// Arrange：准备首尾包含空格的密钥和密码。
	secret := "  0123456789abcdef0123456789abcdef  "
	password := " password-with-spaces "
	// Act：加载敏感配置。
	cfg, err := Load(func(key string) (string, bool) {
		switch key {
		case "AUTH_JWT_SECRET":
			return secret, true
		case "AUTH_BOOTSTRAP_ADMIN_EMAIL":
			return "admin@example.com", true
		case "AUTH_BOOTSTRAP_ADMIN_PASSWORD":
			return password, true
		default:
			return "", false
		}
	})
	// Assert：原始敏感字符串必须逐字节保留。
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Auth.JWTSecret != secret || cfg.Auth.BootstrapAdminPassword != password {
		t.Fatal("secret configuration was modified")
	}
}

// TestLoadAggregatesValidationErrors 验证一次加载会返回全部配置问题。
func TestLoadAggregatesValidationErrors(t *testing.T) {
	// Arrange：同时构造多个不同配置分组的错误值。
	values := map[string]string{
		"APP_NAME":                "",
		"APP_ENV":                 "staging",
		"HTTP_ADDR":               "invalid",
		"HTTP_READ_TIMEOUT":       "later",
		"LOG_LEVEL":               "trace",
		"DATABASE_DRIVER":         "postgres",
		"DATABASE_MAX_OPEN_CONNS": "0",
		"DATABASE_MAX_IDLE_CONNS": "2",
	}
	// Act：尝试加载无效配置。
	_, err := Load(func(key string) (string, bool) {
		value, ok := values[key]
		return value, ok
	})
	// Assert：错误类型正确，并包含每个无效字段名。
	var validationErr *ValidationError
	if !errors.As(err, &validationErr) {
		t.Fatalf("Load() error = %v, want ValidationError", err)
	}
	for _, expected := range []string{"APP_NAME", "APP_ENV", "HTTP_ADDR", "HTTP_READ_TIMEOUT", "LOG_LEVEL", "DATABASE_DRIVER", "DATABASE_MAX_OPEN_CONNS", "DATABASE_MAX_IDLE_CONNS"} {
		if !strings.Contains(err.Error(), expected) {
			t.Errorf("error %q does not contain %s", err, expected)
		}
	}
}

// Assert：逐组检查关键默认值。
