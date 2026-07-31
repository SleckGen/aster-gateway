package app

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aster-gateway/internal/provider"
	"aster-gateway/internal/routing"
	anthropicupstream "aster-gateway/internal/upstream/anthropic"
	geminiupstream "aster-gateway/internal/upstream/gemini"
	openaiupstream "aster-gateway/internal/upstream/openai"
)

// TestChatCompletionRelayAuthenticatesAndPreservesContract 验证完整非流式转发链路。
func TestChatCompletionRelayAuthenticatesAndPreservesContract(t *testing.T) {
	// Arrange：模拟 TLS 上游并准备敏感 canary。
	providerCredential := "test-provider-chat-secret"
	promptCanary := "prompt-canary-never-log"
	toolArgumentCanary := "tool-argument-canary-never-log"
	var calls atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
			t.Errorf("upstream request = %s %s", r.Method, r.URL.String())
		}
		if r.Header.Get("Authorization") != "Bearer "+providerCredential ||
			r.Header.Get("Content-Type") != "application/json" ||
			r.Header.Get("Accept") != "application/json" ||
			r.Header.Get("X-Unsafe-Client-Header") != "" ||
			r.Header.Get("Cookie") != "" {
			t.Errorf("unsafe upstream headers: %+v", r.Header)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read upstream body: %v", err)
		}
		for _, expected := range []string{
			promptCanary,
			toolArgumentCanary,
			`"future_big_integer":9007199254740993`,
		} {
			if !strings.Contains(string(body), expected) {
				t.Errorf("upstream request lost %q: %s", expected, body)
			}
		}
		_, _ = w.Write([]byte(`{
			"id":"chatcmpl-test",
			"object":"chat.completion",
			"created":1,
			"model":"gpt-test",
			"choices":[{
				"index":0,
				"message":{
					"role":"assistant",
					"content":null,
					"tool_calls":[{"id":"call-1","type":"function","function":{"name":"lookup","arguments":"{\"ok\":true}"}}]
				},
				"finish_reason":"tool_calls"
			}],
			"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3,"future_details":{"cached":1}}
		}`))
	}))
	t.Cleanup(upstream.Close)
	openAIClient, err := openaiupstream.NewClient(upstream.Client(), "aster-gateway/test")
	if err != nil {
		t.Fatalf("openai.NewClient() error = %v", err)
	}
	fixture := newAuthFixtureWithOpenAI(t, openAIClient)
	apiToken := createChatAPIToken(t, fixture)
	createChatChannel(t, fixture, "Chat primary", upstream.URL+"/v1", providerCredential)
	requestBody := fmt.Sprintf(`{
		"model":"gpt-test",
		"messages":[{"role":"user","content":%q}],
		"tools":[{"type":"function","function":{"name":"lookup","description":%q,"parameters":{"type":"object"}}}],
		"future_big_integer":9007199254740993
	}`, promptCanary, toolArgumentCanary)

	// Act：携带下游 API Token 和不会被转发的客户端头调用网关。
	recorder := chatRequest(fixture.handler, http.MethodPost, requestBody, apiToken, "application/json")

	// Assert：返回完整工具和 usage 扩展字段，且响应禁止缓存。
	if recorder.Code != http.StatusOK ||
		recorder.Header().Get("Cache-Control") != "no-store" ||
		recorder.Header().Get("Content-Type") != "application/json; charset=utf-8" ||
		!strings.Contains(recorder.Body.String(), `"tool_calls"`) ||
		!strings.Contains(recorder.Body.String(), `"future_details"`) ||
		calls.Load() != 1 {
		t.Fatalf("response = %d %s, calls = %d", recorder.Code, recorder.Body.String(), calls.Load())
	}

	// Assert：API Token 最近使用时间已更新。
	tokens, err := fixture.apiTokens.List(context.Background(), fixture.operator.ID)
	if err != nil || len(tokens) != 1 || tokens[0].LastUsedAt == nil {
		t.Fatalf("API tokens = %+v, %v", tokens, err)
	}

	// Assert：响应和日志不包含下游令牌、上游凭据或请求内容。
	for _, forbidden := range []string{
		apiToken,
		providerCredential,
		promptCanary,
		toolArgumentCanary,
	} {
		if strings.Contains(recorder.Body.String(), forbidden) || strings.Contains(fixture.logs.String(), forbidden) {
			t.Fatalf("sensitive value leaked: %q, logs=%s", forbidden, fixture.logs.String())
		}
	}
}

