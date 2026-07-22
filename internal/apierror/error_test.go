package apierror

import (
	"errors"
	"net/http"
	"testing"
)

func TestPublicReturnsAPIError(t *testing.T) {
	cause := errors.New("database secret")
	err := Wrap(cause, http.StatusServiceUnavailable, CodeNotReady, "service not ready")
	status, code, message := Public(err)
	if status != http.StatusServiceUnavailable || code != CodeNotReady || message != "service not ready" {
		t.Fatalf("Public() = %d, %q, %q", status, code, message)
	}
	if !errors.Is(err, cause) {
		t.Fatal("wrapped cause was not retained")
	}
}

func TestPublicMasksUnknownError(t *testing.T) {
	_, code, message := Public(errors.New("sensitive detail"))
	if code != CodeInternal || message != "internal server error" {
		t.Fatalf("Public() = %q, %q", code, message)
	}
}
