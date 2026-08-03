package app

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// TestDiagnosticsRequiresAdministrator 验证诊断快照只允许当前管理员读取。
func TestDiagnosticsRequiresAdministrator(t *testing.T) {
	// Arrange：使用真实身份、数据库和完整路由夹具。
	fixture := newAuthFixture(t)
	adminToken := performLogin(t, fixture.handler, "admin@example.com", "administrator-password").AccessToken
	operatorToken := performLogin(t, fixture.handler, "operator@example.com", "operator-password").AccessToken

	// Act / Assert：未认证和操作员请求分别返回 401 与 403。
	unauthorized := request(fixture.handler, http.MethodGet, "/api/v1/admin/diagnostics", "", "")
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status = %d", unauthorized.Code)
	}
	forbidden := request(fixture.handler, http.MethodGet, "/api/v1/admin/diagnostics", "", operatorToken)
	if forbidden.Code != http.StatusForbidden {
		t.Fatalf("operator status = %d", forbidden.Code)
	}

	// 管理员获得结构完整的低敏感度运行快照。
	response := request(fixture.handler, http.MethodGet, "/api/v1/admin/diagnostics", "", adminToken)
	if response.Code != http.StatusOK {
		t.Fatalf("admin response = %d %s", response.Code, response.Body.String())
	}
	raw := response.Body.String()
	var payload diagnosticsResponse
	if err := json.NewDecoder(strings.NewReader(raw)).Decode(&payload); err != nil {
		t.Fatalf("decode diagnostics: %v", err)
	}
	if payload.Status != "ok" || payload.Service.Name != "aster-gateway" || payload.Service.Version != "test" ||
		payload.Service.StartedAt.IsZero() || payload.Runtime.GoVersion == "" || payload.Runtime.Goroutines <= 0 ||
		payload.Database.Status != "ok" || payload.Database.OpenConnections < 1 || payload.HTTP.RequestsTotal < 4 {
		t.Fatalf("diagnostics = %+v", payload)
	}
	for _, forbiddenValue := range []string{"administrator-password", "operator-password", "admin@example.com", "file:", "0123456789abcdef"} {
		if strings.Contains(raw, forbiddenValue) {
			t.Fatalf("diagnostics exposed %q", forbiddenValue)
		}
	}
}

// TestInspectDatabaseDegradesWithoutDependency 验证缺少数据库时返回稳定降级快照。
func TestInspectDatabaseDegradesWithoutDependency(t *testing.T) {
	// Act：不注入就绪依赖执行探测。
	result := inspectDatabase(t.Context(), nil)

	// Assert：状态明确且所有容量字段保持零值。
	if result.Status != "unavailable" || result.OpenConnections != 0 || result.PingLatencyMilliseconds != 0 {
		t.Fatalf("database diagnostics = %+v", result)
	}
}
