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
	"aster-gateway/internal/audit"
	"aster-gateway/internal/credential"
	"aster-gateway/internal/identity"
	"aster-gateway/internal/provider"
	"aster-gateway/internal/routing"
	"aster-gateway/internal/storage/sqlstore"
	openaiupstream "aster-gateway/internal/upstream/openai"
	"aster-gateway/internal/usage"
	"golang.org/x/crypto/bcrypt"
)

// authFixture 汇总认证和令牌 HTTP 集成测试所需的真实依赖。
type authFixture struct {
	// handler 是完整应用路由。
	handler http.Handler
	// service 是身份领域服务，测试可用于切换用户状态。
	service *identity.Service
	// apiTokens 是下游令牌服务。
	apiTokens *apitoken.Service
	// usage 是模型请求额度预留和结算服务。
	usage *usage.Service
	// router 是公共模型请求使用的测试路由服务。
	router *routing.Service
	// audit 是写入当前夹具数据库的审计服务。
	audit *audit.Service
	// database 是当前夹具独享的持久化仓储。
	database *sqlstore.Store
	// providerChannels 是上游服务商渠道服务。
	providerChannels *provider.Service
	// logs 收集完整应用结构化日志以验证凭据不泄露。
	logs *bytes.Buffer
	// admin 是测试管理员。
	admin identity.User
	// operator 是测试操作员。
	operator identity.User
}

// testRoutingTicketSource 为应用集成测试提供始终选择当前优先级首项的确定性票据。
type testRoutingTicketSource struct{}

// Uint64n 返回合法范围内的首张票据。
func (testRoutingTicketSource) Uint64n(upper uint64) (uint64, error) {
	// 1. 测试构造器只会传入经过校验的非零总权重。
	if upper == 0 {
		return 0, fmt.Errorf("test routing ticket upper bound is zero")
	}
	return 0, nil
}

// unavailableTestChatAdapter 为 OpenAI 专属夹具占位未配置的其他服务商。
type unavailableTestChatAdapter struct{}

// Complete 对未配置服务商返回固定不可用错误。
func (unavailableTestChatAdapter) Complete(
	context.Context,
	provider.ResolvedChannel,
	routing.ChatRequest,
) ([]byte, error) {
	// 1. OpenAI 专属夹具不应向其他服务商发起任何网络请求。
	return nil, &routing.Error{Kind: routing.ErrUnavailable}
}

// OpenStream 对未配置服务商返回固定不可用错误。
func (unavailableTestChatAdapter) OpenStream(
	context.Context,
	provider.ResolvedChannel,
	routing.ChatRequest,
) (routing.UpstreamStream, error) {
	// 1. OpenAI 专属夹具不创建其他协议的测试流。
	return nil, &routing.Error{Kind: routing.ErrUnavailable}
}

// testRouterFactory 在真实渠道服务建立后创建当前测试需要的路由服务。
type testRouterFactory func(*provider.Service) *routing.Service

// newAuthFixture 创建内存 SQLite、真实领域服务和完整 HTTP Handler。
func newAuthFixture(t *testing.T) authFixture {
	// 标记为测试辅助函数，使依赖初始化失败定位到具体测试。
	t.Helper()
	openAIClient, err := openaiupstream.NewClient(
		openaiupstream.NewHTTPClient(time.Second),
		"aster-gateway/test",
	)
	if err != nil {
		t.Fatalf("new OpenAI client: %v", err)
	}
	return newAuthFixtureWithOpenAI(t, openAIClient)
}

// newAuthFixtureWithOpenAI 创建注入指定 OpenAI 客户端的完整认证夹具。
func newAuthFixtureWithOpenAI(t *testing.T, openAIClient *openaiupstream.Client) authFixture {
	// 默认不设置真实连接写时限，只有专门的网络测试显式覆盖该边界。
	return newAuthFixtureWithOpenAIAndWriteTimeout(t, openAIClient, 0)
}

// newAuthFixtureWithOpenAIAndWriteTimeout 创建可控制单次响应写入时限的完整认证夹具。
func newAuthFixtureWithOpenAIAndWriteTimeout(
	t *testing.T,
	openAIClient *openaiupstream.Client,
	writeTimeout time.Duration,
) authFixture {
	// 1. 默认夹具只启用 OpenAI 适配器，同时保留完整多渠道路由行为。
	return newAuthFixtureWithRouterFactory(
		t,
		openAIClient,
		writeTimeout,
		func(providerChannels *provider.Service) *routing.Service {
			return newOpenAIOnlyTestRouter(t, providerChannels, openAIClient)
		},
	)
}

