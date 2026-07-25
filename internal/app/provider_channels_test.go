package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"aster-gateway/internal/provider"
)

// TestAdminProviderChannelLifecycle 验证渠道创建、启用、解析、轮换和列表安全性。
func TestAdminProviderChannelLifecycle(t *testing.T) {
	// Arrange：登录管理员并准备仅用于测试的虚构凭据。
	fixture := newAuthFixture(t)
	adminToken := performLogin(t, fixture.handler, "admin@example.com", "administrator-password").AccessToken
	firstCredential := "test-provider-secret-first"
	createBody := fmt.Sprintf(
		`{"name":"OpenAI primary","provider":"openai","base_url":"https://api.openai.com/v1/","credential":%q}`,
		firstCredential,
	)

	// Act：创建默认禁用的渠道。
	createdRecorder := request(fixture.handler, http.MethodPost, "/api/v1/admin/channels", createBody, adminToken)
	if createdRecorder.Code != http.StatusCreated || createdRecorder.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("create response = %d %s", createdRecorder.Code, createdRecorder.Body.String())
	}
	var created provider.Channel
	if err := json.NewDecoder(createdRecorder.Body).Decode(&created); err != nil {
		t.Fatalf("decode created channel: %v", err)
	}

	// Assert：响应只包含规范化公开元数据。
	if created.Status != provider.StatusDisabled ||
		created.BaseURL != "https://api.openai.com/v1" ||
		!created.CredentialConfigured ||
		created.EncryptedCredential != "" {
		t.Fatalf("created channel = %+v", created)
	}
	assertProviderCredentialAbsent(t, createdRecorder.Body.String(), fixture.logs.String(), firstCredential)

	// Act / Assert：禁用渠道不能解析；启用后内部服务可以取得凭据。
	if _, err := fixture.providerChannels.Resolve(context.Background(), created.ID); err != provider.ErrChannelDisabled {
		t.Fatalf("disabled Resolve() error = %v", err)
	}
	statusPath := "/api/v1/admin/channels/" + created.ID + "/status"
	enabled := request(fixture.handler, http.MethodPatch, statusPath, `{"status":"active"}`, adminToken)
	if enabled.Code != http.StatusOK || !strings.Contains(enabled.Body.String(), `"status":"active"`) {
		t.Fatalf("enable response = %d %s", enabled.Code, enabled.Body.String())
	}
	resolved, err := fixture.providerChannels.Resolve(context.Background(), created.ID)
	if err != nil || resolved.Credential != firstCredential {
		t.Fatalf("Resolve() = %+v, %v", resolved.Channel, err)
	}

	// Act：轮换为新测试凭据。
	secondCredential := "test-provider-secret-second"
	rotatePath := "/api/v1/admin/channels/" + created.ID + "/credential"
	rotated := request(
		fixture.handler,
		http.MethodPut,
		rotatePath,
		fmt.Sprintf(`{"credential":%q}`, secondCredential),
		adminToken,
	)
	if rotated.Code != http.StatusNoContent ||
		rotated.Body.Len() != 0 ||
		rotated.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("rotate response = %d %s", rotated.Code, rotated.Body.String())
	}
	resolved, err = fixture.providerChannels.Resolve(context.Background(), created.ID)
	if err != nil || resolved.Credential != secondCredential {
		t.Fatalf("rotated Resolve() = %+v, %v", resolved.Channel, err)
	}

	// Assert：列表和日志不包含新旧凭据或密文字段。
	listed := request(fixture.handler, http.MethodGet, "/api/v1/admin/channels", "", adminToken)
	if listed.Code != http.StatusOK || !strings.Contains(listed.Body.String(), `"credential_configured":true`) {
		t.Fatalf("list response = %d %s", listed.Code, listed.Body.String())
	}
	assertProviderCredentialAbsent(
		t,
		createdRecorder.Body.String()+listed.Body.String()+rotated.Body.String(),
		fixture.logs.String(),
		firstCredential,
		secondCredential,
	)
}

