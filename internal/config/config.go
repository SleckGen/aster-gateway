package config

import (
	"fmt"
	"net"
	"net/mail"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const defaultDevelopmentJWTSecret = "aster-gateway-development-secret-change-me"

// LookupFunc returns the value associated with a configuration key.
type LookupFunc func(string) (string, bool)

// Config contains all runtime configuration used by the application.
type Config struct {
	App      App
	HTTP     HTTP
	Logging  Logging
	Database Database
	Auth     Auth
}

type App struct {
	Name    string
	Version string
	Env     string
}

type HTTP struct {
	Addr              string
	ReadHeaderTimeout time.Duration
	ReadTimeout       time.Duration
	WriteTimeout      time.Duration
	IdleTimeout       time.Duration
	ShutdownTimeout   time.Duration
}

type Logging struct {
	Level string
}

type Database struct {
	Driver       string
	DSN          string
	MaxOpenConns int
	MaxIdleConns int
}

type Auth struct {
	Issuer                 string
	JWTSecret              string
	AccessTokenTTL         time.Duration
	BcryptCost             int
	BootstrapAdminEmail    string
	BootstrapAdminPassword string
}

// FromEnv loads configuration from the process environment.
func FromEnv() (Config, error) {
	return Load(os.LookupEnv)
}

// Load parses and validates configuration with an injectable lookup function.
func Load(lookup LookupFunc) (Config, error) {
	if lookup == nil {
		lookup = func(string) (string, bool) { return "", false }
	}

	var issues []string
	stringValue := func(key, fallback string) string {
		value, ok := lookup(key)
		if !ok {
			return fallback
		}
		return strings.TrimSpace(value)
	}
	rawValue := func(key, fallback string) string {
		value, ok := lookup(key)
		if !ok {
			return fallback
		}
		return value
	}
	durationValue := func(key string, fallback time.Duration) time.Duration {
		raw := stringValue(key, fallback.String())
		value, err := time.ParseDuration(raw)
		if err != nil || value <= 0 {
			issues = append(issues, fmt.Sprintf("%s must be a positive duration", key))
			return fallback
		}
		return value
	}
	intValue := func(key string, fallback int) int {
		raw := stringValue(key, strconv.Itoa(fallback))
		value, err := strconv.Atoi(raw)
		if err != nil {
			issues = append(issues, fmt.Sprintf("%s must be an integer", key))
			return fallback
		}
		return value
	}

	cfg := Config{
		App: App{
			Name:    stringValue("APP_NAME", "aster-gateway"),
			Version: stringValue("APP_VERSION", "dev"),
			Env:     stringValue("APP_ENV", "development"),
		},
		HTTP: HTTP{
			Addr:              stringValue("HTTP_ADDR", "127.0.0.1:8080"),
			ReadHeaderTimeout: durationValue("HTTP_READ_HEADER_TIMEOUT", 5*time.Second),
			ReadTimeout:       durationValue("HTTP_READ_TIMEOUT", 30*time.Second),
			WriteTimeout:      durationValue("HTTP_WRITE_TIMEOUT", 30*time.Second),
			IdleTimeout:       durationValue("HTTP_IDLE_TIMEOUT", 90*time.Second),
			ShutdownTimeout:   durationValue("HTTP_SHUTDOWN_TIMEOUT", 10*time.Second),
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
	}

	if cfg.App.Name == "" {
		issues = append(issues, "APP_NAME must not be empty")
	}
	if cfg.App.Version == "" {
		issues = append(issues, "APP_VERSION must not be empty")
	}
	if !oneOf(cfg.App.Env, "development", "test", "production") {
		issues = append(issues, "APP_ENV must be one of development, test, production")
	}
	if _, _, err := net.SplitHostPort(cfg.HTTP.Addr); err != nil {
		issues = append(issues, "HTTP_ADDR must be a valid host:port")
	}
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
	if cfg.Auth.Issuer == "" {
		issues = append(issues, "AUTH_ISSUER must not be empty")
	}
	if len([]byte(cfg.Auth.JWTSecret)) < 32 || strings.TrimSpace(cfg.Auth.JWTSecret) == "" {
		issues = append(issues, "AUTH_JWT_SECRET must contain at least 32 bytes")
	}
	if cfg.App.Env == "production" && cfg.Auth.JWTSecret == defaultDevelopmentJWTSecret {
		issues = append(issues, "AUTH_JWT_SECRET must be explicitly configured for production")
	}
	if cfg.Auth.BcryptCost < 10 || cfg.Auth.BcryptCost > 14 {
		issues = append(issues, "AUTH_BCRYPT_COST must be between 10 and 14")
	}
	if cfg.Auth.AccessTokenTTL < time.Second {
		issues = append(issues, "AUTH_ACCESS_TOKEN_TTL must be at least 1s")
	}
	hasBootstrapEmail := cfg.Auth.BootstrapAdminEmail != ""
	hasBootstrapPassword := cfg.Auth.BootstrapAdminPassword != ""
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
		return Config{}, &ValidationError{Issues: issues}
	}
	return cfg, nil
}

type ValidationError struct {
	Issues []string
}

func (e *ValidationError) Error() string {
	return "invalid configuration: " + strings.Join(e.Issues, "; ")
}

func oneOf(value string, allowed ...string) bool {
	for _, candidate := range allowed {
		if value == candidate {
			return true
		}
	}
	return false
}
