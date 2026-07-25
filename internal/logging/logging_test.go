package logging

import (
	"bytes"
	"encoding/json"
	"testing"
)

// TestNewWritesStructuredJSONAndFiltersLevels 验证 JSON 字段和最低级别过滤。
func TestNewWritesStructuredJSONAndFiltersLevels(t *testing.T) {
	// Arrange：使用内存缓冲区创建 info 级别日志器。
	var output bytes.Buffer
	logger, err := New(&output, "info")
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	// Act：分别写入应被过滤和应被保留的日志。
	logger.Debug("hidden")
	logger.Info("started", "service", "aster-gateway")

	// Assert：输出是一条包含预期字段的 JSON 日志。
	var record map[string]any
	if err := json.Unmarshal(output.Bytes(), &record); err != nil {
		t.Fatalf("decode log: %v", err)
	}
	if record["level"] != "INFO" || record["msg"] != "started" || record["service"] != "aster-gateway" {
		t.Fatalf("unexpected log record: %#v", record)
	}
}

// TestNewRejectsUnknownLevel 验证不支持的日志级别会在启动阶段失败。
func TestNewRejectsUnknownLevel(t *testing.T) {
	// Act / Assert：trace 不属于允许枚举，构造器必须返回错误。
	if _, err := New(&bytes.Buffer{}, "trace"); err == nil {
		t.Fatal("New() error = nil, want error")
	}
}