// newAuthFixtureWithRouterFactory 创建可注入完整多协议路由服务的认证夹具。
func newAuthFixtureWithRouterFactory(
	t *testing.T,
	openAIClient *openaiupstream.Client,
	writeTimeout time.Duration,
	routerFactory testRouterFactory,
) authFixture {
	// 标记为测试辅助函数，使依赖初始化失败定位到具体测试。
	t.Helper()
	// 1. 创建并迁移每个测试独享的内存数据库。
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
	// 2. 使用低测试成本构造密码、JWT 和下游令牌服务。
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
	usageService, err := usage.NewService(database, usage.Options{ReservationTTL: 15 * time.Minute})
	if err != nil {
		t.Fatalf("new usage service: %v", err)
	}
	auditService, err := audit.NewService(database, audit.Options{})
	if err != nil {
		t.Fatalf("new audit service: %v", err)
	}
	protector, err := credential.New([]byte("0123456789abcdef0123456789abcdef"), nil)
	if err != nil {
		t.Fatalf("new credential cipher: %v", err)
	}
	providerChannels, err := provider.NewServiceWithOptions(
		database,
		protector,
		provider.Options{AllowPrivateBaseURLs: true},
	)
	if err != nil {
		t.Fatalf("new provider channel service: %v", err)
	}
	// 3. 在渠道服务就绪后构造与当前测试协议集合匹配的路由服务。
	if routerFactory == nil {
		t.Fatal("test router factory is nil")
	}
	router := routerFactory(providerChannels)
	if router == nil {
		t.Fatal("test router is nil")
	}

	// 4. 幂等引导管理员并创建一个操作员。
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

	// 5. 注入真实服务并返回可复用测试夹具。
	logs := &bytes.Buffer{}
	logger := slog.New(slog.NewJSONHandler(logs, nil))
	handler := NewHandler(Dependencies{
		Info:             Info{Service: "aster-gateway", Version: "test"},
		Logger:           logger,
		Readiness:        database,
		Identity:         service,
		APITokens:        apiTokens,
		Usage:            usageService,
		Audit:            auditService,
		ProviderChannels: providerChannels,
		OpenAI:           openAIClient,
		Router:           router,
		WriteTimeout:     writeTimeout,
	})
	return authFixture{
		handler:          handler,
		service:          service,
		apiTokens:        apiTokens,
		usage:            usageService,
		router:           router,
		audit:            auditService,
		database:         database,
		providerChannels: providerChannels,
		logs:             logs,
		admin:            admin,
		operator:         operator,
	}
}

// newOpenAIOnlyTestRouter 使用指定 OpenAI 客户端构造应用测试默认路由服务。
func newOpenAIOnlyTestRouter(
	t *testing.T,
	providerChannels *provider.Service,
	openAIClient *openaiupstream.Client,
) *routing.Service {
	// 1. OpenAI 聊天与 Responses 使用同一个经过测试定制的客户端。
	t.Helper()
	openAIAdapter, err := routing.NewOpenAIAdapter(openAIClient)
	if err != nil {
		t.Fatalf("new OpenAI routing adapter: %v", err)
	}
	responseAdapter, err := routing.NewOpenAIResponseAdapter(openAIClient)
	if err != nil {
		t.Fatalf("new OpenAI response adapter: %v", err)
	}

	// 2. 未配置协议使用不会访问网络的固定占位适配器。
	unavailableAdapter := unavailableTestChatAdapter{}
	return newTestRoutingService(
		t,
		providerChannels,
		openAIAdapter,
		unavailableAdapter,
		unavailableAdapter,
		responseAdapter,
	)
}