// TestChatCompletionRoutesProviderModelPrefixes 验证服务商前缀会进入对应生产适配器并从实际上游模型名移除。
func TestChatCompletionRoutesProviderModelPrefixes(t *testing.T) {
	// tests 描述每个非 OpenAI 前缀对应的协议路径、凭据头和合法响应。
	tests := []struct {
		// name 是子测试名称。
		name string
		// kind 是渠道使用的服务商协议。
		kind provider.Kind
		// publicModel 是调用方发送的命名空间模型。
		publicModel string
		// basePath 是渠道配置保留的服务商 API 根路径。
		basePath string
		// wantPath 是适配器最终调用的原生路径。
		wantPath string
		// credentialHeader 是原生协议使用的认证头。
		credentialHeader string
		// upstreamResponse 是协议转换器接受的原生成功响应。
		upstreamResponse string
		// wantModel 是 OpenAI 兼容响应中的无前缀模型名。
		wantModel string
	}{
		{
			name:             "Anthropic",
			kind:             provider.KindAnthropic,
			publicModel:      "anthropic/claude-test",
			basePath:         "/v1",
			wantPath:         "/v1/messages",
			credentialHeader: "x-api-key",
			upstreamResponse: `{"id":"msg_app","type":"message","role":"assistant","content":[{"type":"text","text":"hello"}],"model":"claude-test","stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":2,"output_tokens":1}}`,
			wantModel:        "claude-test",
		},
		{
			name:             "Gemini",
			kind:             provider.KindGemini,
			publicModel:      "gemini/gemini-2.5-flash",
			basePath:         "/v1beta",
			wantPath:         "/v1beta/models/gemini-2.5-flash:generateContent",
			credentialHeader: "x-goog-api-key",
			upstreamResponse: `{"candidates":[{"content":{"parts":[{"text":"hello"}],"role":"model"},"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":1,"totalTokenCount":3},"modelVersion":"gemini-2.5-flash","responseId":"resp_app"}`,
			wantModel:        "gemini-2.5-flash",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// 1. 原生 TLS 上游验证协议路径、凭据头和已经移除前缀的模型。
			const providerCredential = "test-prefixed-provider-secret"
			var calls atomic.Int32
			upstream := httptest.NewTLSServer(http.HandlerFunc(func(
				w http.ResponseWriter,
				r *http.Request,
			) {
				calls.Add(1)
				if r.Method != http.MethodPost || r.URL.Path != test.wantPath {
					t.Errorf("upstream request = %s %s", r.Method, r.URL.String())
				}
				if r.Header.Get(test.credentialHeader) != providerCredential ||
					r.Header.Get("Authorization") != "" {
					t.Errorf("upstream authentication headers = %+v", r.Header)
				}
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read upstream request: %v", err)
				}
				if strings.Contains(string(body), test.publicModel) {
					t.Errorf("model prefix reached upstream body: %s", body)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, test.upstreamResponse)
			}))
			t.Cleanup(upstream.Close)

			// 2. 使用与生产相同的三协议客户端和适配器构造应用路由。
			openAIClient, err := openaiupstream.NewClient(
				upstream.Client(),
				"aster-gateway/test",
			)
			if err != nil {
				t.Fatalf("new OpenAI client: %v", err)
			}
			anthropicClient, err := anthropicupstream.NewClient(
				upstream.Client(),
				"aster-gateway/test",
			)
			if err != nil {
				t.Fatalf("new Anthropic client: %v", err)
			}
			anthropicStreamingClient, err := anthropicupstream.NewStreamingClientWithOptions(
				anthropicupstream.StreamingClientOptions{
					HTTPClient:  upstream.Client(),
					UserAgent:   "aster-gateway/test",
					OpenTimeout: time.Second,
					IdleTimeout: time.Second,
					MaxDuration: time.Minute,
				},
			)
			if err != nil {
				t.Fatalf("new Anthropic streaming client: %v", err)
			}
			geminiClient, err := geminiupstream.NewClient(
				upstream.Client(),
				"aster-gateway/test",
			)
			if err != nil {
				t.Fatalf("new Gemini client: %v", err)
			}
			geminiStreamingClient, err := geminiupstream.NewStreamingClientWithOptions(
				geminiupstream.StreamingClientOptions{
					HTTPClient:  upstream.Client(),
					UserAgent:   "aster-gateway/test",
					OpenTimeout: time.Second,
					IdleTimeout: time.Second,
					MaxDuration: time.Minute,
				},
			)
			if err != nil {
				t.Fatalf("new Gemini streaming client: %v", err)
			}

			fixture := newAuthFixtureWithRouterFactory(
				t,
				openAIClient,
				0,
				func(providerChannels *provider.Service) *routing.Service {
					// 3. 每种协议使用正式适配器，确保测试覆盖生产路由入口而非测试替身。
					openAIAdapter, adapterErr := routing.NewOpenAIAdapter(openAIClient)
					if adapterErr != nil {
						t.Fatalf("new OpenAI adapter: %v", adapterErr)
					}
					anthropicAdapter, adapterErr := routing.NewAnthropicAdapter(
						anthropicClient,
						anthropicStreamingClient,
					)
					if adapterErr != nil {
						t.Fatalf("new Anthropic adapter: %v", adapterErr)
					}
					geminiAdapter, adapterErr := routing.NewGeminiAdapter(
						geminiClient,
						geminiStreamingClient,
					)
					if adapterErr != nil {
						t.Fatalf("new Gemini adapter: %v", adapterErr)
					}
					responseAdapter, adapterErr := routing.NewOpenAIResponseAdapter(
						openAIClient,
					)
					if adapterErr != nil {
						t.Fatalf("new Responses adapter: %v", adapterErr)
					}
					return newTestRoutingService(
						t,
						providerChannels,
						openAIAdapter,
						anthropicAdapter,
						geminiAdapter,
						responseAdapter,
					)
				},
			)
			apiToken := createChatAPIToken(t, fixture)
			createProviderChannel(
				t,
				fixture,
				test.kind,
				test.name+" prefixed",
				upstream.URL+test.basePath,
				providerCredential,
				nil,
				nil,
			)

			// 4. 公共 OpenAI 兼容入口必须返回转换后的成功响应和无前缀模型。
			recorder := chatRequest(
				fixture.handler,
				http.MethodPost,
				fmt.Sprintf(
					`{"model":%q,"messages":[{"role":"user","content":"hello"}],"max_tokens":32}`,
					test.publicModel,
				),
				apiToken,
				"application/json",
			)
			if recorder.Code != http.StatusOK ||
				!strings.Contains(recorder.Body.String(), `"model":"`+test.wantModel+`"`) ||
				!strings.Contains(recorder.Body.String(), `"content":"hello"`) ||
				calls.Load() != 1 {
				t.Fatalf(
					"response = %d %s, calls = %d",
					recorder.Code,
					recorder.Body.String(),
					calls.Load(),
				)
			}
		})
	}
}

// TestChatCompletionRejectsInvalidRequestsBeforeUpstream 验证入口守卫不会产生上游调用。
func TestChatCompletionRejectsInvalidRequestsBeforeUpstream(t *testing.T) {
	// Arrange：上游只记录调用，所有测试请求都应在本地失败。
	var calls atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(upstream.Close)
	openAIClient, err := openaiupstream.NewClient(upstream.Client(), "aster-gateway/test")
	if err != nil {
		t.Fatalf("openai.NewClient() error = %v", err)
	}
	fixture := newAuthFixtureWithOpenAI(t, openAIClient)
	apiToken := createChatAPIToken(t, fixture)
	createChatChannel(t, fixture, "Chat primary", upstream.URL, "test-provider-chat-secret")

	// tests 描述方法、认证、媒体类型、协议和大小错误。
	tests := []struct {
		// name 是子测试名称。
		name string
		// method 是请求方法。
		method string
		// body 是请求正文。
		body string
		// token 是下游令牌。
		token string
		// contentType 是媒体类型。
		contentType string
		// status 是期望 HTTP 状态。
		status int
		// code 是期望公开错误码。
		code string
		// param 是期望保留的安全协议字段；空值表示不额外断言。
		param string
	}{
		{
			name: "method", method: http.MethodGet,
			body: "", token: apiToken, contentType: "application/json",
			status: http.StatusMethodNotAllowed, code: "method_not_allowed",
		},
		{
			name: "invalid token", method: http.MethodPost,
			body: `{"model":"m","messages":[{"role":"user"}]}`, token: "invalid", contentType: "application/json",
			status: http.StatusUnauthorized, code: "invalid_api_key",
		},
		{
			name: "content type", method: http.MethodPost,
			body: `{"model":"m","messages":[{"role":"user"}]}`, token: apiToken, contentType: "text/plain",
			status: http.StatusUnsupportedMediaType, code: "unsupported_media_type",
		},
		{
			name: "non-stream options", method: http.MethodPost,
			body: `{"model":"m","messages":[{"role":"user"}],"stream_options":{}}`, token: apiToken, contentType: "application/json; charset=utf-8",
			status: http.StatusBadRequest, code: "unsupported_value",
		},
		{
			name: "provider conversion", method: http.MethodPost,
			body:  `{"model":"anthropic/claude-test","messages":[{"role":"user","content":"hello"}],"max_tokens":32,"response_format":{"type":"json_object"}}`,
			token: apiToken, contentType: "application/json",
			status: http.StatusBadRequest, code: "unsupported_value", param: "response_format",
		},
		{
			name: "oversized", method: http.MethodPost,
			body:  strings.Repeat("x", int(openaiupstream.MaxChatCompletionRequestBytes)+1),
			token: apiToken, contentType: "application/json",
			status: http.StatusRequestEntityTooLarge, code: "request_too_large",
		},
	}

	// 逐项执行并验证固定错误形状和 no-store。
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			recorder := chatRequest(
				fixture.handler,
				test.method,
				test.body,
				test.token,
				test.contentType,
			)
			if recorder.Code != test.status ||
				recorder.Header().Get("Cache-Control") != "no-store" ||
				!strings.Contains(recorder.Body.String(), `"code":"`+test.code+`"`) {
				t.Fatalf("response = %d %s", recorder.Code, recorder.Body.String())
			}
			if test.status == http.StatusMethodNotAllowed &&
				recorder.Header().Get("Allow") != http.MethodPost {
				t.Fatalf("Allow = %q", recorder.Header().Get("Allow"))
			}
			if test.status == http.StatusUnauthorized &&
				recorder.Header().Get("WWW-Authenticate") != "Bearer" {
				t.Fatalf("WWW-Authenticate = %q", recorder.Header().Get("WWW-Authenticate"))
			}
			if test.param != "" &&
				!strings.Contains(recorder.Body.String(), `"param":"`+test.param+`"`) {
				t.Fatalf("response did not preserve safe param: %s", recorder.Body.String())
			}
		})
	}
	if calls.Load() != 0 {
		t.Fatalf("invalid requests reached upstream %d times", calls.Load())
	}
}

