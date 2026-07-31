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

// TestAdminAPITokenLifecycle 验证管理员创建、验证、列表和幂等撤销完整流程。
func TestAdminAPITokenLifecycle(t *testing.T) {
	// Arrange：登录管理员并准备操作员令牌创建请求。
	fixture := newAuthFixture(t)
	adminToken := performLogin(t, fixture.handler, "admin@example.com", "administrator-password").AccessToken
	body := fmt.Sprintf(`{"user_id":%q,"name":"local development"}`, fixture.operator.ID)

	// Act：创建下游 API 令牌。
	createdRecorder := request(fixture.handler, http.MethodPost, "/api/v1/admin/api-tokens", body, adminToken)
	// Assert：创建响应禁止缓存并包含一次性明文。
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
	// Assert：创建后的明文可以建立正确下游身份。
	principal, err := fixture.apiTokens.Verify(context.Background(), created.Token)
	if err != nil || principal.UserID != fixture.operator.ID {
		t.Fatalf("Verify() = %+v, %v", principal, err)
	}

	// Act / Assert：列表只包含公开元数据，不含完整令牌或摘要。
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
	// Assert：按其他用户筛选时返回空数组。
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
	// Act / Assert：管理员可以设置有限额度并通过 null 恢复无限额度。
	quotaPath := "/api/v1/admin/api-tokens/" + created.APIToken.ID + "/quota"
	limited := request(fixture.handler, http.MethodPut, quotaPath, `{"output_token_limit":50}`, adminToken)
	var limitedToken apitoken.Token
	if limited.Code != http.StatusOK ||
		json.NewDecoder(limited.Body).Decode(&limitedToken) != nil ||
		limitedToken.OutputTokenLimit == nil ||
		limitedToken.OutputTokensRemaining == nil ||
		*limitedToken.OutputTokenLimit != 50 ||
		*limitedToken.OutputTokensRemaining != 50 {
		t.Fatalf("limited quota response = %d %s", limited.Code, limited.Body.String())
	}
	unlimited := request(fixture.handler, http.MethodPut, quotaPath, `{"output_token_limit":null}`, adminToken)
	if unlimited.Code != http.StatusOK ||
		!strings.Contains(unlimited.Body.String(), `"output_token_limit":null`) ||
		!strings.Contains(unlimited.Body.String(), `"output_tokens_remaining":null`) {
		t.Fatalf("unlimited quota response = %d %s", unlimited.Code, unlimited.Body.String())
	}
	// 当前尚未发生模型调用，用量查询应返回稳定空数组。
	usageRecorder := request(fixture.handler, http.MethodGet, "/api/v1/admin/usage", "", adminToken)
	if usageRecorder.Code != http.StatusOK || !strings.Contains(usageRecorder.Body.String(), `"data":[]`) {
		t.Fatalf("usage response = %d %s", usageRecorder.Code, usageRecorder.Body.String())
	}

	// Act / Assert：首次和重复撤销均返回 204。
	revokePath := "/api/v1/admin/api-tokens/" + created.APIToken.ID
	for attempt := 0; attempt < 2; attempt++ {
		revoked := request(fixture.handler, http.MethodDelete, revokePath, "", adminToken)
		if revoked.Code != http.StatusNoContent || revoked.Body.Len() != 0 {
			t.Fatalf("revoke response = %d %s", revoked.Code, revoked.Body.String())
		}
	}
	// Assert：撤销后原令牌无法继续验证。
	if _, err := fixture.apiTokens.Verify(context.Background(), created.Token); !errors.Is(err, apitoken.ErrInvalidAPIToken) {
		t.Fatalf("revoked Verify() error = %v", err)
	}
}

// TestOperatorCannotManageAPITokens 验证 operator 角色不能创建下游令牌。
func TestOperatorCannotManageAPITokens(t *testing.T) {
	// Arrange：以操作员身份登录并准备合法创建请求。
	fixture := newAuthFixture(t)
	operatorToken := performLogin(t, fixture.handler, "operator@example.com", "operator-password").AccessToken
	body := fmt.Sprintf(`{"user_id":%q,"name":"forbidden"}`, fixture.operator.ID)

	// Act / Assert：请求在进入令牌服务前被 RBAC 拒绝。
	recorder := request(fixture.handler, http.MethodPost, "/api/v1/admin/api-tokens", body, operatorToken)
	if recorder.Code != http.StatusForbidden || !strings.Contains(recorder.Body.String(), `"code":"forbidden"`) {
		t.Fatalf("operator create response = %d %s", recorder.Code, recorder.Body.String())
	}
}

// TestCreateAPITokenRejectsUnavailableOwnerAndInvalidInput 验证归属和名称校验错误。
func TestCreateAPITokenRejectsUnavailableOwnerAndInvalidInput(t *testing.T) {
	// Arrange：登录管理员并禁用目标操作员。
	fixture := newAuthFixture(t)
	adminToken := performLogin(t, fixture.handler, "admin@example.com", "administrator-password").AccessToken
	if _, err := fixture.service.SetUserStatus(context.Background(), fixture.operator.ID, identity.StatusDisabled); err != nil {
		t.Fatalf("disable operator: %v", err)
	}
	// Act / Assert：禁用用户不能成为新令牌所有者。
	body := fmt.Sprintf(`{"user_id":%q,"name":"disabled owner"}`, fixture.operator.ID)
	unavailable := request(fixture.handler, http.MethodPost, "/api/v1/admin/api-tokens", body, adminToken)
	if unavailable.Code != http.StatusBadRequest ||
		!strings.Contains(unavailable.Body.String(), `"code":"token_owner_unavailable"`) {
		t.Fatalf("unavailable owner response = %d %s", unavailable.Code, unavailable.Body.String())
	}

	// Act / Assert：空名称返回稳定输入错误。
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

// TestRevokeAPITokenReturnsNotFound 验证无效或不存在令牌 ID 的撤销响应。
func TestRevokeAPITokenReturnsNotFound(t *testing.T) {
	// Arrange：获取管理员 JWT。
	fixture := newAuthFixture(t)
	adminToken := performLogin(t, fixture.handler, "admin@example.com", "administrator-password").AccessToken
	// Act / Assert：撤销无效 ID 返回稳定 404。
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