// newTestRoutingService 使用确定性选择器构造完整应用测试路由服务。
func newTestRoutingService(
	t *testing.T,
	providerChannels *provider.Service,
	openAIAdapter routing.ChatAdapter,
	anthropicAdapter routing.ChatAdapter,
	geminiAdapter routing.ChatAdapter,
	responseAdapter routing.ResponseAdapter,
) *routing.Service {
	// 1. 固定票据使相同优先级测试结果可重复，同时仍执行真实加权选择代码。
	t.Helper()
	selector, err := routing.NewSelector(testRoutingTicketSource{})
	if err != nil {
		t.Fatalf("new routing selector: %v", err)
	}
	circuit, err := routing.NewCircuitBreaker(routing.CircuitOptions{
		FailureThreshold:  3,
		OpenDuration:      time.Second,
		RateLimitDuration: time.Second,
	})
	if err != nil {
		t.Fatalf("new routing circuit breaker: %v", err)
	}

	// 2. 两次尝试覆盖主要渠道失败后切换备用渠道的应用契约。
	router, err := routing.NewService(routing.ServiceOptions{
		Channels:     providerChannels,
		Selector:     selector,
		Circuit:      circuit,
		OpenAI:       openAIAdapter,
		Anthropic:    anthropicAdapter,
		Gemini:       geminiAdapter,
		Responses:    responseAdapter,
		MaxAttempts:  2,
		TotalTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("new routing service: %v", err)
	}
	return router
}

// TestLoginAndCurrentUser 验证登录成功、JWT 返回和当前用户接口脱敏。
func TestLoginAndCurrentUser(t *testing.T) {
	// Arrange / Act：以管理员凭据登录。
	fixture := newAuthFixture(t)
	login := performLogin(t, fixture.handler, " ADMIN@example.com ", "administrator-password")
	if login.TokenType != "Bearer" || login.AccessToken == "" || login.ExpiresIn != 3600 {
		t.Fatalf("unexpected login response: %+v", login)
	}
	if login.User.ID != fixture.admin.ID || login.User.PasswordHash != "" {
		t.Fatalf("unexpected login user: %+v", login.User)
	}

	// Act / Assert：使用 JWT 访问当前用户接口。
	recorder := request(fixture.handler, http.MethodGet, "/api/v1/auth/me", "", login.AccessToken)
	if recorder.Code != http.StatusOK || strings.Contains(recorder.Body.String(), "password") {
		t.Fatalf("me response = %d %s", recorder.Code, recorder.Body.String())
	}
}

// TestLoginFailureDoesNotRevealAccountState 验证不存在、密码错误和禁用用户响应一致。
func TestLoginFailureDoesNotRevealAccountState(t *testing.T) {
	// Arrange：创建包含启用用户的真实认证环境。
	fixture := newAuthFixture(t)
	// Act / Assert：不存在用户和错误密码都返回相同错误。
	for _, body := range []string{
		`{"email":"missing@example.com","password":"wrong-password-value"}`,
		`{"email":"admin@example.com","password":"wrong-password-value"}`,
	} {
		recorder := request(fixture.handler, http.MethodPost, "/api/v1/auth/login", body, "")
		if recorder.Code != http.StatusUnauthorized || !strings.Contains(recorder.Body.String(), `"code":"invalid_credentials"`) {
			t.Fatalf("login response = %d %s", recorder.Code, recorder.Body.String())
		}
	}
	// Act：禁用操作员后使用原正确密码登录。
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

// TestAdminUserManagementAndRBAC 验证管理员用户管理和操作员越权拒绝。
func TestAdminUserManagementAndRBAC(t *testing.T) {
	// Arrange：分别获取管理员和操作员 JWT。
	fixture := newAuthFixture(t)
	adminToken := performLogin(t, fixture.handler, "admin@example.com", "administrator-password").AccessToken
	operatorToken := performLogin(t, fixture.handler, "operator@example.com", "operator-password").AccessToken

	// Assert：操作员不能读取管理员用户列表。
	forbidden := request(fixture.handler, http.MethodGet, "/api/v1/admin/users", "", operatorToken)
	if forbidden.Code != http.StatusForbidden || !strings.Contains(forbidden.Body.String(), `"code":"forbidden"`) {
		t.Fatalf("operator list response = %d %s", forbidden.Code, forbidden.Body.String())
	}

	// Act / Assert：管理员可以创建新操作员且响应不含密码。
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

	// Act / Assert：管理员列表包含新用户且不含密码。
	list := request(fixture.handler, http.MethodGet, "/api/v1/admin/users", "", adminToken)
	if list.Code != http.StatusOK || strings.Contains(list.Body.String(), "password") {
		t.Fatalf("list response = %d %s", list.Code, list.Body.String())
	}
	var payload usersResponse
	if err := json.NewDecoder(list.Body).Decode(&payload); err != nil || len(payload.Data) != 3 {
		t.Fatalf("list payload = %+v, %v", payload, err)
	}

	// Assert：重复邮箱返回稳定冲突错误。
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

// TestAdminUserStatusManagement 验证用户启停接口的权限、自我保护、错误契约和审计关联。
func TestAdminUserStatusManagement(t *testing.T) {
	// Arrange：准备管理员与操作员的有效 JWT，以及固定状态成员路径。
	fixture := newAuthFixture(t)
	adminToken := performLogin(t, fixture.handler, "admin@example.com", "administrator-password").AccessToken
	operatorToken := performLogin(t, fixture.handler, "operator@example.com", "operator-password").AccessToken
	statusPath := "/api/v1/admin/users/" + fixture.operator.ID + "/status"

	// Assert：普通操作员不能管理用户状态。
	forbidden := request(fixture.handler, http.MethodPatch, statusPath, `{"status":"disabled"}`, operatorToken)
	if forbidden.Code != http.StatusForbidden || !strings.Contains(forbidden.Body.String(), `"code":"forbidden"`) {
		t.Fatalf("operator status response = %d %s", forbidden.Code, forbidden.Body.String())
	}

	// Assert：当前管理员不能停用自己的会话身份。
	selfPath := "/api/v1/admin/users/" + fixture.admin.ID + "/status"
	selfDisabled := request(fixture.handler, http.MethodPatch, selfPath, `{"status":"disabled"}`, adminToken)
	if selfDisabled.Code != http.StatusConflict ||
		!strings.Contains(selfDisabled.Body.String(), `"code":"cannot_disable_current_user"`) {
		t.Fatalf("self disable response = %d %s", selfDisabled.Code, selfDisabled.Body.String())
	}

	// Assert：非法状态、未知字段、错误方法、未知路径和缺失用户使用稳定错误。
	invalidStatus := request(fixture.handler, http.MethodPatch, statusPath, `{"status":"pending"}`, adminToken)
	if invalidStatus.Code != http.StatusBadRequest || !strings.Contains(invalidStatus.Body.String(), `"code":"invalid_request"`) {
		t.Fatalf("invalid status response = %d %s", invalidStatus.Code, invalidStatus.Body.String())
	}
	unknownField := request(fixture.handler, http.MethodPatch, statusPath, `{"status":"active","extra":true}`, adminToken)
	if unknownField.Code != http.StatusBadRequest {
		t.Fatalf("unknown field response = %d %s", unknownField.Code, unknownField.Body.String())
	}
	wrongMethod := request(fixture.handler, http.MethodPut, statusPath, `{"status":"disabled"}`, adminToken)
	if wrongMethod.Code != http.StatusMethodNotAllowed || wrongMethod.Header().Get("Allow") != http.MethodPatch {
		t.Fatalf("wrong method response = %d, allow %q", wrongMethod.Code, wrongMethod.Header().Get("Allow"))
	}
	unknownPath := request(fixture.handler, http.MethodPatch, "/api/v1/admin/users/"+fixture.operator.ID+"/role", `{"status":"disabled"}`, adminToken)
	if unknownPath.Code != http.StatusNotFound || !strings.Contains(unknownPath.Body.String(), `"code":"user_not_found"`) {
		t.Fatalf("unknown path response = %d %s", unknownPath.Code, unknownPath.Body.String())
	}
	missingUser := request(fixture.handler, http.MethodPatch, "/api/v1/admin/users/missing/status", `{"status":"disabled"}`, adminToken)
	if missingUser.Code != http.StatusNotFound || !strings.Contains(missingUser.Body.String(), `"code":"user_not_found"`) {
		t.Fatalf("missing user response = %d %s", missingUser.Code, missingUser.Body.String())
	}

	// Act：管理员停用操作员并读取最新公开实体。
	disabled := request(fixture.handler, http.MethodPatch, statusPath, `{"status":"disabled"}`, adminToken)
	var disabledResponse userResponse
	if disabled.Code != http.StatusOK || json.NewDecoder(disabled.Body).Decode(&disabledResponse) != nil ||
		disabledResponse.User.ID != fixture.operator.ID || disabledResponse.User.Status != identity.StatusDisabled ||
		disabledResponse.User.PasswordHash != "" {
		t.Fatalf("disable response = %d %s", disabled.Code, disabled.Body.String())
	}

	// Assert：停用立即使操作员已有 JWT 失效，并形成关联用户主体的审计事件。
	staleToken := request(fixture.handler, http.MethodGet, "/api/v1/auth/me", "", operatorToken)
	if staleToken.Code != http.StatusUnauthorized {
		t.Fatalf("disabled operator token response = %d %s", staleToken.Code, staleToken.Body.String())
	}
	auditQuery := request(
		fixture.handler,
		http.MethodGet,
		"/api/v1/admin/audit-events?action=user.status.update&outcome=success&limit=10",
		"",
		adminToken,
	)
	var auditResponse auditEventsResponse
	if auditQuery.Code != http.StatusOK || json.NewDecoder(auditQuery.Body).Decode(&auditResponse) != nil ||
		len(auditResponse.Data) != 1 || auditResponse.Data[0].SubjectType != "user" ||
		auditResponse.Data[0].SubjectID != fixture.operator.ID {
		t.Fatalf("status audit response = %d %+v", auditQuery.Code, auditResponse.Data)
	}

	// Act / Assert：管理员可以重新启用该用户。
	active := request(fixture.handler, http.MethodPatch, statusPath, `{"status":"active"}`, adminToken)
	var activeResponse userResponse
	if active.Code != http.StatusOK || json.NewDecoder(active.Body).Decode(&activeResponse) != nil ||
		activeResponse.User.Status != identity.StatusActive {
		t.Fatalf("enable response = %d %s", active.Code, active.Body.String())
	}
}

// TestDisabledUserTokenStopsWorking 验证用户禁用后已经签发的 JWT 立即失效。
func TestDisabledUserTokenStopsWorking(t *testing.T) {
	// Arrange：为启用操作员签发 JWT，然后禁用该用户。
	fixture := newAuthFixture(t)
	token := performLogin(t, fixture.handler, "operator@example.com", "operator-password").AccessToken
	if _, err := fixture.service.SetUserStatus(context.Background(), fixture.operator.ID, identity.StatusDisabled); err != nil {
		t.Fatalf("disable operator: %v", err)
	}
	// Act / Assert：旧 JWT 访问当前用户接口得到统一 401。
	recorder := request(fixture.handler, http.MethodGet, "/api/v1/auth/me", "", token)
	if recorder.Code != http.StatusUnauthorized || !strings.Contains(recorder.Body.String(), `"code":"unauthorized"`) {
		t.Fatalf("me response = %d %s", recorder.Code, recorder.Body.String())
	}
}

// TestAuthRejectsMissingTokenAndUnknownJSONFields 验证缺少认证和严格 JSON 解码。
func TestAuthRejectsMissingTokenAndUnknownJSONFields(t *testing.T) {
	// Arrange：创建完整认证夹具。
	fixture := newAuthFixture(t)
	// Act / Assert：缺少 Authorization 头时返回 401。
	missing := request(fixture.handler, http.MethodGet, "/api/v1/auth/me", "", "")
	if missing.Code != http.StatusUnauthorized {
		t.Fatalf("missing token response = %d %s", missing.Code, missing.Body.String())
	}
	// Act / Assert：登录请求包含未知字段时返回 400。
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

// performLogin 执行测试登录并解码成功响应。
func performLogin(t *testing.T, handler http.Handler, email, password string) loginResponse {
	// 标记为测试辅助函数，使登录失败定位到调用测试。
	t.Helper()
	// 1. 把输入凭据编码为请求 JSON。
	body, err := json.Marshal(loginRequest{Email: email, Password: password})
	if err != nil {
		t.Fatalf("marshal login: %v", err)
	}
	// 2. 发送登录请求并要求成功状态。
	recorder := request(handler, http.MethodPost, "/api/v1/auth/login", string(body), "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("login response = %d %s", recorder.Code, recorder.Body.String())
	}
	// 3. 解码并返回调用方需要的访问令牌。
	var response loginResponse
	if err := json.NewDecoder(recorder.Body).Decode(&response); err != nil {
		t.Fatalf("decode login: %v", err)
	}
	return response
}

// request 构造并执行一个可选携带 Bearer JWT 的内存 HTTP 请求。
func request(handler http.Handler, method, path, body, token string) *httptest.ResponseRecorder {
	// 1. 创建请求体和 httptest 请求。
	var reader *strings.Reader
	reader = strings.NewReader(body)
	req := httptest.NewRequest(method, path, reader)
	// 2. 非空正文按管理接口契约声明 JSON；空正文保持无媒体类型。
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	// 3. 仅在提供令牌时设置 Authorization 头。
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	// 4. 执行处理器并返回完整响应记录。
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	return recorder
}

// Assert：登录响应字段和用户脱敏正确。
// Assert：禁用状态同样映射为统一凭据错误。
