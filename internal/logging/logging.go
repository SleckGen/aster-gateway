// Package logging 负责创建具有统一字段格式和级别策略的结构化日志器。
package logging

import (
	"fmt"
	"io"
	"log/slog"
	"strings"
	"unicode"
)

// redactedValue 是敏感日志字段统一使用的不可逆占位文本。
const redactedValue = "[REDACTED]"

// New 根据最低日志级别创建写入指定输出流的 JSON slog.Logger。
func New(output io.Writer, level string) (*slog.Logger, error) {
	// 1. 把外部配置转换为 slog 使用的数值级别。
	var slogLevel slog.Level
	switch level {
	case "debug":
		slogLevel = slog.LevelDebug
	case "info":
		slogLevel = slog.LevelInfo
	case "warn":
		slogLevel = slog.LevelWarn
	case "error":
		slogLevel = slog.LevelError
	default:
		return nil, fmt.Errorf("unsupported log level %q", level)
	}

	// 2. JSON 属性在写入前统一脱敏和清理控制字符，作为业务日志约束之外的最后防线。
	handler := slog.NewJSONHandler(output, &slog.HandlerOptions{
		Level:       slogLevel,
		ReplaceAttr: replaceLogAttribute,
	})
	// 3. 返回可由各业务模块注入使用的日志器。
	return slog.New(handler), nil
}

// replaceLogAttribute 隐藏敏感路径的值，并清理可能伪造多行日志的字符串。
func replaceLogAttribute(groups []string, attribute slog.Attr) slog.Attr {
	// 1. 字段名或任一父分组命中敏感词时，用固定占位符覆盖原始类型和值。
	if sensitiveLogKey(attribute.Key) {
		return slog.String(attribute.Key, redactedValue)
	}
	for _, group := range groups {
		if sensitiveLogKey(group) {
			return slog.String(attribute.Key, redactedValue)
		}
	}

	// 2. 普通字符串和 error 属性清理控制字符，防止下游日志系统错误拆分记录。
	switch attribute.Value.Kind() {
	case slog.KindString:
		return slog.String(attribute.Key, sanitizeLogString(attribute.Value.String()))
	case slog.KindAny:
		if err, ok := attribute.Value.Any().(error); ok {
			return slog.String(attribute.Key, sanitizeLogString(err.Error()))
		}
	}
	return attribute
}

// sensitiveLogKey 判断字段名是否表示认证材料、密码、密钥或连接密文。
func sensitiveLogKey(key string) bool {
	// 1. 统一大小写和常见分隔符，使不同模块的命名风格得到相同保护。
	normalized := strings.ToLower(strings.TrimSpace(key))
	normalized = strings.NewReplacer("-", "_", ".", "_", " ", "_").Replace(normalized)
	if normalized == "" {
		return false
	}
	// 2. 明确安全的实体标识符不能因包含 token 单词而丢失审计关联能力。
	if strings.HasSuffix(normalized, "_id") {
		return false
	}
	for _, marker := range []string{
		"authorization",
		"password",
		"passwd",
		"secret",
		"credential",
		"api_key",
		"cookie",
		"jwt",
		"dsn",
	} {
		if strings.Contains(normalized, marker) {
			return true
		}
	}
	// 3. 原始 token 值和带 token 后缀的字段属于认证材料；计数或额度字段不会命中。
	return normalized == "token" ||
		normalized == "api_token" ||
		strings.HasSuffix(normalized, "_token")
}

// sanitizeLogString 把所有 Unicode 控制字符替换为空格，保持单条日志的单行边界。
func sanitizeLogString(value string) string {
	// 1. 非控制字符原样保留，避免改变正常诊断内容。
	return strings.Map(func(character rune) rune {
		if unicode.IsControl(character) {
			return ' '
		}
		return character
	}, value)
}
