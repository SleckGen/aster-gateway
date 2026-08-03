package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"aster-gateway/internal/abuse"
	"aster-gateway/internal/audit"
)

// trackingReader 记录处理器是否尝试读取请求正文。
type trackingReader struct {
	// reads 是 Read 被调用的次数。
	reads int
}

// Read 记录读取并立即返回 EOF。
func (r *trackingReader) Read(_ []byte) (int, error) {
	r.reads++
	return 0, io.EOF
}

// newTestAbuseControls 创建可按测试覆盖关键上限的完整保护集合。
func newTestAbuseControls(
	t *testing.T,
	loginIPLimit int,
	loginIdentityLimit int,
	modelIPLimit int,
	modelTokenLimit int,
	globalConcurrency int,
	tokenConcurrency int,
) *abuse.Controls {
	// 标记辅助函数并使用足够长窗口避免测试自然滚动。
	t.Helper()
	controls, err := abuse.NewControls(abuse.ControlsOptions{
		LoginIPLimit: loginIPLimit, LoginIdentityLimit: loginIdentityLimit,
		LoginWindow: time.Hour, ModelIPLimit: modelIPLimit,
		ModelTokenLimit: modelTokenLimit, ModelWindow: time.Hour,
		ModelGlobalConcurrency: globalConcurrency,
		ModelTokenConcurrency:  tokenConcurrency,
		MaxTrackedKeys:         100,
	})
	if err != nil {
		t.Fatalf("NewControls() error = %v", err)
	}
	return controls
}

// handlerWithControls 重组测试夹具并启用指定滥用保护。
func handlerWithControls(fixture authFixture, controls *abuse.Controls) http.Handler {
	// 日志沿用夹具缓冲区，审计和数据库也保持同一测试生命周期。
	return NewHandler(Dependencies{
		Info:   Info{Service: "aster-gateway", Version: "test"},
		Logger: slog.New(slog.NewJSONHandler(fixture.logs, nil)), Readiness: fixture.database,
		Identity: fixture.service, APITokens: fixture.apiTokens, Usage: fixture.usage,
		Abuse: controls, Audit: fixture.audit, ProviderChannels: fixture.providerChannels,
		Router: fixture.router,
	})
}

// TestLoginSourceLimitRunsBeforeBodyDecode 验证来源限速不会读取被拒绝请求正文。
func TestLoginSourceLimitRunsBeforeBodyDecode(t *testing.T) {
	// Arrange：同一来源每个窗口只允许一次登录请求。
	fixture := newAuthFixture(t)
	controls := newTestAbuseControls(t, 1, 10, 100, 100, 10, 2)
	handler := handlerWithControls(fixture, controls)
	first := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader("{"))
	first.Header.Set("Content-Type", "application/json")
	first.RemoteAddr = "198.51.100.7:1234"
	firstRecorder := httptest.NewRecorder()
	handler.ServeHTTP(firstRecorder, first)
	if firstRecorder.Code != http.StatusBadRequest {
		t.Fatalf("first response = %d %s", firstRecorder.Code, firstRecorder.Body.String())
	}

	// Act：第二个请求使用可观测正文读取器。
	body := &trackingReader{}
	second := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", body)
	second.RemoteAddr = "198.51.100.7:5678"
	secondRecorder := httptest.NewRecorder()
	handler.ServeHTTP(secondRecorder, second)

	// Assert：请求在 DecodeJSON 前被拒绝，正文没有被读取。
	if secondRecorder.Code != http.StatusTooManyRequests ||
		body.reads != 0 ||
		secondRecorder.Header().Get("Retry-After") == "" ||
		!strings.Contains(secondRecorder.Body.String(), `"code":"rate_limit_exceeded"`) {
		t.Fatalf("second response = %d %s, reads = %d", secondRecorder.Code, secondRecorder.Body.String(), body.reads)
	}
}

