package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"aster-gateway/internal/provider"
	openaiupstream "aster-gateway/internal/upstream/openai"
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
		created.Priority != 100 ||
		created.Weight != 100 ||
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

// TestAdminUpdatesProviderChannelRouting 验证完整路由配置更新、权限和输入边界。
func TestAdminUpdatesProviderChannelRouting(t *testing.T) {
	// 1. 管理员创建显式零优先级的启用渠道，并保留测试凭据用于泄露检查。
	fixture := newAuthFixture(t)
	adminToken := performLogin(t, fixture.handler, "admin@example.com", "administrator-password").AccessToken
	operatorToken := performLogin(t, fixture.handler, "operator@example.com", "operator-password").AccessToken
	credential := "test-provider-routing-secret"
	createBody := fmt.Sprintf(
		`{"name":"Routed","provider":"openai","base_url":"https://api.openai.com/v1","credential":%q,"status":"active","priority":0,"weight":250}`,
		credential,
	)
	createdRecorder := request(
		fixture.handler,
		http.MethodPost,
		"/api/v1/admin/channels",
		createBody,
		adminToken,
	)
	if createdRecorder.Code != http.StatusCreated {
		t.Fatalf("create response = %d %s", createdRecorder.Code, createdRecorder.Body.String())
	}
	var created provider.Channel
	if err := json.NewDecoder(createdRecorder.Body).Decode(&created); err != nil {
		t.Fatalf("decode created channel: %v", err)
	}
	if created.Priority != 0 || created.Weight != 250 {
		t.Fatalf("created routing = %d/%d", created.Priority, created.Weight)
	}
	routingPath := "/api/v1/admin/channels/" + created.ID + "/routing"

	// 2. PUT 必须一次性更新优先级和权重并返回公开渠道实体。
	updatedRecorder := request(
		fixture.handler,
		http.MethodPut,
		routingPath,
		`{"priority":20,"weight":300}`,
		adminToken,
	)
	if updatedRecorder.Code != http.StatusOK ||
		updatedRecorder.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("update response = %d %s", updatedRecorder.Code, updatedRecorder.Body.String())
	}
	var updated provider.Channel
	if err := json.NewDecoder(updatedRecorder.Body).Decode(&updated); err != nil {
		t.Fatalf("decode updated channel: %v", err)
	}
	if updated.ID != created.ID ||
		updated.Priority != 20 ||
		updated.Weight != 300 ||
		updated.Status != created.Status ||
		updated.Name != created.Name ||
		updated.EncryptedCredential != "" {
		t.Fatalf("updated channel = %+v", updated)
	}
	resolved, err := fixture.providerChannels.Resolve(context.Background(), created.ID)
	if err != nil || resolved.Credential != credential {
		t.Fatalf("Resolve() = %+v, %v", resolved.Channel, err)
	}
	assertProviderCredentialAbsent(
		t,
		createdRecorder.Body.String()+updatedRecorder.Body.String(),
		fixture.logs.String(),
		credential,
	)

	// 3. 相同 PUT 可以幂等重放，且不会改变返回配置。
	repeated := request(
		fixture.handler,
		http.MethodPut,
		routingPath,
		`{"priority":20,"weight":300}`,
		adminToken,
	)
	if repeated.Code != http.StatusOK ||
		!strings.Contains(repeated.Body.String(), `"priority":20`) ||
		!strings.Contains(repeated.Body.String(), `"weight":300`) {
		t.Fatalf("repeated response = %d %s", repeated.Code, repeated.Body.String())
	}

	// 4. 缺失字段、非整数和越界值必须返回固定输入错误。
	for _, body := range []string{
		`{"priority":20}`,
		`{"weight":300}`,
		`{"priority":1.5,"weight":300}`,
		`{"priority":-1,"weight":300}`,
		`{"priority":20,"weight":0}`,
		`{"priority":20,"weight":1001}`,
	} {
		recorder := request(fixture.handler, http.MethodPut, routingPath, body, adminToken)
		if recorder.Code != http.StatusBadRequest ||
			!strings.Contains(recorder.Body.String(), `"code":"invalid_request"`) {
			t.Fatalf("invalid routing response = %d %s", recorder.Code, recorder.Body.String())
		}
	}

	// 5. 非法或不存在 ID 使用 404，操作员在领域服务前被 RBAC 拒绝。
	for _, path := range []string{
		"/api/v1/admin/channels/not-an-id/routing",
		"/api/v1/admin/channels/ffeeddccbbaa99887766554433221100/routing",
	} {
		recorder := request(
			fixture.handler,
			http.MethodPut,
			path,
			`{"priority":20,"weight":300}`,
			adminToken,
		)
		if recorder.Code != http.StatusNotFound ||
			!strings.Contains(recorder.Body.String(), `"code":"channel_not_found"`) {
			t.Fatalf("not found response = %d %s", recorder.Code, recorder.Body.String())
		}
	}
	forbidden := request(
		fixture.handler,
		http.MethodPut,
		routingPath,
		`{"priority":20,"weight":300}`,
		operatorToken,
	)
	if forbidden.Code != http.StatusForbidden ||
		!strings.Contains(forbidden.Body.String(), `"code":"forbidden"`) {
		t.Fatalf("forbidden response = %d %s", forbidden.Code, forbidden.Body.String())
	}
}