// TestChatCompletionReturnsUnavailableWithoutChannelsAndFailsOver 验证无渠道返回 503，多个渠道按优先级确定性故障转移。
func TestChatCompletionReturnsUnavailableWithoutChannelsAndFailsOver(t *testing.T) {
	// 1. 同一 TLS 上游按渠道路径模拟主渠道失败和备用渠道成功。
	var primaryCalls atomic.Int32
	var secondaryCalls atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/primary/v1/chat/completions":
			primaryCalls.Add(1)
			http.Error(w, "primary unavailable", http.StatusInternalServerError)
		case "/secondary/v1/chat/completions":
			secondaryCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(
				w,
				`{"id":"chatcmpl-failover","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"secondary"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`,
			)
		default:
			t.Errorf("unexpected upstream path: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	openAIClient, err := openaiupstream.NewClient(upstream.Client(), "aster-gateway/test")
	if err != nil {
		t.Fatalf("openai.NewClient() error = %v", err)
	}
	fixture := newAuthFixtureWithOpenAI(t, openAIClient)
	apiToken := createChatAPIToken(t, fixture)
	body := `{"model":"m","messages":[{"role":"user","content":"hello"}]}`

	// 2. 没有启用渠道时必须返回 503。
	missing := chatRequest(fixture.handler, http.MethodPost, body, apiToken, "application/json")
	if missing.Code != http.StatusServiceUnavailable ||
		!strings.Contains(missing.Body.String(), `"code":"provider_unavailable"`) {
		t.Fatalf("missing response = %d %s", missing.Code, missing.Body.String())
	}

	// 3. 低数值优先级的主渠道失败后，路由必须尝试备用渠道。
	primaryPriority := 10
	secondaryPriority := 20
	createProviderChannel(
		t,
		fixture,
		provider.KindOpenAI,
		"Chat primary",
		upstream.URL+"/primary/v1",
		"test-provider-chat-primary",
		&primaryPriority,
		nil,
	)
	createProviderChannel(
		t,
		fixture,
		provider.KindOpenAI,
		"Chat secondary",
		upstream.URL+"/secondary/v1",
		"test-provider-chat-secondary",
		&secondaryPriority,
		nil,
	)
	failover := chatRequest(fixture.handler, http.MethodPost, body, apiToken, "application/json")

	// 4. 两个渠道各调用一次，调用方只看到备用渠道的成功结果。
	if failover.Code != http.StatusOK ||
		!strings.Contains(failover.Body.String(), `"content":"secondary"`) ||
		primaryCalls.Load() != 1 ||
		secondaryCalls.Load() != 1 {
		t.Fatalf(
			"failover response = %d %s, primary = %d, secondary = %d",
			failover.Code,
			failover.Body.String(),
			primaryCalls.Load(),
			secondaryCalls.Load(),
		)
	}
}

// TestChatCompletionEnforcesAndSettlesOutputQuota 验证有限令牌在上游前预留并按实际输出结算。
func TestChatCompletionEnforcesAndSettlesOutputQuota(t *testing.T) {
	// Arrange：上游成功响应报告实际输出 3，并记录真实调用次数。
	var calls atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id":"chatcmpl-quota","object":"chat.completion","created":1,"model":"m",
			"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}
		}`)
	}))
	t.Cleanup(upstream.Close)
	openAIClient, err := openaiupstream.NewClient(upstream.Client(), "aster-gateway/test")
	if err != nil {
		t.Fatalf("openai.NewClient() error = %v", err)
	}
	fixture := newAuthFixtureWithOpenAI(t, openAIClient)
	limit := int64(5)
	created, err := fixture.apiTokens.CreateWithQuota(
		context.Background(),
		fixture.operator.ID,
		"limited chat",
		nil,
		&limit,
	)
	if err != nil {
		t.Fatalf("CreateWithQuota() error = %v", err)
	}
	createChatChannel(t, fixture, "Quota chat", upstream.URL, "test-provider-quota-secret")

	// Assert：缺少输出上限和超过总额度都在访问上游前被拒绝。
	missing := chatRequest(
		fixture.handler,
		http.MethodPost,
		`{"model":"m","messages":[{"role":"user","content":"hello"}]}`,
		created.Plaintext,
		"application/json",
	)
	if missing.Code != http.StatusBadRequest ||
		!strings.Contains(missing.Body.String(), `"code":"max_output_tokens_required"`) {
		t.Fatalf("missing maximum response = %d %s", missing.Code, missing.Body.String())
	}
	exceeded := chatRequest(
		fixture.handler,
		http.MethodPost,
		`{"model":"m","messages":[{"role":"user","content":"hello"}],"max_completion_tokens":6}`,
		created.Plaintext,
		"application/json",
	)
	if exceeded.Code != http.StatusTooManyRequests || calls.Load() != 0 {
		t.Fatalf("exceeded response = %d %s, calls = %d", exceeded.Code, exceeded.Body.String(), calls.Load())
	}

	// Act：上限 4 可以建立预留，成功后仅扣除上游报告的实际输出 3。
	succeeded := chatRequest(
		fixture.handler,
		http.MethodPost,
		`{"model":"m","messages":[{"role":"user","content":"hello"}],"max_completion_tokens":4}`,
		created.Plaintext,
		"application/json",
	)
	if succeeded.Code != http.StatusOK || calls.Load() != 1 {
		t.Fatalf("success response = %d %s, calls = %d", succeeded.Code, succeeded.Body.String(), calls.Load())
	}
	loaded, err := fixture.apiTokens.List(context.Background(), fixture.operator.ID)
	if err != nil || len(loaded) != 1 || loaded[0].OutputTokensRemaining == nil ||
		loaded[0].OutputTokensUsed != 3 || *loaded[0].OutputTokensRemaining != 2 {
		t.Fatalf("settled token = %+v, %v", loaded, err)
	}

	// Assert：实际结算后的下一次预留使用新余额，不会重复采用声明上限计费。
	afterSettlement := chatRequest(
		fixture.handler,
		http.MethodPost,
		`{"model":"m","messages":[{"role":"user","content":"hello"}],"max_completion_tokens":3}`,
		created.Plaintext,
		"application/json",
	)
	if afterSettlement.Code != http.StatusTooManyRequests || calls.Load() != 1 {
		t.Fatalf("post-settlement response = %d %s, calls = %d", afterSettlement.Code, afterSettlement.Body.String(), calls.Load())
	}
}

// TestChatCompletionRejectsRevokedTokenAndDisabledOwner 验证令牌状态在上游前重新确认。
func TestChatCompletionRejectsRevokedTokenAndDisabledOwner(t *testing.T) {
	// Arrange：准备不会被调用的 TLS 上游、唯一渠道和两个有效令牌。
	var calls atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(upstream.Close)
	openAIClient, err := openaiupstream.NewClient(upstream.Client(), "aster-gateway/test")
	if err != nil {
		t.Fatalf("openai.NewClient() error = %v", err)
	}
	fixture := newAuthFixtureWithOpenAI(t, openAIClient)
	revokedToken := createChatAPIToken(t, fixture)
	ownerToken := createChatAPIToken(t, fixture)
	createChatChannel(t, fixture, "Auth state chat", upstream.URL, "test-provider-chat-secret")
	body := `{"model":"m","messages":[{"role":"user","content":"hello"}]}`

	// Act / Assert：撤销后的令牌统一返回 401。
	revokedID := revokedToken[len("ag_") : len("ag_")+16]
	if err := fixture.apiTokens.Revoke(context.Background(), revokedID); err != nil {
		t.Fatalf("revoke API token: %v", err)
	}
	revoked := chatRequest(fixture.handler, http.MethodPost, body, revokedToken, "application/json")
	if revoked.Code != http.StatusUnauthorized ||
		!strings.Contains(revoked.Body.String(), `"code":"invalid_api_key"`) {
		t.Fatalf("revoked response = %d %s", revoked.Code, revoked.Body.String())
	}

	// Act / Assert：所属用户禁用后，之前签发的另一令牌立即失效。
	if _, err := fixture.service.SetUserStatus(
		context.Background(),
		fixture.operator.ID,
		"disabled",
	); err != nil {
		t.Fatalf("disable token owner: %v", err)
	}
	disabled := chatRequest(fixture.handler, http.MethodPost, body, ownerToken, "application/json")
	if disabled.Code != http.StatusUnauthorized ||
		!strings.Contains(disabled.Body.String(), `"code":"invalid_api_key"`) ||
		calls.Load() != 0 {
		t.Fatalf("disabled response = %d %s, calls = %d", disabled.Code, disabled.Body.String(), calls.Load())
	}
}

// TestChatCompletionAcceptsRequestAtSizeLimit 验证恰好达到请求上限的合法 JSON 可以转发。
func TestChatCompletionAcceptsRequestAtSizeLimit(t *testing.T) {
	// Arrange：构造固定开头和结尾，再用安全文本精确填满 16 MiB。
	prefix := `{"model":"m","messages":[{"role":"user","content":"`
	suffix := `"}]}`
	paddingBytes := int(openaiupstream.MaxChatCompletionRequestBytes) - len(prefix) - len(suffix)
	body := prefix + strings.Repeat("x", paddingBytes) + suffix
	if int64(len(body)) != openaiupstream.MaxChatCompletionRequestBytes {
		t.Fatalf("request size = %d", len(body))
	}

	// 上游读取完整请求并返回最小合法成功响应。
	var receivedBytes atomic.Int64
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received, err := io.Copy(io.Discard, r.Body)
		if err != nil {
			t.Errorf("read upstream body: %v", err)
		}
		receivedBytes.Store(received)
		_, _ = w.Write([]byte(`{
			"id":"chatcmpl-limit",
			"object":"chat.completion",
			"created":1,
			"model":"m",
			"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}
		}`))
	}))
	t.Cleanup(upstream.Close)
	openAIClient, err := openaiupstream.NewClient(upstream.Client(), "aster-gateway/test")
	if err != nil {
		t.Fatalf("openai.NewClient() error = %v", err)
	}
	fixture := newAuthFixtureWithOpenAI(t, openAIClient)
	apiToken := createChatAPIToken(t, fixture)
	createChatChannel(t, fixture, "Limit chat", upstream.URL, "test-provider-chat-secret")

	// Act：发送恰好达到硬上限的请求。
	recorder := chatRequest(fixture.handler, http.MethodPost, body, apiToken, "application/json")

	// Assert：请求成功且上游收到完全相同的字节数。
	if recorder.Code != http.StatusOK ||
		receivedBytes.Load() != openaiupstream.MaxChatCompletionRequestBytes {
		t.Fatalf("response = %d %s, received = %d", recorder.Code, recorder.Body.String(), receivedBytes.Load())
	}
}