// TestSuccessfulLoginResetsIdentityWindow 验证成功认证只清除当前来源和邮箱组合预算。
func TestSuccessfulLoginResetsIdentityWindow(t *testing.T) {
	// Arrange：组合窗口允许两次，来源总预算保持充足。
	fixture := newAuthFixture(t)
	controls := newTestAbuseControls(t, 100, 2, 100, 100, 10, 2)
	handler := handlerWithControls(fixture, controls)
	login := func(password string) *httptest.ResponseRecorder {
		body, err := json.Marshal(loginRequest{Email: "admin@example.com", Password: password})
		if err != nil {
			t.Fatalf("marshal login: %v", err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "203.0.113.9:4567"
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		return recorder
	}

	// Act：一次失败和一次成功耗尽窗口后，成功结果应立即清除该组合。
	if recorder := login("wrong-password"); recorder.Code != http.StatusUnauthorized {
		t.Fatalf("first failure = %d %s", recorder.Code, recorder.Body.String())
	}
	if recorder := login("administrator-password"); recorder.Code != http.StatusOK {
		t.Fatalf("successful login = %d %s", recorder.Code, recorder.Body.String())
	}
	if recorder := login("wrong-password"); recorder.Code != http.StatusUnauthorized {
		t.Fatalf("failure after reset = %d %s", recorder.Code, recorder.Body.String())
	}
	if recorder := login("wrong-password"); recorder.Code != http.StatusUnauthorized {
		t.Fatalf("second failure after reset = %d %s", recorder.Code, recorder.Body.String())
	}
	if recorder := login("wrong-password"); recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("limit after reset = %d %s", recorder.Code, recorder.Body.String())
	}
}

// TestModelTokenRateAndConcurrencyRunBeforeBodyParsing 验证有效令牌保护先于媒体类型、正文和上游调用。
func TestModelTokenRateAndConcurrencyRunBeforeBodyParsing(t *testing.T) {
	// 两个公共模型端点必须保持相同的保护顺序和各自兼容错误信封。
	for _, path := range []string{"/v1/chat/completions", "/v1/responses"} {
		t.Run(path, func(t *testing.T) {
			fixture := newAuthFixture(t)
			created, err := fixture.apiTokens.Create(context.Background(), fixture.operator.ID, "security control", nil)
			if err != nil {
				t.Fatalf("create API token: %v", err)
			}
			controls := newTestAbuseControls(t, 100, 100, 100, 1, 10, 1)
			handler := handlerWithControls(fixture, controls)
			call := func() *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("sensitive prompt"))
				req.Header.Set("Authorization", "Bearer "+created.Plaintext)
				req.Header.Set("Content-Type", "text/plain")
				recorder := httptest.NewRecorder()
				handler.ServeHTTP(recorder, req)
				return recorder
			}

			// 首次请求通过限制器后因媒体类型失败，第二次直接命中令牌限速。
			if first := call(); first.Code != http.StatusUnsupportedMediaType {
				t.Fatalf("first response = %d %s", first.Code, first.Body.String())
			}
			if second := call(); second.Code != http.StatusTooManyRequests ||
				!strings.Contains(second.Body.String(), `"code":"rate_limit_exceeded"`) {
				t.Fatalf("rate response = %d %s", second.Code, second.Body.String())
			}

			// 新控制器预占同令牌许可，HTTP 请求应在正文解析前返回并发拒绝。
			controls = newTestAbuseControls(t, 100, 100, 100, 100, 10, 1)
			handler = handlerWithControls(fixture, controls)
			release, allowed := controls.AcquireModel(created.Token.ID)
			if !allowed {
				t.Fatal("manual concurrency permit was rejected")
			}
			defer release()
			if response := call(); response.Code != http.StatusTooManyRequests ||
				!strings.Contains(response.Body.String(), `"code":"concurrency_limit_exceeded"`) {
				t.Fatalf("concurrency response = %d %s", response.Code, response.Body.String())
			}
		})
	}
}

