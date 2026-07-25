package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"aster-gateway/internal/apitoken"
	"aster-gateway/internal/identity"
	"aster-gateway/internal/storage/sqlstore"
	"golang.org/x/crypto/bcrypt"
)

type authFixture struct {
	handler   http.Handler
	service   *identity.Service
	apiTokens *apitoken.Service
	admin     identity.User
	operator  identity.User
}

func newAuthFixture(t *testing.T) authFixture {
	t.Helper()
	ctx := context.Background()
	database, err := sqlstore.Open(ctx, sqlstore.Options{
		Driver:       "sqlite",
		DSN:          fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "-")),
		MaxOpenConns: 1,
		MaxIdleConns: 1,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("migrate store: %v", err)
	}
	passwords, err := identity.NewPasswords(bcrypt.MinCost)
	if err != nil {
		t.Fatalf("new passwords: %v", err)
	}
	tokens, err := identity.NewTokens(identity.TokenOptions{
		Secret: []byte("0123456789abcdef0123456789abcdef"),
		Issuer: "aster-gateway",
		TTL:    time.Hour,
	})
	if err != nil {
		t.Fatalf("new tokens: %v", err)
	}
	service, err := identity.NewService(database, passwords, tokens)
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	apiTokens, err := apitoken.NewService(database, apitoken.Options{})
	if err != nil {
		t.Fatalf("new API token service: %v", err)
	}
	admin, created, err := service.BootstrapAdmin(ctx, "admin@example.com", "administrator-password")
	if err != nil || !created {
		t.Fatalf("bootstrap admin = %+v, %t, %v", admin, created, err)
	}
	if _, created, err := service.BootstrapAdmin(ctx, "other@example.com", "administrator-password"); err != nil || created {
		t.Fatalf("second bootstrap created = %t, error = %v", created, err)
	}
	operator, err := service.CreateUser(ctx, "operator@example.com", "operator-password", identity.RoleOperator)
	if err != nil {
		t.Fatalf("create operator: %v", err)
	}

	logger := slog.New(slog.NewJSONHandler(&bytes.Buffer{}, nil))
	handler := NewHandler(Dependencies{
		Info:      Info{Service: "aster-gateway", Version: "test"},
		Logger:    logger,
		Readiness: database,
		Identity:  service,
		APITokens: apiTokens,
	})
	return authFixture{handler: handler, service: service, apiTokens: apiTokens, admin: admin, operator: operator}
}

func TestLoginAndCurrentUser(t *testing.T) {
	fixture := newAuthFixture(t)
	login := performLogin(t, fixture.handler, " ADMIN@example.com ", "administrator-password")
	if login.TokenType != "Bearer" || login.AccessToken == "" || login.ExpiresIn != 3600 {
		t.Fatalf("unexpected login response: %+v", login)
	}
	if login.User.ID != fixture.admin.ID || login.User.PasswordHash != "" {
		t.Fatalf("unexpected login user: %+v", login.User)
	}

	recorder := request(fixture.handler, http.MethodGet, "/api/v1/auth/me", "", login.AccessToken)
	if recorder.Code != http.StatusOK || strings.Contains(recorder.Body.String(), "password") {
		t.Fatalf("me response = %d %s", recorder.Code, recorder.Body.String())
	}
}

func TestLoginFailureDoesNotRevealAccountState(t *testing.T) {
	fixture := newAuthFixture(t)
	for _, body := range []string{
		`{"email":"missing@example.com","password":"wrong-password-value"}`,
		`{"email":"admin@example.com","password":"wrong-password-value"}`,
	} {
		recorder := request(fixture.handler, http.MethodPost, "/api/v1/auth/login", body, "")
		if recorder.Code != http.StatusUnauthorized || !strings.Contains(recorder.Body.String(), `"code":"invalid_credentials"`) {
			t.Fatalf("login response = %d %s", recorder.Code, recorder.Body.String())
		}
	}
	if _, err := fixture.service.SetUserStatus(context.Background(), fixture.operator.ID, identity.StatusDisabled); err != nil {
		t.Fatalf("disable operator: %v", err)
	}
	disabled := request(
		fixture.handler,
		http.MethodPost,
		"/api/v1/auth/login",
		`{"email":"operator@example.com","password":"operator-password"}`,
		"",
	)
	if disabled.Code != http.StatusUnauthorized || !strings.Contains(disabled.Body.String(), `"code":"invalid_credentials"`) {
		t.Fatalf("disabled login response = %d %s", disabled.Code, disabled.Body.String())
	}
}