// TestChatCompletionStreamsEventsImmediately 验证网关逐事件刷新且完整保留用量块。
func TestChatCompletionStreamsEventsImmediately(t *testing.T) {
	// Arrange：上游发送首块后等待测试许可，证明网关没有整段缓冲。
	providerCredential := "test-provider-stream-secret"
	promptCanary := "stream-prompt-never-log"
	continueStream := make(chan struct{})
	var calls atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+providerCredential ||
			r.Header.Get("Accept") != "text/event-stream" ||
			r.Header.Get("Accept-Encoding") != "identity" {
			t.Errorf("unexpected upstream headers: %+v", r.Header)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read upstream body: %v", err)
		}
		if !strings.Contains(string(body), promptCanary) ||
			!strings.Contains(string(body), `"include_usage":true`) {
			t.Errorf("upstream body = %s", body)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, chatStreamChunk("first"))
		w.(http.Flusher).Flush()
		select {
		case <-continueStream:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, chatStreamUsageChunk())
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		w.(http.Flusher).Flush()
	}))
	t.Cleanup(upstream.Close)
	openAIClient, err := openaiupstream.NewClient(upstream.Client(), "aster-gateway/test")
	if err != nil {
		t.Fatalf("openai.NewClient() error = %v", err)
	}
	fixture := newAuthFixtureWithOpenAI(t, openAIClient)
	apiToken := createChatAPIToken(t, fixture)
	createChatChannel(t, fixture, "Streaming chat", upstream.URL+"/v1", providerCredential)
	gateway := httptest.NewServer(fixture.handler)
	t.Cleanup(gateway.Close)
	requestContext, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(
		requestContext,
		http.MethodPost,
		gateway.URL+"/v1/chat/completions",
		strings.NewReader(`{
			"model":"m",
			"messages":[{"role":"user","content":"`+promptCanary+`"}],
			"stream":true,
			"stream_options":{"include_usage":true}
		}`),
	)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	request.Header.Set("Authorization", "Bearer "+apiToken)
	request.Header.Set("Content-Type", "application/json")

	// Act：在上游继续发送之前读取网关首事件。
	response, err := gateway.Client().Do(request)
	if err != nil {
		t.Fatalf("gateway request: %v", err)
	}
	defer response.Body.Close()
	reader := bufio.NewReader(response.Body)
	firstEvent, err := readChatStreamEvent(reader)
	if err != nil {
		t.Fatalf("read first SSE event: %v", err)
	}

	// Assert：首事件已刷新，随后才允许上游发送用量和终止事件。
	if response.StatusCode != http.StatusOK ||
		response.Header.Get("Content-Type") != "text/event-stream; charset=utf-8" ||
		response.Header.Get("Cache-Control") != "no-store" ||
		response.Header.Get("X-Accel-Buffering") != "no" ||
		!strings.Contains(firstEvent, `"content":"first"`) {
		t.Fatalf("response = %d %+v, first = %q", response.StatusCode, response.Header, firstEvent)
	}
	close(continueStream)
	remainder, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read remaining SSE events: %v", err)
	}
	completeBody := firstEvent + string(remainder)
	if !strings.Contains(completeBody, `"choices":[]`) ||
		!strings.Contains(completeBody, `"future_tokens":1`) ||
		strings.Count(completeBody, "data: [DONE]") != 1 ||
		calls.Load() != 1 {
		t.Fatalf("body = %q, calls = %d", completeBody, calls.Load())
	}
	// 日志必须排除下游令牌、渠道凭据、prompt 和模型输出。
	for _, forbidden := range []string{apiToken, providerCredential, promptCanary, "first"} {
		if strings.Contains(fixture.logs.String(), forbidden) {
			t.Fatalf("streaming log leaked %q: %s", forbidden, fixture.logs.String())
		}
	}
}