// TestOperatorCannotManageProviderChannels 验证 operator 不能读取或创建渠道。
func TestOperatorCannotManageProviderChannels(t *testing.T) {
	// Arrange：登录操作员并准备合法请求。
	fixture := newAuthFixture(t)
	operatorToken := performLogin(t, fixture.handler, "operator@example.com", "operator-password").AccessToken
	body := `{"name":"forbidden","provider":"openai","base_url":"https://api.openai.com/v1","credential":"test-provider-secret"}`

	// Act / Assert：列表和创建都在领域服务前被 RBAC 拒绝。
	for _, candidate := range []struct {
		// method 是待验证的管理请求方法。
		method string
		// path 是集合或模型发现管理路径。
		path string
		// body 是创建请求使用的可选 JSON。
		body string
	}{
		{method: http.MethodGet, path: "/api/v1/admin/channels"},
		{method: http.MethodPost, path: "/api/v1/admin/channels", body: body},
		{method: http.MethodGet, path: "/api/v1/admin/channels/00112233445566778899aabbccddeeff/models"},
	} {
		recorder := request(fixture.handler, candidate.method, candidate.path, candidate.body, operatorToken)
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
		if recorder.Code != http.StatusBadRequest ||
			recorder.Header().Get("Cache-Control") != "no-store" ||
			!strings.Contains(recorder.Body.String(), `"code":"invalid_request"`) {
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
	if notFound.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("not found Cache-Control = %q", notFound.Header().Get("Cache-Control"))
	}
}

// TestAdminDiscoversOpenAIModels 验证禁用检查、官方请求和安全模型响应。
func TestAdminDiscoversOpenAIModels(t *testing.T) {
	// Arrange：启动 TLS 模拟上游并注入信任其证书的客户端。
	credential := "test-openai-model-discovery-key"
	var calls atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodGet ||
			r.URL.Path != "/v1/models" ||
			r.Header.Get("Authorization") != "Bearer "+credential ||
			r.Header.Get("Accept") != "application/json" {
			t.Errorf("unexpected upstream request: %s %s %+v", r.Method, r.URL.String(), r.Header)
		}
		_, _ = w.Write([]byte(`{
			"object":"list",
			"data":[
				{"id":"model-z","object":"model","created":2,"owned_by":"openai"},
				{"id":"model-a","object":"model","created":1,"owned_by":"openai"}
			]
		}`))
	}))
	t.Cleanup(upstream.Close)
	openAIClient, err := openaiupstream.NewClient(upstream.Client(), "aster-gateway/test")
	if err != nil {
		t.Fatalf("openai.NewClient() error = %v", err)
	}
	fixture := newAuthFixtureWithOpenAI(t, openAIClient)
	adminToken := performLogin(t, fixture.handler, "admin@example.com", "administrator-password").AccessToken
	createBody := fmt.Sprintf(
		`{"name":"Discovery","provider":"openai","base_url":%q,"credential":%q}`,
		upstream.URL+"/v1",
		credential,
	)
	createdRecorder := request(fixture.handler, http.MethodPost, "/api/v1/admin/channels", createBody, adminToken)
	if createdRecorder.Code != http.StatusCreated {
		t.Fatalf("create response = %d %s", createdRecorder.Code, createdRecorder.Body.String())
	}
	var channel provider.Channel
	if err := json.NewDecoder(createdRecorder.Body).Decode(&channel); err != nil {
		t.Fatalf("decode channel: %v", err)
	}
	modelsPath := "/api/v1/admin/channels/" + channel.ID + "/models"

	// Act / Assert：禁用渠道在网络调用前返回 409。
	disabled := request(fixture.handler, http.MethodGet, modelsPath, "", adminToken)
	if disabled.Code != http.StatusConflict ||
		disabled.Header().Get("Cache-Control") != "no-store" ||
		!strings.Contains(disabled.Body.String(), `"code":"channel_disabled"`) ||
		calls.Load() != 0 {
		t.Fatalf("disabled response = %d %s, calls = %d", disabled.Code, disabled.Body.String(), calls.Load())
	}

	// Act：启用后实时发现模型。
	statusPath := "/api/v1/admin/channels/" + channel.ID + "/status"
	if enabled := request(fixture.handler, http.MethodPatch, statusPath, `{"status":"active"}`, adminToken); enabled.Code != http.StatusOK {
		t.Fatalf("enable response = %d %s", enabled.Code, enabled.Body.String())
	}
	discovered := request(fixture.handler, http.MethodGet, modelsPath, "", adminToken)

	// Assert：响应禁止缓存、模型稳定排序且所有表面均不泄露凭据。
	if discovered.Code != http.StatusOK ||
		discovered.Header().Get("Cache-Control") != "no-store" ||
		!strings.Contains(discovered.Body.String(), `"channel_id":"`+channel.ID+`"`) {
		t.Fatalf("models response = %d %s", discovered.Code, discovered.Body.String())
	}
	var payload providerModelsResponse
	if err := json.NewDecoder(discovered.Body).Decode(&payload); err != nil {
		t.Fatalf("decode models response: %v", err)
	}
	if len(payload.Data) != 2 || payload.Data[0].ID != "model-a" || payload.Data[1].ID != "model-z" {
		t.Fatalf("models payload = %+v", payload)
	}
	assertProviderCredentialAbsent(t, discovered.Body.String(), fixture.logs.String(), credential)
}

