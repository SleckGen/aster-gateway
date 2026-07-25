package main

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"aster-gateway/internal/config"
)

// TestRunRejectsPersistenceInitializationFailure 验证数据库初始化失败会阻止服务启动。
func TestRunRejectsPersistenceInitializationFailure(t *testing.T) {
	// Arrange：加载默认配置并替换为不存在的数据库驱动。
	cfg, err := config.Load(nil)
	if err != nil {
		t.Fatalf("config.Load() error = %v", err)
	}
	cfg.Database.Driver = "missing"
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	// Act：运行服务组装流程。
	err = run(context.Background(), cfg, logger)
	// Assert：错误必须保留持久化初始化阶段上下文。
	if err == nil || !strings.Contains(err.Error(), "initialize persistence") {
		t.Fatalf("run() error = %v", err)
	}
}
