package httpx

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestWriteErrorUsesStableEnvelope 验证未知错误使用统一 JSON 信封并隐藏内部文本。
func TestWriteErrorUsesStableEnvelope(t *testing.T) {
	// Arrange：创建内存响应记录器。
	recorder := httptest.NewRecorder()
	// Act：写入包含私有细节的未知错误。
	WriteError(recorder, errors.New("private detail"))

	// Assert：状态码、错误码和脱敏行为均符合契约。
	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", recorder.Code)
	}
	body := recorder.Body.String()
	if !strings.Contains(body, `"code":"internal_error"`) || strings.Contains(body, "private detail") {
		t.Fatalf("unexpected body: %s", body)
	}
}
