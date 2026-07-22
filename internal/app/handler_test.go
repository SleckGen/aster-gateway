package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type readinessStub struct {
	err error
}

func (s readinessStub) Ping(context.Context) error { return s.err }

func newTestHandler(readiness Readiness, logs *bytes.Buffer) http.Handler {
	logger := slog.New(slog.NewJSONHandler(logs, nil))
	return NewHandler(Dependencies{
		Info:      Info{Service: "aster-gateway", Version: "test"},
		Logger:    logger,
		Readiness: readiness,
	})
}

func TestHealthz(t *testing.T) {
	var logs bytes.Buffer
	handler := newTestHandler(readinessStub{}, &logs)
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/healthz", nil)

	handler.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusOK)
	}
	var payload healthResponse
	if err := json.NewDecoder(recorder.Body).Decode(&payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if payload.Status != "ok" || payload.Service != "aster-gateway" || payload.Version != "test" {
		t.Fatalf("unexpected response: %+v", payload)
	}
	for _, field := range []string{`"method":"GET"`, `"path":"/healthz"`, `"status":200`, `"bytes":`} {
		if !strings.Contains(logs.String(), field) {
			t.Errorf("access log %q does not contain %s", logs.String(), field)
		}
	}
}

func TestReadyz(t *testing.T) {
	tests := []struct {
		name       string
		readiness  Readiness
		wantStatus int
		wantBody   string
	}{
		{name: "ready", readiness: readinessStub{}, wantStatus: http.StatusOK, wantBody: `"status":"ready"`},
		{name: "database unavailable", readiness: readinessStub{err: errors.New("database detail")}, wantStatus: http.StatusServiceUnavailable, wantBody: `"code":"service_not_ready"`},
		{name: "missing dependency", readiness: nil, wantStatus: http.StatusServiceUnavailable, wantBody: `"code":"service_not_ready"`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var logs bytes.Buffer
			handler := newTestHandler(test.readiness, &logs)
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/readyz", nil))
			if recorder.Code != test.wantStatus || !strings.Contains(recorder.Body.String(), test.wantBody) {
				t.Fatalf("response = %d %s", recorder.Code, recorder.Body.String())
			}
			if strings.Contains(recorder.Body.String(), "database detail") {
				t.Fatal("response exposed internal error")
			}
		})
	}
}

func TestHealthzRejectsOtherMethods(t *testing.T) {
	var logs bytes.Buffer
	handler := newTestHandler(readinessStub{}, &logs)
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/healthz", strings.NewReader("{}"))
	handler.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusMethodNotAllowed || recorder.Header().Get("Allow") != http.MethodGet {
		t.Fatalf("response = %d, Allow %q", recorder.Code, recorder.Header().Get("Allow"))
	}
	if !strings.Contains(recorder.Body.String(), `"code":"method_not_allowed"`) {
		t.Fatalf("unexpected body: %s", recorder.Body.String())
	}
}

func TestUnknownRoute(t *testing.T) {
	var logs bytes.Buffer
	handler := newTestHandler(readinessStub{}, &logs)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/missing", nil))
	if recorder.Code != http.StatusNotFound || !strings.Contains(recorder.Body.String(), `"code":"route_not_found"`) {
		t.Fatalf("response = %d %s", recorder.Code, recorder.Body.String())
	}
}
