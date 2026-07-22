package main

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"aster-gateway/internal/config"
)

func TestRunRejectsPersistenceInitializationFailure(t *testing.T) {
	cfg, err := config.Load(nil)
	if err != nil {
		t.Fatalf("config.Load() error = %v", err)
	}
	cfg.Database.Driver = "missing"
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	err = run(context.Background(), cfg, logger)
	if err == nil || !strings.Contains(err.Error(), "initialize persistence") {
		t.Fatalf("run() error = %v", err)
	}
}