// TestChatCompletionStreamWriteDeadlineResetsBetweenEvents 验证事件间空闲不会继承已过期写时限。
func TestChatCompletionStreamWriteDeadlineResetsBetweenEvents(t *testing.T) {
	// Arrange：首事件前和每个后续事件之间都等待超过单次下游写时限。
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		time.Sleep(80 * time.Millisecond)
		_, _ = io.WriteString(w, chatStreamChunk("first-deadline"))
		w.(http.Flusher).Flush()
		time.Sleep(80 * time.Millisecond)
		_, _ = io.WriteString(w, chatStreamChunk("second-deadline"))
		w.(http.Flusher).Flush()
		time.Sleep(80 * time.Millisecond)
		_, _ = io.WriteString(w, chatStreamUsageChunk())
		w.(http.Flusher).Flush()
		time.Sleep(80 * time.Millisecond)
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		w.(http.Flusher).Flush()
	}))
	t.Cleanup(upstream.Close)
	openAIClient := newAppStreamTestClient(
		t,
		upstream.Client(),
		500*time.Millisecond,
		2*time.Second,
	)
	fixture := newAuthFixtureWithOpenAIAndWriteTimeout(
		t,
		openAIClient,
		30*time.Millisecond,
	)
	apiToken := createChatAPIToken(t, fixture)
	createChatChannel(t, fixture, "Write deadline chat", upstream.URL, "test-provider-stream-secret")

	// 生产服务器保留普通请求的绝对 WriteTimeout，聊天准备层必须在到期前将其清除。
	gateway := httptest.NewUnstartedServer(fixture.handler)
	gateway.Config.WriteTimeout = 30 * time.Millisecond
	gateway.Start()
	t.Cleanup(gateway.Close)
	requestContext, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	// Act：读取完整响应，跨越三个大于单次写时限的空闲周期。
	response := performChatStreamRequest(
		t,
		gateway,
		requestContext,
		apiToken,
		`{"model":"m","messages":[{"role":"user","content":"deadline"}],"stream":true}`,
	)
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)

	// Assert：每次快速实际写入均成功，最终终止标记没有被旧期限截断。
	if err != nil ||
		response.StatusCode != http.StatusOK ||
		!strings.Contains(string(body), `"content":"first-deadline"`) ||
		!strings.Contains(string(body), `"content":"second-deadline"`) ||
		strings.Count(string(body), "data: [DONE]") != 1 {
		t.Fatalf("status = %d, body = %q, error = %v", response.StatusCode, body, err)
	}
}

