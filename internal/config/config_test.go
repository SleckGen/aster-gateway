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
	if len(cfg.HTTP.AllowedOrigins) != 1 || cfg.HTTP.AllowedOrigins[0] != "http://127.0.0.1:5173" {
		t.Fatalf("unexpected development CORS origins: %#v", cfg.HTTP.AllowedOrigins)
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
	if cfg.Upstream.RequestTimeout != 15*time.Second ||
		cfg.Upstream.StreamIdleTimeout != time.Minute ||
		cfg.Upstream.StreamMaxDuration != 10*time.Minute {
		t.Fatalf("unexpected upstream config: %+v", cfg.Upstream)
	}
	if cfg.Routing.MaxAttempts != 2 ||
		cfg.Routing.TotalTimeout != 25*time.Second ||
		cfg.Routing.FailureThreshold != 3 ||
		cfg.Routing.OpenDuration != 30*time.Second ||
		cfg.Routing.RateLimitDuration != 10*time.Second {
		t.Fatalf("unexpected routing config: %+v", cfg.Routing)
	}
	if cfg.Abuse.LoginIPLimit != 30 || cfg.Abuse.LoginIdentityLimit != 5 ||
		cfg.Abuse.LoginWindow != 15*time.Minute || cfg.Abuse.ModelIPLimit != 300 ||
		cfg.Abuse.ModelTokenLimit != 60 || cfg.Abuse.ModelWindow != time.Minute ||
		cfg.Abuse.ModelTokenConcurrency != 4 || cfg.Abuse.ModelGlobalConcurrency != 100 {
		t.Fatalf("unexpected abuse config: %+v", cfg.Abuse)
	}
}