// TestAnthropicModelDiscoveryIsRejectedBeforeUpstream 验证 Anthropic 渠道不会进入 OpenAI 模型发现客户端。
func TestAnthropicModelDiscoveryIsRejectedBeforeUpstream(t *testing.T) {
	// 1. 启动只记录调用次数的 TLS 上游；正确守卫下不会收到任何请求。
	var calls atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(w, "unexpected upstream request", http.StatusInternalServerError)
	}))
	t.Cleanup(upstream.Close)
	openAIClient, err := openaiupstream.NewClient(upstream.Client(), "aster-gateway/test")
	if err != nil {
		t.Fatalf("openai.NewClient() error = %v", err)
	}
	fixture := newAuthFixtureWithOpenAI(t, openAIClient)
	adminToken := performLogin(t, fixture.handler, "admin@example.com", "administrator-password").AccessToken

	// 2. 通过管理接口创建默认禁用的 Anthropic 渠道。
	firstCredential := "test-anthropic-model-secret-first"
	createBody := fmt.Sprintf(
		`{"name":"Anthropic primary","provider":"anthropic","base_url":%q,"credential":%q}`,
		upstream.URL+"/v1/",
		firstCredential,
	)
	createdRecorder := request(fixture.handler, http.MethodPost, "/api/v1/admin/channels", createBody, adminToken)
	if createdRecorder.Code != http.StatusCreated {
		t.Fatalf("create response = %d %s", createdRecorder.Code, createdRecorder.Body.String())
	}
	var channel provider.Channel
	if err := json.NewDecoder(createdRecorder.Body).Decode(&channel); err != nil {
		t.Fatalf("decode channel: %v", err)
	}
	if channel.Provider != provider.KindAnthropic ||
		channel.Status != provider.StatusDisabled ||
		channel.BaseURL != upstream.URL+"/v1" {
		t.Fatalf("created Anthropic channel = %+v", channel)
	}

	// 3. 启用渠道并轮换凭据，确认通用更新接口支持 Anthropic 类型。
	statusPath := "/api/v1/admin/channels/" + channel.ID + "/status"
	if enabled := request(fixture.handler, http.MethodPatch, statusPath, `{"status":"active"}`, adminToken); enabled.Code != http.StatusOK {
		t.Fatalf("enable response = %d %s", enabled.Code, enabled.Body.String())
	}
	secondCredential := "test-anthropic-model-secret-second"
	rotatePath := "/api/v1/admin/channels/" + channel.ID + "/credential"
	rotated := request(
		fixture.handler,
		http.MethodPut,
		rotatePath,
		fmt.Sprintf(`{"credential":%q}`, secondCredential),
		adminToken,
	)
	if rotated.Code != http.StatusNoContent {
		t.Fatalf("rotate response = %d %s", rotated.Code, rotated.Body.String())
	}
	resolved, err := fixture.providerChannels.ResolveForKind(context.Background(), channel.ID, provider.KindAnthropic)
	if err != nil || resolved.Credential != secondCredential {
		t.Fatalf("ResolveForKind() = %+v, %v", resolved.Channel, err)
	}

	// 4. 对 Anthropic 渠道调用当前模型发现操作。
	recorder := request(
		fixture.handler,
		http.MethodGet,
		"/api/v1/admin/channels/"+channel.ID+"/models",
		"",
		adminToken,
	)

	// 5. 公开响应必须固定、禁止缓存，并且不能包含任何渠道输入值。
	if recorder.Code != http.StatusConflict ||
		recorder.Header().Get("Cache-Control") != "no-store" ||
		!strings.Contains(recorder.Body.String(), `"code":"provider_operation_unsupported"`) ||
		!strings.Contains(recorder.Body.String(), `"message":"provider operation is not supported for this channel"`) {
		t.Fatalf("unsupported response = %d %s", recorder.Code, recorder.Body.String())
	}
	assertProviderCredentialAbsent(
		t,
		createdRecorder.Body.String()+rotated.Body.String()+recorder.Body.String(),
		fixture.logs.String(),
		firstCredential,
		secondCredential,
	)

	// 6. 协议守卫必须在 OpenAI 请求之前生效，Anthropic 凭据绝不能离开网关。
	if calls.Load() != 0 {
		t.Fatalf("OpenAI model discovery calls = %d, want 0", calls.Load())
	}
}

