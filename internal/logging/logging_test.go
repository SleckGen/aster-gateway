package logging

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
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

// TestNewRedactsSensitiveFieldsAndPreservesIdentifiers 验证顶层、分组密钥被隐藏且审计标识仍可关联。
func TestNewRedactsSensitiveFieldsAndPreservesIdentifiers(t *testing.T) {
	// Arrange：创建内存日志器并准备绝不能出现在输出中的明文。
	var output bytes.Buffer
	logger, err := New(&output, "info")
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	secret := "provider-secret-value"

	// Act：同时记录敏感字段、敏感分组和安全的令牌实体 ID。
	logger.Info(
		"security event",
		"authorization", "Bearer "+secret,
		"api_token_id", "token-public-id",
		slog.Group("credentials", "value", secret),
	)

	// Assert：原始密文完全消失，占位符存在且公开标识保留。
	if bytes.Contains(output.Bytes(), []byte(secret)) {
		t.Fatalf("sensitive log value leaked: %s", output.String())
	}
	var record map[string]any
	if err := json.Unmarshal(output.Bytes(), &record); err != nil {
		t.Fatalf("decode log: %v", err)
	}
	if record["authorization"] != redactedValue || record["api_token_id"] != "token-public-id" {
		t.Fatalf("unexpected redaction record: %#v", record)
	}
	credentials, ok := record["credentials"].(map[string]any)
	if !ok || credentials["value"] != redactedValue {
		t.Fatalf("grouped credentials = %#v", record["credentials"])
	}
}

// TestNewSanitizesControlCharactersInMessagesAndErrors 验证字符串和错误不会伪造多行日志。
func TestNewSanitizesControlCharactersInMessagesAndErrors(t *testing.T) {
	// Arrange：创建 JSON 日志器。
	var output bytes.Buffer
	logger, err := New(&output, "info")
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	// Act：消息和错误属性包含换行与制表符。
	logger.Error("failed\nrequest", "error", errors.New("upstream\r\nfailure\tdata"))

	// Assert：物理输出只有 JSON 结尾换行，字段值内部不再包含控制字符。
	var record map[string]any
	if err := json.Unmarshal(output.Bytes(), &record); err != nil {
		t.Fatalf("decode log: %v", err)
	}
	if record["msg"] != "failed request" || record["error"] != "upstream  failure data" {
		t.Fatalf("sanitized record = %#v", record)
	}
}