// TestOperatorCannotManageProviderChannels 验证 operator 不能读取或创建渠道。
func TestOperatorCannotManageProviderChannels(t *testing.T) {
	// Arrange：登录操作员并准备合法请求。
	fixture := newAuthFixture(t)
	operatorToken := performLogin(t, fixture.handler, "operator@example.com", "operator-password").AccessToken
	body := `{"name":"forbidden","provider":"openai","base_url":"https://api.openai.com/v1","credential":"test-provider-secret"}`

	// Act / Assert：列表和创建都在领域服务前被 RBAC 拒绝。
	for _, candidate := range []struct {
		method string
		body   string
	}{
		{method: http.MethodGet},
		{method: http.MethodPost, body: body},
	} {
		recorder := request(fixture.handler, candidate.method, "/api/v1/admin/channels", candidate.body, operatorToken)
		if recorder.Code != http.StatusForbidden || !strings.Contains(recorder.Body.String(), `"code":"forbidden"`) {
			t.Fatalf("%s response = %d %s", candidate.method, recorder.Code, recorder.Body.String())
		}
	}
}

// TestProviderChannelValidationAndNotFound 验证输入、冲突和不存在错误契约。
func TestProviderChannelValidationAndNotFound(t *testing.T) {
	// Arrange：登录管理员。
	fixture := newAuthFixture(t)
	adminToken := performLogin(t, fixture.handler, "admin@example.com", "administrator-password").AccessToken

	// Act / Assert：HTTP 地址和短凭据均被安全拒绝。
	for _, body := range []string{
		`{"name":"invalid url","provider":"openai","base_url":"http://api.openai.com/v1","credential":"test-provider-secret"}`,
		`{"name":"short secret","provider":"openai","base_url":"https://api.openai.com/v1","credential":"short"}`,
	} {
		recorder := request(fixture.handler, http.MethodPost, "/api/v1/admin/channels", body, adminToken)
		if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), `"code":"invalid_request"`) {
			t.Fatalf("invalid response = %d %s", recorder.Code, recorder.Body.String())
		}
	}

	// Act：创建渠道后使用大小写不同的相同名称再次创建。
	valid := `{"name":"Unique name","provider":"openai","base_url":"https://api.openai.com/v1","credential":"test-provider-secret"}`
	if recorder := request(fixture.handler, http.MethodPost, "/api/v1/admin/channels", valid, adminToken); recorder.Code != http.StatusCreated {
		t.Fatalf("first create = %d %s", recorder.Code, recorder.Body.String())
	}
	conflict := strings.Replace(valid, "Unique name", "unique NAME", 1)
	recorder := request(fixture.handler, http.MethodPost, "/api/v1/admin/channels", conflict, adminToken)
	if recorder.Code != http.StatusConflict || !strings.Contains(recorder.Body.String(), `"code":"channel_name_conflict"`) {
		t.Fatalf("conflict response = %d %s", recorder.Code, recorder.Body.String())
	}

	// Assert：无效渠道 ID 返回稳定 404。
	notFound := request(
		fixture.handler,
		http.MethodPatch,
		"/api/v1/admin/channels/not-an-id/status",
		`{"status":"active"}`,
		adminToken,
	)
	if notFound.Code != http.StatusNotFound || !strings.Contains(notFound.Body.String(), `"code":"channel_not_found"`) {
		t.Fatalf("not found response = %d %s", notFound.Code, notFound.Body.String())
	}
}

// assertProviderCredentialAbsent 确认响应和日志不包含凭据或密文字段。
func assertProviderCredentialAbsent(t *testing.T, response, logs string, credentials ...string) {
	// 标记辅助函数以把失败定位到具体生命周期断言。
	t.Helper()
	for _, value := range credentials {
		if strings.Contains(response, value) || strings.Contains(logs, value) {
			t.Fatalf("provider credential leaked: %q", value)
		}
	}
	for _, forbidden := range []string{"encrypted_credential", `"credential":`} {
		if strings.Contains(response, forbidden) {
			t.Fatalf("response exposed credential field: %s", response)
		}
	}
}