// TestGeminiModelDiscoveryIsRejectedBeforeCredentialDecryption 验证 Gemini 渠道保存、解析和模型发现协议守卫。
func TestGeminiModelDiscoveryIsRejectedBeforeCredentialDecryption(t *testing.T) {
	// 1. 启动只记录调用次数的 TLS 上游，并准备带 OpenAI 模型发现客户端的管理接口。
	var calls atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(w, "unexpected upstream request", http.StatusInternalServerError)
	}))
	t.Cleanup(upstream.Close)
	openAIClient, err := openaiupstream.NewClient(upstream.Client(), "aster-gateway/test")
	if err != nil {
		t.Fatalf("openai.NewClient() error = %v", err)
	}
	fixture := newAuthFixtureWithOpenAI(t, openAIClient)
	adminToken := performLogin(t, fixture.handler, "admin@example.com", "administrator-password").AccessToken

	// 2. 通过管理接口创建默认禁用的 Gemini 渠道，并检查公开字段已经规范化。
	geminiCredential := "test-gemini-model-secret"
	createBody := fmt.Sprintf(
		`{"name":"Gemini primary","provider":"gemini","base_url":%q,"credential":%q}`,
		upstream.URL+"/v1beta/",
		geminiCredential,
	)
	createdRecorder := request(fixture.handler, http.MethodPost, "/api/v1/admin/channels", createBody, adminToken)
	if createdRecorder.Code != http.StatusCreated {
		t.Fatalf("create response = %d %s", createdRecorder.Code, createdRecorder.Body.String())
	}
	var channel provider.Channel
	if err := json.NewDecoder(createdRecorder.Body).Decode(&channel); err != nil {
		t.Fatalf("decode channel: %v", err)
	}
	if channel.Provider != provider.KindGemini ||
		channel.Status != provider.StatusDisabled ||
		channel.BaseURL != upstream.URL+"/v1beta" {
		t.Fatalf("created Gemini channel = %+v", channel)
	}

	// 3. 启用渠道并用 Gemini 协议解析，确认通用渠道服务能够安全还原凭据。
	statusPath := "/api/v1/admin/channels/" + channel.ID + "/status"
	if enabled := request(fixture.handler, http.MethodPatch, statusPath, `{"status":"active"}`, adminToken); enabled.Code != http.StatusOK {
		t.Fatalf("enable response = %d %s", enabled.Code, enabled.Body.String())
	}
	resolved, err := fixture.providerChannels.ResolveForKind(context.Background(), channel.ID, provider.KindGemini)
	if err != nil || resolved.Credential != geminiCredential {
		t.Fatalf("ResolveForKind(gemini) = %+v, %v", resolved.Channel, err)
	}

	// 4. OpenAI 专属模型发现必须先检查协议，并返回既有的能力不支持契约。
	recorder := request(
		fixture.handler,
		http.MethodGet,
		"/api/v1/admin/channels/"+channel.ID+"/models",
		"",
		adminToken,
	)
	if recorder.Code != http.StatusConflict ||
		recorder.Header().Get("Cache-Control") != "no-store" ||
		!strings.Contains(recorder.Body.String(), `"code":"provider_operation_unsupported"`) ||
		!strings.Contains(recorder.Body.String(), `"message":"provider operation is not supported for this channel"`) {
		t.Fatalf("unsupported response = %d %s", recorder.Code, recorder.Body.String())
	}

	// 5. Gemini 凭据不得出现在任何公开响应或日志中，也不得被发送到 OpenAI 模型发现上游。
	assertProviderCredentialAbsent(
		t,
		createdRecorder.Body.String()+recorder.Body.String(),
		fixture.logs.String(),
		geminiCredential,
	)
	if calls.Load() != 0 {
		t.Fatalf("OpenAI model discovery calls = %d, want 0", calls.Load())
	}
}