func TestAdminUserManagementAndRBAC(t *testing.T) {
	fixture := newAuthFixture(t)
	adminToken := performLogin(t, fixture.handler, "admin@example.com", "administrator-password").AccessToken
	operatorToken := performLogin(t, fixture.handler, "operator@example.com", "operator-password").AccessToken

	forbidden := request(fixture.handler, http.MethodGet, "/api/v1/admin/users", "", operatorToken)
	if forbidden.Code != http.StatusForbidden || !strings.Contains(forbidden.Body.String(), `"code":"forbidden"`) {
		t.Fatalf("operator list response = %d %s", forbidden.Code, forbidden.Body.String())
	}

	created := request(
		fixture.handler,
		http.MethodPost,
		"/api/v1/admin/users",
		`{"email":"second-operator@example.com","password":"second-operator-password","role":"operator"}`,
		adminToken,
	)
	if created.Code != http.StatusCreated || strings.Contains(created.Body.String(), "password") {
		t.Fatalf("create response = %d %s", created.Code, created.Body.String())
	}

	list := request(fixture.handler, http.MethodGet, "/api/v1/admin/users", "", adminToken)
	if list.Code != http.StatusOK || strings.Contains(list.Body.String(), "password") {
		t.Fatalf("list response = %d %s", list.Code, list.Body.String())
	}
	var payload usersResponse
	if err := json.NewDecoder(list.Body).Decode(&payload); err != nil || len(payload.Data) != 3 {
		t.Fatalf("list payload = %+v, %v", payload, err)
	}

	conflict := request(
		fixture.handler,
		http.MethodPost,
		"/api/v1/admin/users",
		`{"email":"operator@example.com","password":"another-operator-password","role":"operator"}`,
		adminToken,
	)
	if conflict.Code != http.StatusConflict || !strings.Contains(conflict.Body.String(), `"code":"email_conflict"`) {
		t.Fatalf("conflict response = %d %s", conflict.Code, conflict.Body.String())
	}
}

func TestDisabledUserTokenStopsWorking(t *testing.T) {
	fixture := newAuthFixture(t)
	token := performLogin(t, fixture.handler, "operator@example.com", "operator-password").AccessToken
	if _, err := fixture.service.SetUserStatus(context.Background(), fixture.operator.ID, identity.StatusDisabled); err != nil {
		t.Fatalf("disable operator: %v", err)
	}
	recorder := request(fixture.handler, http.MethodGet, "/api/v1/auth/me", "", token)
	if recorder.Code != http.StatusUnauthorized || !strings.Contains(recorder.Body.String(), `"code":"unauthorized"`) {
		t.Fatalf("me response = %d %s", recorder.Code, recorder.Body.String())
	}
}

func TestAuthRejectsMissingTokenAndUnknownJSONFields(t *testing.T) {
	fixture := newAuthFixture(t)
	missing := request(fixture.handler, http.MethodGet, "/api/v1/auth/me", "", "")
	if missing.Code != http.StatusUnauthorized {
		t.Fatalf("missing token response = %d %s", missing.Code, missing.Body.String())
	}
	invalidBody := request(
		fixture.handler,
		http.MethodPost,
		"/api/v1/auth/login",
		`{"email":"admin@example.com","password":"administrator-password","extra":true}`,
		"",
	)
	if invalidBody.Code != http.StatusBadRequest || !strings.Contains(invalidBody.Body.String(), `"code":"invalid_request"`) {
		t.Fatalf("invalid JSON response = %d %s", invalidBody.Code, invalidBody.Body.String())
	}
}

func performLogin(t *testing.T, handler http.Handler, email, password string) loginResponse {
	t.Helper()
	body, err := json.Marshal(loginRequest{Email: email, Password: password})
	if err != nil {
		t.Fatalf("marshal login: %v", err)
	}
	recorder := request(handler, http.MethodPost, "/api/v1/auth/login", string(body), "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("login response = %d %s", recorder.Code, recorder.Body.String())
	}
	var response loginResponse
	if err := json.NewDecoder(recorder.Body).Decode(&response); err != nil {
		t.Fatalf("decode login: %v", err)
	}
	return response
}

func request(handler http.Handler, method, path, body, token string) *httptest.ResponseRecorder {
	var reader *strings.Reader
	reader = strings.NewReader(body)
	req := httptest.NewRequest(method, path, reader)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	return recorder
}