// TestChatCompletionClientCancellationCancelsUpstream 验证下游断开会传播到上游请求。
func TestChatCompletionClientCancellationCancelsUpstream(t *testing.T) {
	// Arrange：上游发送首事件后只等待其请求上下文结束。
	upstreamCanceled := make(chan struct{})
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, chatStreamChunk("cancel"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(upstreamCanceled)
	}))
	t.Cleanup(upstream.Close)
	openAIClient, err := openaiupstream.NewClient(upstream.Client(), "aster-gateway/test")
	if err != nil {
		t.Fatalf("openai.NewClient() error = %v", err)
	}
	fixture := newAuthFixtureWithOpenAI(t, openAIClient)
	apiToken := createChatAPIToken(t, fixture)
	createChatChannel(t, fixture, "Cancellation chat", upstream.URL, "test-provider-stream-secret")
	handlerDone := make(chan struct{})
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fixture.handler.ServeHTTP(w, r)
		close(handlerDone)
	}))
	t.Cleanup(gateway.Close)
	requestContext, cancelRequest := context.WithCancel(context.Background())
	request, err := http.NewRequestWithContext(
		requestContext,
		http.MethodPost,
		gateway.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"cancel"}],"stream":true}`),
	)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	request.Header.Set("Authorization", "Bearer "+apiToken)
	request.Header.Set("Content-Type", "application/json")
	response, err := gateway.Client().Do(request)
	if err != nil {
		t.Fatalf("gateway request: %v", err)
	}
	reader := bufio.NewReader(response.Body)
	if _, err := readChatStreamEvent(reader); err != nil {
		t.Fatalf("read first SSE event: %v", err)
	}

	// Act：读取首事件后主动取消并关闭下游响应。
	cancelRequest()
	_ = response.Body.Close()

	// Assert：上游和网关处理器都必须在限定时间内退出。
	waitForChatStreamSignal(t, upstreamCanceled, "upstream cancellation")
	waitForChatStreamSignal(t, handlerDone, "gateway handler completion")
	if strings.Contains(fixture.logs.String(), `"level":"WARN"`) ||
		strings.Contains(fixture.logs.String(), `"level":"ERROR"`) {
		t.Fatalf("client cancellation logged as failure: %s", fixture.logs.String())
	}
}

// TestChatCompletionStreamInvalidBeforeFirstEventRemainsJSON 验证首事件前协议错误不会提交 SSE。
func TestChatCompletionStreamInvalidBeforeFirstEventRemainsJSON(t *testing.T) {
	// tests 描述错误媒体类型和畸形首事件两类上游响应。
	tests := []struct {
		// name 是子测试名称。
		name string
		// contentType 是模拟上游成功响应的媒体类型。
		contentType string
		// body 是模拟上游正文。
		body string
		// canary 是任何响应和日志都不得包含的敏感文本。
		canary string
	}{
		{
			name:        "invalid content type",
			contentType: "application/json",
			body:        `{"private":"invalid-content-type-never-log"}`,
			canary:      "invalid-content-type-never-log",
		},
		{
			name:        "invalid first event",
			contentType: "text/event-stream",
			body:        "data: {\"private\":\"invalid-first-event-never-log\"}\n\n",
			canary:      "invalid-first-event-never-log",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// Arrange：每个子测试创建独立 TLS 上游和真实认证夹具。
			upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", test.contentType)
				_, _ = io.WriteString(w, test.body)
			}))
			t.Cleanup(upstream.Close)
			openAIClient, err := openaiupstream.NewClient(upstream.Client(), "aster-gateway/test")
			if err != nil {
				t.Fatalf("openai.NewClient() error = %v", err)
			}
			fixture := newAuthFixtureWithOpenAI(t, openAIClient)
			apiToken := createChatAPIToken(t, fixture)
			createChatChannel(t, fixture, "Invalid first event", upstream.URL, "test-provider-stream-secret")

			// Act：执行首事件前失败的合法流式请求。
			recorder := chatRequest(
				fixture.handler,
				http.MethodPost,
				`{"model":"m","messages":[{"role":"user","content":"invalid"}],"stream":true}`,
				apiToken,
				"application/json",
			)

			// Assert：固定 502 JSON 不包含上游正文，日志同样不包含 canary。
			if recorder.Code != http.StatusBadGateway ||
				recorder.Header().Get("Content-Type") != "application/json; charset=utf-8" ||
				!strings.Contains(recorder.Body.String(), `"code":"provider_invalid_response"`) ||
				strings.Contains(recorder.Body.String(), test.canary) ||
				strings.Contains(fixture.logs.String(), test.canary) {
				t.Fatalf(
					"response = %d %s, logs = %s",
					recorder.Code,
					recorder.Body.String(),
					fixture.logs.String(),
				)
			}
		})
	}
}

// TestChatCompletionStreamTimeoutBeforeFirstEventRemainsJSON 验证首事件前超时仍可返回 504。
func TestChatCompletionStreamTimeoutBeforeFirstEventRemainsJSON(t *testing.T) {
	// Arrange：上游提交 SSE 响应头后保持静默，等待网关取消。
	upstreamCanceled := make(chan struct{})
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(upstreamCanceled)
	}))
	t.Cleanup(upstream.Close)
	openAIClient := newAppStreamTestClient(t, upstream.Client(), 40*time.Millisecond, time.Second)
	fixture := newAuthFixtureWithOpenAI(t, openAIClient)
	apiToken := createChatAPIToken(t, fixture)
	createChatChannel(t, fixture, "First event timeout", upstream.URL, "test-provider-stream-secret")

	// Act：使用普通记录器等待处理器返回，因为响应尚未提交为 SSE。
	recorder := chatRequest(
		fixture.handler,
		http.MethodPost,
		`{"model":"m","messages":[{"role":"user","content":"timeout"}],"stream":true}`,
		apiToken,
		"application/json",
	)

	// Assert：返回 OpenAI 形状 504 JSON，且上游已经收到取消。
	if recorder.Code != http.StatusGatewayTimeout ||
		recorder.Header().Get("Content-Type") != "application/json; charset=utf-8" ||
		!strings.Contains(recorder.Body.String(), `"code":"provider_timeout"`) {
		t.Fatalf("response = %d %s", recorder.Code, recorder.Body.String())
	}
	waitForChatStreamSignal(t, upstreamCanceled, "upstream timeout cancellation")
}

// TestChatCompletionStreamTimeoutAfterFirstEventClosesSSE 验证提交后超时不会混入 JSON。
func TestChatCompletionStreamTimeoutAfterFirstEventClosesSSE(t *testing.T) {
	// Arrange：上游发送首块后保持静默，并在取消时通知测试。
	outputCanary := "stream-timeout-output-never-log"
	upstreamCanceled := make(chan struct{})
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, chatStreamChunk(outputCanary))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(upstreamCanceled)
	}))
	t.Cleanup(upstream.Close)
	openAIClient := newAppStreamTestClient(t, upstream.Client(), 40*time.Millisecond, time.Second)
	fixture := newAuthFixtureWithOpenAI(t, openAIClient)
	apiToken := createChatAPIToken(t, fixture)
	createChatChannel(t, fixture, "Committed timeout", upstream.URL, "test-provider-stream-secret")
	handlerDone := make(chan struct{})
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fixture.handler.ServeHTTP(w, r)
		close(handlerDone)
	}))
	t.Cleanup(gateway.Close)
	requestContext, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	// Act：读取已经提交的 200 SSE，随后等待网关因空闲超时结束。
	response := performChatStreamRequest(
		t,
		gateway,
		requestContext,
		apiToken,
		`{"model":"m","messages":[{"role":"user","content":"timeout"}],"stream":true}`,
	)
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil {
		t.Fatalf("read stream: %v", err)
	}
	waitForChatStreamSignal(t, upstreamCanceled, "upstream timeout cancellation")
	waitForChatStreamSignal(t, handlerDone, "gateway handler completion")

	// Assert：只保留首个有效事件，不追加错误 JSON 或终止标记。
	if response.StatusCode != http.StatusOK ||
		!strings.Contains(string(body), outputCanary) ||
		strings.Contains(string(body), `{"error"`) ||
		strings.Contains(string(body), "provider_timeout") ||
		strings.Contains(string(body), "[DONE]") {
		t.Fatalf("response = %d %q", response.StatusCode, body)
	}
	if !strings.Contains(fixture.logs.String(), "stream timed out") ||
		strings.Contains(fixture.logs.String(), outputCanary) {
		t.Fatalf("logs = %s", fixture.logs.String())
	}
}

// TestChatCompletionInvalidEventAfterCommitClosesSSE 验证后续畸形事件不会污染已提交响应。
func TestChatCompletionInvalidEventAfterCommitClosesSSE(t *testing.T) {
	// Arrange：上游依次发送合法首块和包含敏感 canary 的畸形块。
	invalidCanary := "invalid-stream-event-never-log"
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, chatStreamChunk("valid"))
		_, _ = io.WriteString(w, "data: {\"private\":\""+invalidCanary+"\"}\n\n")
		w.(http.Flusher).Flush()
	}))
	t.Cleanup(upstream.Close)
	openAIClient, err := openaiupstream.NewClient(upstream.Client(), "aster-gateway/test")
	if err != nil {
		t.Fatalf("openai.NewClient() error = %v", err)
	}
	fixture := newAuthFixtureWithOpenAI(t, openAIClient)
	apiToken := createChatAPIToken(t, fixture)
	createChatChannel(t, fixture, "Invalid stream", upstream.URL, "test-provider-stream-secret")
	handlerDone := make(chan struct{})
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fixture.handler.ServeHTTP(w, r)
		close(handlerDone)
	}))
	t.Cleanup(gateway.Close)

	// Act：读取网关最终关闭的 SSE 响应。
	requestContext, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	response := performChatStreamRequest(
		t,
		gateway,
		requestContext,
		apiToken,
		`{"model":"m","messages":[{"role":"user","content":"invalid"}],"stream":true}`,
	)
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil {
		t.Fatalf("read stream: %v", err)
	}
	waitForChatStreamSignal(t, handlerDone, "gateway handler completion")

	// Assert：只转发合法完整事件，错误内容和 JSON 错误均不出现。
	if response.StatusCode != http.StatusOK ||
		!strings.Contains(string(body), `"content":"valid"`) ||
		strings.Contains(string(body), invalidCanary) ||
		strings.Contains(string(body), `{"error"`) {
		t.Fatalf("response = %d %q", response.StatusCode, body)
	}
	if !strings.Contains(fixture.logs.String(), "invalid response") ||
		strings.Contains(fixture.logs.String(), invalidCanary) {
		t.Fatalf("logs = %s", fixture.logs.String())
	}
}

// TestChatCompletionSanitizesUpstreamAuthenticationError 验证上游错误正文不会泄露。
func TestChatCompletionSanitizesUpstreamAuthenticationError(t *testing.T) {
	// Arrange：模拟把请求内容反射到诊断字段和正文的上游 401。
	providerCredential := "test-provider-rejected-secret"
	upstreamMessage := "sensitive account-specific upstream detail"
	diagnosticCanary := "prompt-canary-never-log"
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("x-request-id", diagnosticCanary)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"` + upstreamMessage + `","type":"` + diagnosticCanary + `","code":"` + diagnosticCanary + `"}}`))
	}))
	t.Cleanup(upstream.Close)
	openAIClient, err := openaiupstream.NewClient(upstream.Client(), "aster-gateway/test")
	if err != nil {
		t.Fatalf("openai.NewClient() error = %v", err)
	}
	fixture := newAuthFixtureWithOpenAI(t, openAIClient)
	apiToken := createChatAPIToken(t, fixture)
	createChatChannel(t, fixture, "Rejected chat", upstream.URL, providerCredential)

	// Act：执行会被上游拒绝的合法请求。
	recorder := chatRequest(
		fixture.handler,
		http.MethodPost,
		`{"model":"m","messages":[{"role":"user","content":"`+diagnosticCanary+`"}]}`,
		apiToken,
		"application/json",
	)

	// Assert：公开错误固定，任何上游可控诊断字段都不进入聊天日志。
	if recorder.Code != http.StatusBadGateway ||
		!strings.Contains(recorder.Body.String(), `"code":"provider_authentication_failed"`) {
		t.Fatalf("response = %d %s, logs=%s", recorder.Code, recorder.Body.String(), fixture.logs.String())
	}
	for _, forbidden := range []string{upstreamMessage, diagnosticCanary, providerCredential, apiToken} {
		if strings.Contains(recorder.Body.String(), forbidden) || strings.Contains(fixture.logs.String(), forbidden) {
			t.Fatalf("upstream error leaked %q", forbidden)
		}
	}
}