// TestOpenAIModelDiscoveryErrorIsSanitized 验证上游认证错误映射和日志脱敏。
func TestOpenAIModelDiscoveryErrorIsSanitized(t *testing.T) {
	// Arrange：模拟包含敏感消息但带安全 request ID 的 401 上游。
	credential := "test-openai-invalid-key"
	upstreamMessage := "account-specific sensitive detail"
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("x-request-id", "req_safe-123")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"` + upstreamMessage + `","type":"invalid_request_error","code":"invalid_api_key"}}`))
	}))
	t.Cleanup(upstream.Close)
	openAIClient, err := openaiupstream.NewClient(upstream.Client(), "aster-gateway/test")
	if err != nil {
		t.Fatalf("openai.NewClient() error = %v", err)
	}
	fixture := newAuthFixtureWithOpenAI(t, openAIClient)
	adminToken := performLogin(t, fixture.handler, "admin@example.com", "administrator-password").AccessToken
	body := fmt.Sprintf(
		`{"name":"Rejected","provider":"openai","base_url":%q,"credential":%q,"status":"active"}`,
		upstream.URL,
		credential,
	)
	created := request(fixture.handler, http.MethodPost, "/api/v1/admin/channels", body, adminToken)
	var channel provider.Channel
	if created.Code != http.StatusCreated {
		t.Fatalf("create response = %d %s", created.Code, created.Body.String())
	}
	if err := json.NewDecoder(created.Body).Decode(&channel); err != nil {
		t.Fatalf("decode channel: %v", err)
	}

	// Act：请求模型发现。
	recorder := request(
		fixture.handler,
		http.MethodGet,
		"/api/v1/admin/channels/"+channel.ID+"/models",
		"",
		adminToken,
	)

	// Assert：公开响应固定，日志只保留安全诊断字段。
	if recorder.Code != http.StatusBadGateway ||
		recorder.Header().Get("Cache-Control") != "no-store" ||
		!strings.Contains(recorder.Body.String(), `"code":"provider_authentication_failed"`) {
		t.Fatalf("response = %d %s", recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(fixture.logs.String(), "req_safe-123") ||
		strings.Contains(fixture.logs.String(), upstreamMessage) ||
		strings.Contains(fixture.logs.String(), credential) ||
		strings.Contains(recorder.Body.String(), upstreamMessage) {
		t.Fatalf("unsafe logs or response: logs=%s response=%s", fixture.logs.String(), recorder.Body.String())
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
