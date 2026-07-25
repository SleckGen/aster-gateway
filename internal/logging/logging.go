// Package logging 负责创建具有统一字段格式和级别策略的结构化日志器。
package logging

import (
	"fmt"
	"io"
	"log/slog"
)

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

	// 2. 创建 JSON 处理器并把级别过滤放在日志写入之前。
	handler := slog.NewJSONHandler(output, &slog.HandlerOptions{Level: slogLevel})
	// 3. 返回可由各业务模块注入使用的日志器。
	return slog.New(handler), nil
}