// TestChatCompletionErrorDoesNotReflectUnknownParam 验证错误参数只接受固定字段。
func TestChatCompletionErrorDoesNotReflectUnknownParam(t *testing.T) {
	// Act：直接尝试把调用方可控字段名写入公开错误。
	recorder := httptest.NewRecorder()
	writeChatCompletionError(
		recorder,
		http.StatusBadRequest,
		"invalid",
		"invalid_request_error",
		"private-canary",
		"invalid_request",
	)

	// Assert：完整错误结构存在，但未知参数编码为 null。
	expected := `{"error":{"message":"invalid","type":"invalid_request_error","param":null,"code":"invalid_request"}}`
	if strings.TrimSpace(recorder.Body.String()) != expected ||
		recorder.Header().Get("Content-Type") != "application/json; charset=utf-8" {
		t.Fatalf("response = %d %s, Content-Type=%q", recorder.Code, recorder.Body.String(), recorder.Header().Get("Content-Type"))
	}
}

// TestWriteChatCompletionRoutingErrorMapsStatus 验证统一路由错误映射的关键状态。
func TestWriteChatCompletionRoutingErrorMapsStatus(t *testing.T) {
	// tests 描述路由错误和公开状态、错误码。
	tests := []struct {
		// name 是子测试名称。
		name string
		// err 是安全上游分类。
		err error
		// status 是公开状态。
		status int
		// code 是公开错误码。
		code string
	}{
		{
			name:   "rejected",
			err:    &routing.Error{Kind: routing.ErrProviderRejected},
			status: http.StatusBadRequest,
			code:   "provider_rejected_request",
		},
		{
			name:   "rate limited",
			err:    &routing.Error{Kind: routing.ErrRateLimited},
			status: http.StatusTooManyRequests,
			code:   "provider_rate_limited",
		},
		{
			name:   "no available channel",
			err:    &routing.Error{Kind: routing.ErrNoAvailableChannel},
			status: http.StatusServiceUnavailable,
			code:   "provider_unavailable",
		},
		{
			name:   "upstream unavailable",
			err:    &routing.Error{Kind: routing.ErrUnavailable},
			status: http.StatusBadGateway,
			code:   "provider_unavailable",
		},
		{
			name:   "timeout",
			err:    &routing.Error{Kind: routing.ErrTimeout},
			status: http.StatusGatewayTimeout,
			code:   "provider_timeout",
		},
	}

	// 逐项调用错误写入器并解码 OpenAI 形状。
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			fixture := newAuthFixture(t)
			writeChatCompletionRoutingError(
				recorder,
				fixtureLogger(fixture),
				test.err,
			)
			var envelope chatCompletionErrorEnvelope
			if err := json.NewDecoder(recorder.Body).Decode(&envelope); err != nil {
				t.Fatalf("decode error response: %v", err)
			}
			if recorder.Code != test.status || envelope.Error.Code != test.code {
				t.Fatalf("response = %d %+v", recorder.Code, envelope)
			}
		})
	}
}

