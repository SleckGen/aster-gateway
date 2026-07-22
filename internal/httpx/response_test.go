package httpx

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWriteErrorUsesStableEnvelope(t *testing.T) {
	recorder := httptest.NewRecorder()
	WriteError(recorder, errors.New("private detail"))

	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", recorder.Code)
	}
	body := recorder.Body.String()
	if !strings.Contains(body, `"code":"internal_error"`) || strings.Contains(body, "private detail") {
		t.Fatalf("unexpected body: %s", body)
	}
}