// TestLoadOverrides 验证显式环境值会覆盖对应默认配置。
func TestLoadOverrides(t *testing.T) {
	// Arrange：构造生产环境所需的合法覆盖集合。
	values := map[string]string{
		"APP_ENV":                        "production",
		"AUTH_JWT_SECRET":                "production-secret-with-at-least-32-bytes",
		"PROVIDER_CREDENTIAL_KEY":        "YWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4eXowMTIzNDU=",
		"PROVIDER_REQUEST_TIMEOUT":       "45s",
		"PROVIDER_STREAM_IDLE_TIMEOUT":   "90s",
		"PROVIDER_STREAM_MAX_DURATION":   "15m",
		"ROUTING_MAX_ATTEMPTS":           "4",
		"ROUTING_TOTAL_TIMEOUT":          "75s",
		"ROUTING_FAILURE_THRESHOLD":      "7",
		"ROUTING_OPEN_DURATION":          "2m",
		"ROUTING_RATE_LIMIT_DURATION":    "45s",
		"USAGE_RESERVATION_TTL":          "17m",
		"ABUSE_LOGIN_IP_LIMIT":           "40",
		"ABUSE_LOGIN_IDENTITY_LIMIT":     "6",
		"ABUSE_LOGIN_WINDOW":             "20m",
		"ABUSE_MODEL_IP_LIMIT":           "400",
		"ABUSE_MODEL_TOKEN_LIMIT":        "80",
		"ABUSE_MODEL_WINDOW":             "2m",
		"ABUSE_MODEL_TOKEN_CONCURRENCY":  "8",
		"ABUSE_MODEL_GLOBAL_CONCURRENCY": "120",
		"HTTP_ADDR":                      "0.0.0.0:9000",
		"HTTP_SHUTDOWN_TIMEOUT":          "15s",
		"HTTP_CORS_ALLOWED_ORIGINS":      "https://console.example.com,https://ops.example.com:8443",
		"LOG_LEVEL":                      "debug",
		"DATABASE_DSN":                   "file:data/gateway.db",
		"DATABASE_MAX_OPEN_CONNS":        "4",
		"DATABASE_MAX_IDLE_CONNS":        "2",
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
	if len(cfg.HTTP.AllowedOrigins) != 2 || cfg.HTTP.AllowedOrigins[1] != "https://ops.example.com:8443" {
		t.Fatalf("CORS origins not applied: %#v", cfg.HTTP.AllowedOrigins)
	}
	if cfg.Database.MaxOpenConns != 4 || cfg.Database.MaxIdleConns != 2 {
		t.Fatalf("database overrides not applied: %+v", cfg.Database)
	}
	if string(cfg.Security.ProviderCredentialKey) != "abcdefghijklmnopqrstuvwxyz012345" {
		t.Fatal("provider credential key was not decoded")
	}
	if cfg.Upstream.RequestTimeout != 45*time.Second ||
		cfg.Upstream.StreamIdleTimeout != 90*time.Second ||
		cfg.Upstream.StreamMaxDuration != 15*time.Minute {
		t.Fatalf("upstream override not applied: %+v", cfg.Upstream)
	}
	if cfg.Routing.MaxAttempts != 4 ||
		cfg.Routing.TotalTimeout != 75*time.Second ||
		cfg.Routing.FailureThreshold != 7 ||
		cfg.Routing.OpenDuration != 2*time.Minute ||
		cfg.Routing.RateLimitDuration != 45*time.Second {
		t.Fatalf("routing override not applied: %+v", cfg.Routing)
	}
	if cfg.Abuse.LoginIPLimit != 40 || cfg.Abuse.LoginIdentityLimit != 6 ||
		cfg.Abuse.LoginWindow != 20*time.Minute || cfg.Abuse.ModelIPLimit != 400 ||
		cfg.Abuse.ModelTokenLimit != 80 || cfg.Abuse.ModelWindow != 2*time.Minute ||
		cfg.Abuse.ModelTokenConcurrency != 8 || cfg.Abuse.ModelGlobalConcurrency != 120 {
		t.Fatalf("abuse override not applied: %+v", cfg.Abuse)
	}
}

// TestLoadUsesClosedCORSDefaultInProduction 验证生产环境未配置来源时默认禁止跨域访问。
func TestLoadUsesClosedCORSDefaultInProduction(t *testing.T) {
	// Arrange：补齐生产环境要求的两类显式密钥。
	values := map[string]string{
		"APP_ENV":                 "production",
		"AUTH_JWT_SECRET":         "production-secret-with-at-least-32-bytes",
		"PROVIDER_CREDENTIAL_KEY": "YWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4eXowMTIzNDU=",
	}

	// Act：不提供任何 CORS 来源加载配置。
	cfg, err := Load(func(key string) (string, bool) {
		value, exists := values[key]
		return value, exists
	})

	// Assert：生产配置合法且来源集合为空。
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if len(cfg.HTTP.AllowedOrigins) != 0 {
		t.Fatalf("production CORS origins = %#v", cfg.HTTP.AllowedOrigins)
	}
}

// TestLoadRejectsUnsafeCORSOrigins 验证通配、歧义结构和生产明文来源在启动前被拒绝。
func TestLoadRejectsUnsafeCORSOrigins(t *testing.T) {
	// tests 描述环境与单个不安全来源组合。
	tests := []struct {
		// name 是配置拒绝场景。
		name string
		// environment 是待加载运行环境。
		environment string
		// origins 是待校验逗号分隔来源。
		origins string
	}{
		{name: "wildcard", environment: "development", origins: "*"},
		{name: "null", environment: "development", origins: "null"},
		{name: "path", environment: "development", origins: "https://console.example.com/app"},
		{name: "userinfo", environment: "development", origins: "https://user@console.example.com"},
		{name: "invalid port", environment: "development", origins: "https://console.example.com:70000"},
		{name: "duplicate", environment: "development", origins: "https://console.example.com,https://console.example.com"},
		{name: "remote development HTTP", environment: "development", origins: "http://console.example.com"},
		{name: "production HTTP", environment: "production", origins: "http://127.0.0.1:5173"},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			// Arrange：生产子测试补齐必需密钥，避免结果依赖默认密钥错误。
			values := map[string]string{
				"APP_ENV":                   testCase.environment,
				"HTTP_CORS_ALLOWED_ORIGINS": testCase.origins,
				"AUTH_JWT_SECRET":           "production-secret-with-at-least-32-bytes",
				"PROVIDER_CREDENTIAL_KEY":   "YWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4eXowMTIzNDU=",
			}

			// Act：加载包含不安全来源的配置。
			_, err := Load(func(key string) (string, bool) {
				value, exists := values[key]
				return value, exists
			})

			// Assert：聚合错误明确指向 CORS 配置键。
			if err == nil || !strings.Contains(err.Error(), "HTTP_CORS_ALLOWED_ORIGINS") {
				t.Fatalf("Load() error = %v", err)
			}
		})
	}
}

