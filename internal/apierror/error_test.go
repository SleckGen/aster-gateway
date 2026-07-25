package apierror

import (
	"errors"
	"net/http"
	"testing"
)

// TestPublicReturnsAPIError 验证显式 API 错误会保留公开字段和底层错误链。
func TestPublicReturnsAPIError(t *testing.T) {
	// Arrange：构造带敏感底层原因的公开就绪错误。
	cause := errors.New("database secret")
	err := Wrap(cause, http.StatusServiceUnavailable, CodeNotReady, "service not ready")
	// Act：提取客户端可见字段。
	status, code, message := Public(err)
	// Assert：公开契约正确且底层原因仍可由服务端匹配。
	if status != http.StatusServiceUnavailable || code != CodeNotReady || message != "service not ready" {
		t.Fatalf("Public() = %d, %q, %q", status, code, message)
	}
	if !errors.Is(err, cause) {
		t.Fatal("wrapped cause was not retained")
	}
}

// TestPublicMasksUnknownError 验证未知错误不会把原始文本暴露给客户端。
func TestPublicMasksUnknownError(t *testing.T) {
	// Act：转换一个不属于 API 错误类型的内部错误。
	_, code, message := Public(errors.New("sensitive detail"))
	// Assert：结果必须固定为脱敏内部错误。
	if code != CodeInternal || message != "internal server error" {
		t.Fatalf("Public() = %q, %q", code, message)
	}
}
