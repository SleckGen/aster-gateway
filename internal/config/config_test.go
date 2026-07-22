package config

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestLoadDefaults(t *testing.T) {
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
}

func TestLoadOverrides(t *testing.T) {
	values := map[string]string{
		"APP_ENV":                 "production",
		"HTTP_ADDR":               "0.0.0.0:9000",
		"HTTP_SHUTDOWN_TIMEOUT":   "15s",
		"LOG_LEVEL":               "debug",
		"DATABASE_DSN":            "file:data/gateway.db",
		"DATABASE_MAX_OPEN_CONNS": "4",
		"DATABASE_MAX_IDLE_CONNS": "2",
	}
	cfg, err := Load(func(key string) (string, bool) {
		value, ok := values[key]
		return value, ok
	})
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.App.Env != "production" || cfg.HTTP.Addr != "0.0.0.0:9000" || cfg.Logging.Level != "debug" {
		t.Fatalf("overrides not applied: %+v", cfg)
	}
	if cfg.Database.MaxOpenConns != 4 || cfg.Database.MaxIdleConns != 2 {
		t.Fatalf("database overrides not applied: %+v", cfg.Database)
	}
}

func TestLoadAggregatesValidationErrors(t *testing.T) {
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
	_, err := Load(func(key string) (string, bool) {
		value, ok := values[key]
		return value, ok
	})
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