// TestLoadRejectsInvalidAbuseControls 验证窗口、计数和并发层级在启动前被拒绝。
func TestLoadRejectsInvalidAbuseControls(t *testing.T) {
	// Arrange：同时提供多个错误值，确认聚合校验不会只返回首项。
	values := map[string]string{
		"ABUSE_LOGIN_IP_LIMIT":           "0",
		"ABUSE_MODEL_WINDOW":             "25h",
		"ABUSE_MODEL_TOKEN_CONCURRENCY":  "9",
		"ABUSE_MODEL_GLOBAL_CONCURRENCY": "8",
	}
	_, err := Load(func(key string) (string, bool) {
		value, ok := values[key]
		return value, ok
	})
	if err == nil ||
		!strings.Contains(err.Error(), "ABUSE_LOGIN_IP_LIMIT") ||
		!strings.Contains(err.Error(), "ABUSE_MODEL_WINDOW") ||
		!strings.Contains(err.Error(), "must not exceed") {
		t.Fatalf("Load() error = %v", err)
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

// TestLoadRejectsEquivalentProductionCredentialKey 验证默认主密钥不能通过等价 Base64 文本绕过生产检查。
func TestLoadRejectsEquivalentProductionCredentialKey(t *testing.T) {
	// Arrange：在公开开发默认编码中插入会被普通 Base64 解码器忽略的换行。
	equivalentDefault := defaultDevelopmentProviderCredentialKey[:20] + "\n" + defaultDevelopmentProviderCredentialKey[20:]
	// Act：提供合法 JWT 密钥，隔离验证上游凭据主密钥错误。
	_, err := Load(func(key string) (string, bool) {
		switch key {
		case "APP_ENV":
			return "production", true
		case "AUTH_JWT_SECRET":
			return "production-secret-with-at-least-32-bytes", true
		case "PROVIDER_CREDENTIAL_KEY":
			return equivalentDefault, true
		default:
			return "", false
		}
	})
	// Assert：非规范文本和解码后默认值都必须阻止生产启动。
	if err == nil ||
		!strings.Contains(err.Error(), "standard Base64") ||
		!strings.Contains(err.Error(), "explicitly configured for production") {
		t.Fatalf("Load() error = %v, want canonical and production key errors", err)
	}
}

// TestLoadRejectsInvalidProviderCredentialKey 验证凭据主密钥必须是 32 字节标准 Base64。
func TestLoadRejectsInvalidProviderCredentialKey(t *testing.T) {
	// Arrange：准备非法编码、错误长度和非零填充位三种主密钥。
	for _, value := range []string{"not-base64", "c2hvcnQ=", defaultDevelopmentProviderCredentialKey[:42] + "Z="} {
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

// TestLoadRejectsInvalidHTTPPort 验证监听端口必须为 1 到 65535 的十进制整数。
func TestLoadRejectsInvalidHTTPPort(t *testing.T) {
	// Arrange：列出结构可解析但无法作为服务监听端口的边界值。
	for _, value := range []string{"127.0.0.1:0", "127.0.0.1:70000", "127.0.0.1:http"} {
		// Act：加载单一地址覆盖值。
		_, err := Load(func(key string) (string, bool) {
			if key == "HTTP_ADDR" {
				return value, true
			}
			return "", false
		})
		// Assert：错误必须在服务创建前定位到 HTTP_ADDR。
		if err == nil || !strings.Contains(err.Error(), "HTTP_ADDR") {
			t.Fatalf("Load(%q) error = %v", value, err)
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

// TestLoadValidatesProviderStreamTimeouts 验证流式空闲和最大时长边界。
func TestLoadValidatesProviderStreamTimeouts(t *testing.T) {
	// tests 描述配置键、错误值和必须出现的公开定位字段。
	tests := []struct {
		// name 是子测试名称。
		name string
		// values 是本次加载使用的环境覆盖。
		values map[string]string
		// expected 是期望错误包含的配置键。
		expected string
	}{
		{
			name:     "idle parse",
			values:   map[string]string{"PROVIDER_STREAM_IDLE_TIMEOUT": "later"},
			expected: "PROVIDER_STREAM_IDLE_TIMEOUT",
		},
		{
			name:     "idle too short",
			values:   map[string]string{"PROVIDER_STREAM_IDLE_TIMEOUT": "500ms"},
			expected: "PROVIDER_STREAM_IDLE_TIMEOUT",
		},
		{
			name:     "idle too long",
			values:   map[string]string{"PROVIDER_STREAM_IDLE_TIMEOUT": "6m"},
			expected: "PROVIDER_STREAM_IDLE_TIMEOUT",
		},
		{
			name:     "maximum parse",
			values:   map[string]string{"PROVIDER_STREAM_MAX_DURATION": "later"},
			expected: "PROVIDER_STREAM_MAX_DURATION",
		},
		{
			name:     "maximum too long",
			values:   map[string]string{"PROVIDER_STREAM_MAX_DURATION": "31m"},
			expected: "PROVIDER_STREAM_MAX_DURATION",
		},
		{
			name: "maximum shorter than idle",
			values: map[string]string{
				"PROVIDER_STREAM_IDLE_TIMEOUT": "2m",
				"PROVIDER_STREAM_MAX_DURATION": "90s",
			},
			expected: "must not be shorter",
		},
	}

	// 逐项加载错误配置并验证启动前聚合校验。
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := Load(func(key string) (string, bool) {
				value, ok := test.values[key]
				return value, ok
			})
			if err == nil || !strings.Contains(err.Error(), test.expected) {
				t.Fatalf("Load() error = %v, want %s", err, test.expected)
			}
		})
	}
}

// TestLoadValidatesRoutingConfiguration 验证尝试次数、总预算和熔断参数边界。
func TestLoadValidatesRoutingConfiguration(t *testing.T) {
	// tests 描述单个或成组覆盖值以及必须出现的公开定位字段。
	tests := []struct {
		// name 是子测试名称。
		name string
		// values 是本次加载使用的环境覆盖。
		values map[string]string
		// expected 是期望错误包含的配置键或关系说明。
		expected string
	}{
		{
			name:     "attempts parse",
			values:   map[string]string{"ROUTING_MAX_ATTEMPTS": "many"},
			expected: "ROUTING_MAX_ATTEMPTS",
		},
		{
			name:     "attempts too small",
			values:   map[string]string{"ROUTING_MAX_ATTEMPTS": "0"},
			expected: "ROUTING_MAX_ATTEMPTS",
		},
		{
			name:     "attempts too large",
			values:   map[string]string{"ROUTING_MAX_ATTEMPTS": "6"},
			expected: "ROUTING_MAX_ATTEMPTS",
		},
		{
			name:     "total parse",
			values:   map[string]string{"ROUTING_TOTAL_TIMEOUT": "later"},
			expected: "ROUTING_TOTAL_TIMEOUT",
		},
		{
			name:     "total too short",
			values:   map[string]string{"ROUTING_TOTAL_TIMEOUT": "500ms"},
			expected: "ROUTING_TOTAL_TIMEOUT",
		},
		{
			name:     "total too long",
			values:   map[string]string{"ROUTING_TOTAL_TIMEOUT": "6m"},
			expected: "ROUTING_TOTAL_TIMEOUT",
		},
		{
			name: "total shorter than attempt",
			values: map[string]string{
				"PROVIDER_REQUEST_TIMEOUT": "30s",
				"ROUTING_TOTAL_TIMEOUT":    "20s",
			},
			expected: "must not be shorter than PROVIDER_REQUEST_TIMEOUT",
		},
		{
			name:     "failure threshold parse",
			values:   map[string]string{"ROUTING_FAILURE_THRESHOLD": "many"},
			expected: "ROUTING_FAILURE_THRESHOLD",
		},
		{
			name:     "failure threshold too small",
			values:   map[string]string{"ROUTING_FAILURE_THRESHOLD": "0"},
			expected: "ROUTING_FAILURE_THRESHOLD",
		},
		{
			name:     "failure threshold too large",
			values:   map[string]string{"ROUTING_FAILURE_THRESHOLD": "21"},
			expected: "ROUTING_FAILURE_THRESHOLD",
		},
		{
			name:     "open duration parse",
			values:   map[string]string{"ROUTING_OPEN_DURATION": "later"},
			expected: "ROUTING_OPEN_DURATION",
		},
		{
			name:     "open duration too short",
			values:   map[string]string{"ROUTING_OPEN_DURATION": "500ms"},
			expected: "ROUTING_OPEN_DURATION",
		},
		{
			name:     "open duration too long",
			values:   map[string]string{"ROUTING_OPEN_DURATION": "11m"},
			expected: "ROUTING_OPEN_DURATION",
		},
		{
			name:     "rate limit duration parse",
			values:   map[string]string{"ROUTING_RATE_LIMIT_DURATION": "later"},
			expected: "ROUTING_RATE_LIMIT_DURATION",
		},
		{
			name:     "rate limit duration too short",
			values:   map[string]string{"ROUTING_RATE_LIMIT_DURATION": "500ms"},
			expected: "ROUTING_RATE_LIMIT_DURATION",
		},
		{
			name:     "rate limit duration too long",
			values:   map[string]string{"ROUTING_RATE_LIMIT_DURATION": "11m"},
			expected: "ROUTING_RATE_LIMIT_DURATION",
		},
	}

	// 逐项加载错误配置，确保服务启动前返回稳定聚合错误。
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := Load(func(key string) (string, bool) {
				value, ok := test.values[key]
				return value, ok
			})
			if err == nil || !strings.Contains(err.Error(), test.expected) {
				t.Fatalf("Load() error = %v, want %s", err, test.expected)
			}
		})
	}
}

// TestLoadValidatesUsageReservationTTL 验证用量租约范围和生命周期覆盖关系。
func TestLoadValidatesUsageReservationTTL(t *testing.T) {
	// tests 覆盖解析失败、绝对边界和短于路由加最长流三类错误。
	tests := []struct {
		// name 是子测试名称。
		name string
		// values 是本次加载使用的环境覆盖。
		values map[string]string
		// expected 是错误中必须出现的稳定定位内容。
		expected string
	}{
		{name: "parse", values: map[string]string{"USAGE_RESERVATION_TTL": "later"}, expected: "USAGE_RESERVATION_TTL"},
		{name: "too short", values: map[string]string{"USAGE_RESERVATION_TTL": "30s"}, expected: "between 1m and 1h"},
		{name: "too long", values: map[string]string{"USAGE_RESERVATION_TTL": "61m"}, expected: "between 1m and 1h"},
		{
			name: "does not cover request",
			values: map[string]string{
				"PROVIDER_STREAM_MAX_DURATION": "12m",
				"ROUTING_TOTAL_TIMEOUT":        "1m",
				"USAGE_RESERVATION_TTL":        "12m",
			},
			expected: "must cover ROUTING_TOTAL_TIMEOUT plus PROVIDER_STREAM_MAX_DURATION",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := Load(func(key string) (string, bool) {
				value, ok := test.values[key]
				return value, ok
			})
			if err == nil || !strings.Contains(err.Error(), test.expected) {
				t.Fatalf("Load() error = %v, want %s", err, test.expected)
			}
		})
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