// newAppStreamTestClient 创建使用短测试时限的流式 OpenAI 适配器。
func newAppStreamTestClient(
	t *testing.T,
	doer openaiupstream.HTTPDoer,
	idleTimeout time.Duration,
	maxDuration time.Duration,
) *openaiupstream.Client {
	// 标记辅助函数并为普通和流式路径注入同一本地执行器。
	t.Helper()
	client, err := openaiupstream.NewClientWithOptions(openaiupstream.ClientOptions{
		HTTPClient:        doer,
		StreamHTTPClient:  doer,
		UserAgent:         "aster-gateway/test",
		StreamOpenTimeout: time.Second,
		StreamIdleTimeout: idleTimeout,
		StreamMaxDuration: maxDuration,
	})
	if err != nil {
		t.Fatalf("openai.NewClientWithOptions() error = %v", err)
	}
	return client
}

// performChatStreamRequest 发起真实网络流式请求并返回已提交的响应。
func performChatStreamRequest(
	t *testing.T,
	gateway *httptest.Server,
	ctx context.Context,
	apiToken string,
	body string,
) *http.Response {
	// 1. 构造带下游 API Token 的 Chat Completions 请求。
	t.Helper()
	request, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		gateway.URL+"/v1/chat/completions",
		strings.NewReader(body),
	)
	if err != nil {
		t.Fatalf("new chat stream request: %v", err)
	}
	request.Header.Set("Authorization", "Bearer "+apiToken)
	request.Header.Set("Content-Type", "application/json")
	// 2. 返回已经收到响应头的流，正文由调用测试读取和关闭。
	response, err := gateway.Client().Do(request)
	if err != nil {
		t.Fatalf("chat stream request: %v", err)
	}
	return response
}

// readChatStreamEvent 从下游响应读取一个以空行结束的完整 SSE 事件。
func readChatStreamEvent(reader *bufio.Reader) (string, error) {
	// event 累计原始行，直到 LF 或 CRLF 空行。
	var event strings.Builder
	for {
		line, err := reader.ReadString('\n')
		event.WriteString(line)
		if err != nil {
			return event.String(), err
		}
		if line == "\n" || line == "\r\n" {
			return event.String(), nil
		}
	}
}

// waitForChatStreamSignal 等待流生命周期信号并提供统一测试上限。
func waitForChatStreamSignal(t *testing.T, signal <-chan struct{}, description string) {
	// 标记辅助函数并避免断开或超时回归导致测试永久阻塞。
	t.Helper()
	select {
	case <-signal:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", description)
	}
}

// chatStreamChunk 返回包含受控文本增量的合法 SSE 事件。
func chatStreamChunk(content string) string {
	// 测试只传入不需要 JSON 转义的固定 canary。
	return `data: {"id":"chatcmpl-app","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"` +
		content +
		`"},"finish_reason":null}]}` + "\n\n"
}

// chatStreamUsageChunk 返回 choices 为空且包含扩展字段的合法用量事件。
func chatStreamUsageChunk() string {
	// include_usage 允许最终块的 choices 为空数组。
	return `data: {"id":"chatcmpl-app","object":"chat.completion.chunk","created":1,"model":"m","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2,"future_tokens":1}}` + "\n\n"
}

// createChatAPIToken 为测试操作员创建一次性下游令牌。
func createChatAPIToken(t *testing.T, fixture authFixture) string {
	// 标记辅助函数并通过真实服务创建令牌。
	t.Helper()
	created, err := fixture.apiTokens.Create(
		context.Background(),
		fixture.operator.ID,
		"chat completion test",
		nil,
	)
	if err != nil {
		t.Fatalf("create API token: %v", err)
	}
	return created.Plaintext
}

// createChatChannel 创建一个启用且凭据加密的测试渠道。
func createChatChannel(
	t *testing.T,
	fixture authFixture,
	name string,
	baseURL string,
	credential string,
) provider.Channel {
	// 1. 默认聊天夹具创建使用默认路由配置的 OpenAI 渠道。
	return createProviderChannel(
		t,
		fixture,
		provider.KindOpenAI,
		name,
		baseURL,
		credential,
		nil,
		nil,
	)
}

// createProviderChannel 创建指定协议和路由配置的启用测试渠道。
func createProviderChannel(
	t *testing.T,
	fixture authFixture,
	kind provider.Kind,
	name string,
	baseURL string,
	credential string,
	priority *int,
	weight *int,
) provider.Channel {
	// 1. 通过真实渠道服务执行校验、加密和持久化。
	t.Helper()
	channel, err := fixture.providerChannels.Create(context.Background(), provider.CreateInput{
		Name:       name,
		Provider:   kind,
		BaseURL:    baseURL,
		Credential: credential,
		Status:     provider.StatusActive,
		Priority:   priority,
		Weight:     weight,
	})
	if err != nil {
		t.Fatalf("create provider channel: %v", err)
	}
	return channel
}

// chatRequest 构造公共模型接口测试请求。
func chatRequest(
	handler http.Handler,
	method string,
	body string,
	token string,
	contentType string,
) *httptest.ResponseRecorder {
	// 1. 创建带原始正文的请求。
	request := httptest.NewRequest(method, "/v1/chat/completions", strings.NewReader(body))
	// 2. 只在提供值时设置认证和媒体类型，并添加禁止转发的客户端头。
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	request.Header.Set("X-Unsafe-Client-Header", "must-not-forward")
	request.Header.Set("Cookie", "must-not-forward=true")
	// 3. 执行完整应用处理器。
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

// fixtureLogger 从认证夹具构造写入相同缓冲区的测试日志器。
func fixtureLogger(fixture authFixture) *slog.Logger {
	// 该辅助函数只用于直接测试错误映射。
	return slog.New(slog.NewJSONHandler(fixture.logs, nil))
}