// TestAuditTrailAssociatesActorSubjectAndRequestID 验证管理写操作形成可查询且脱敏的审计事件。
func TestAuditTrailAssociatesActorSubjectAndRequestID(t *testing.T) {
	// Arrange：登录管理员并创建一个包含敏感密码输入的操作员。
	fixture := newAuthFixture(t)
	login := performLogin(t, fixture.handler, "admin@example.com", "administrator-password")
	secret := "new-user-sensitive-password"
	created := request(
		fixture.handler,
		http.MethodPost,
		"/api/v1/admin/users",
		`{"email":"audited@example.com","password":"`+secret+`","role":"operator"}`,
		login.AccessToken,
	)
	if created.Code != http.StatusCreated || len(created.Header().Get("X-Request-ID")) != 32 {
		t.Fatalf("create response = %d %s, request ID = %q", created.Code, created.Body.String(), created.Header().Get("X-Request-ID"))
	}

	// Act：通过管理员查询固定动作，读取本次创建事件。
	query := request(
		fixture.handler,
		http.MethodGet,
		"/api/v1/admin/audit-events?action=user.create&outcome=success&limit=10",
		"",
		login.AccessToken,
	)
	if query.Code != http.StatusOK {
		t.Fatalf("audit query = %d %s", query.Code, query.Body.String())
	}
	var response auditEventsResponse
	if err := json.NewDecoder(query.Body).Decode(&response); err != nil {
		t.Fatalf("decode audit query: %v", err)
	}

	// Assert：关联信息完整，审计序列化内容不包含密码、JWT 或邮箱正文输入。
	if len(response.Data) != 1 {
		t.Fatalf("audit events = %+v", response.Data)
	}
	event := response.Data[0]
	if event.RequestID != created.Header().Get("X-Request-ID") ||
		event.ActorUserID != fixture.admin.ID ||
		event.SubjectType != "user" || event.SubjectID == "" ||
		event.SourceIP != "192.0.2.1" || event.HTTPStatus != http.StatusCreated ||
		event.Action != audit.ActionUserCreate || event.Outcome != audit.OutcomeSuccess {
		t.Fatalf("audit event = %+v", event)
	}
	serialized, err := json.Marshal(event)
	if err != nil {
		t.Fatalf("marshal event: %v", err)
	}
	for _, forbidden := range []string{secret, login.AccessToken, "audited@example.com"} {
		if strings.Contains(string(serialized), forbidden) {
			t.Fatalf("audit event exposed sensitive value %q: %s", forbidden, serialized)
		}
	}
}

// TestAuditedRequestWhitelist 验证所有安全写操作使用精确方法和固定动作映射。
func TestAuditedRequestWhitelist(t *testing.T) {
	// tests 覆盖集合、成员和两种公共模型路径，包括状态接口的 PATCH 语义。
	tests := []struct {
		// method 是受支持的精确 HTTP 方法。
		method string
		// path 是不包含查询的精确请求路径。
		path string
		// action 是期望的固定审计动作。
		action audit.Action
	}{
		{http.MethodPost, "/api/v1/auth/login", audit.ActionLogin},
		{http.MethodPost, "/api/v1/admin/users", audit.ActionUserCreate},
		{http.MethodPatch, "/api/v1/admin/users/user-1/status", audit.ActionUserStatusUpdate},
		{http.MethodPost, "/api/v1/admin/api-tokens", audit.ActionAPITokenCreate},
		{http.MethodDelete, "/api/v1/admin/api-tokens/token-1", audit.ActionAPITokenRevoke},
		{http.MethodPut, "/api/v1/admin/api-tokens/token-1/quota", audit.ActionAPITokenQuotaUpdate},
		{http.MethodPost, "/api/v1/admin/channels", audit.ActionChannelCreate},
		{http.MethodPatch, "/api/v1/admin/channels/channel-1/status", audit.ActionChannelStatusUpdate},
		{http.MethodPut, "/api/v1/admin/channels/channel-1/credential", audit.ActionChannelCredentialRotate},
		{http.MethodPut, "/api/v1/admin/channels/channel-1/routing", audit.ActionChannelRoutingUpdate},
		{http.MethodPost, "/v1/chat/completions", audit.ActionChatCompletions},
		{http.MethodPost, "/v1/responses", audit.ActionResponses},
	}
	for _, test := range tests {
		action, _, _, ok := auditedRequest(test.method, test.path)
		if !ok || action != test.action {
			t.Errorf("auditedRequest(%s, %s) = %q, %t", test.method, test.path, action, ok)
		}
	}
	if _, _, _, ok := auditedRequest(http.MethodGet, "/api/v1/admin/audit-events"); ok {
		t.Fatal("audit read unexpectedly generated an audit action")
	}
}
