package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"aster-gateway/internal/apitoken"
	"aster-gateway/internal/identity"
)

func TestAdminAPITokenLifecycle(t *testing.T) {
	fixture := newAuthFixture(t)
	adminToken := performLogin(t, fixture.handler, "admin@example.com", "administrator-password").AccessToken
	body := fmt.Sprintf(`{"user_id":%q,"name":"local development"}`, fixture.operator.ID)

	createdRecorder := request(fixture.handler, http.MethodPost, "/api/v1/admin/api-tokens", body, adminToken)
	if createdRecorder.Code != http.StatusCreated || createdRecorder.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("create response = %d, cache-control %q, body %s",
			createdRecorder.Code,
			createdRecorder.Header().Get("Cache-Control"),
			createdRecorder.Body.String(),
		)
	}
	var created createAPITokenResponse
	if err := json.NewDecoder(createdRecorder.Body).Decode(&created); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	if !strings.HasPrefix(created.Token, created.APIToken.Prefix+"_") || created.APIToken.SecretHash != "" {
		t.Fatalf("unexpected created response: %+v", created)
	}
	principal, err := fixture.apiTokens.Verify(context.Background(), created.Token)
	if err != nil || principal.UserID != fixture.operator.ID {
		t.Fatalf("Verify() = %+v, %v", principal, err)
	}

	listRecorder := request(fixture.handler, http.MethodGet, "/api/v1/admin/api-tokens", "", adminToken)
	if listRecorder.Code != http.StatusOK ||
		strings.Contains(listRecorder.Body.String(), created.Token) ||
		strings.Contains(listRecorder.Body.String(), "secret_hash") {
		t.Fatalf("list response = %d %s", listRecorder.Code, listRecorder.Body.String())
	}
	var listed apiTokensResponse
	if err := json.NewDecoder(listRecorder.Body).Decode(&listed); err != nil || len(listed.Data) != 1 {
		t.Fatalf("list payload = %+v, %v", listed, err)
	}
	filtered := request(
		fixture.handler,
		http.MethodGet,
		"/api/v1/admin/api-tokens?user_id="+fixture.admin.ID,
		"",
		adminToken,
	)
	if filtered.Code != http.StatusOK || !strings.Contains(filtered.Body.String(), `"data":[]`) {
		t.Fatalf("filtered list response = %d %s", filtered.Code, filtered.Body.String())
	}

	revokePath := "/api/v1/admin/api-tokens/" + created.APIToken.ID
	for attempt := 0; attempt < 2; attempt++ {
		revoked := request(fixture.handler, http.MethodDelete, revokePath, "", adminToken)
		if revoked.Code != http.StatusNoContent || revoked.Body.Len() != 0 {
			t.Fatalf("revoke response = %d %s", revoked.Code, revoked.Body.String())
		}
	}
	if _, err := fixture.apiTokens.Verify(context.Background(), created.Token); !errors.Is(err, apitoken.ErrInvalidAPIToken) {
		t.Fatalf("revoked Verify() error = %v", err)
	}
}

func TestOperatorCannotManageAPITokens(t *testing.T) {
	fixture := newAuthFixture(t)
	operatorToken := performLogin(t, fixture.handler, "operator@example.com", "operator-password").AccessToken
	body := fmt.Sprintf(`{"user_id":%q,"name":"forbidden"}`, fixture.operator.ID)

	recorder := request(fixture.handler, http.MethodPost, "/api/v1/admin/api-tokens", body, operatorToken)
	if recorder.Code != http.StatusForbidden || !strings.Contains(recorder.Body.String(), `"code":"forbidden"`) {
		t.Fatalf("operator create response = %d %s", recorder.Code, recorder.Body.String())
	}
}

func TestCreateAPITokenRejectsUnavailableOwnerAndInvalidInput(t *testing.T) {
	fixture := newAuthFixture(t)
	adminToken := performLogin(t, fixture.handler, "admin@example.com", "administrator-password").AccessToken
	if _, err := fixture.service.SetUserStatus(context.Background(), fixture.operator.ID, identity.StatusDisabled); err != nil {
		t.Fatalf("disable operator: %v", err)
	}
	body := fmt.Sprintf(`{"user_id":%q,"name":"disabled owner"}`, fixture.operator.ID)
	unavailable := request(fixture.handler, http.MethodPost, "/api/v1/admin/api-tokens", body, adminToken)
	if unavailable.Code != http.StatusBadRequest ||
		!strings.Contains(unavailable.Body.String(), `"code":"token_owner_unavailable"`) {
		t.Fatalf("unavailable owner response = %d %s", unavailable.Code, unavailable.Body.String())
	}

	invalid := request(
		fixture.handler,
		http.MethodPost,
		"/api/v1/admin/api-tokens",
		fmt.Sprintf(`{"user_id":%q,"name":""}`, fixture.admin.ID),
		adminToken,
	)
	if invalid.Code != http.StatusBadRequest || !strings.Contains(invalid.Body.String(), `"code":"invalid_request"`) {
		t.Fatalf("invalid input response = %d %s", invalid.Code, invalid.Body.String())
	}
}

func TestRevokeAPITokenReturnsNotFound(t *testing.T) {
	fixture := newAuthFixture(t)
	adminToken := performLogin(t, fixture.handler, "admin@example.com", "administrator-password").AccessToken
	recorder := request(
		fixture.handler,
		http.MethodDelete,
		"/api/v1/admin/api-tokens/not-a-token-id",
		"",
		adminToken,
	)
	if recorder.Code != http.StatusNotFound ||
		!strings.Contains(recorder.Body.String(), `"code":"api_token_not_found"`) {
		t.Fatalf("not found response = %d %s", recorder.Code, recorder.Body.String())
	}
}
