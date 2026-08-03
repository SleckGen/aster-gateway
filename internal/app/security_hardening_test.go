package app

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestSecurityHeadersCoverErrorsAndTLS 验证统一安全头覆盖未找到响应并只在真实 TLS 上启用 HSTS。
func TestSecurityHeadersCoverErrorsAndTLS(t *testing.T) {
	// Arrange：最小完整 Handler 足以触发统一 404 契约。
	handler := NewHandler(Dependencies{Info: Info{Service: "aster-gateway", Version: "test"}})

	// Act：分别执行普通 HTTP 和测试 TLS 请求。
	plain := httptest.NewRecorder()
	handler.ServeHTTP(plain, httptest.NewRequest(http.MethodGet, "/missing", nil))
	secure := httptest.NewRecorder()
	handler.ServeHTTP(secure, httptest.NewRequest(http.MethodGet, "https://gateway.example/missing", nil))

	// Assert：固定策略存在，且 HSTS 不会被错误发送到明文连接。
	for name, expected := range map[string]string{
		"X-Content-Type-Options": "nosniff",
		"X-Frame-Options":        "DENY",
		"Referrer-Policy":        "no-referrer",
		"Cache-Control":          "no-store",
	} {
		if actual := plain.Header().Get(name); actual != expected {
			t.Fatalf("%s = %q, want %q", name, actual, expected)
		}
	}
	if plain.Header().Get("Content-Security-Policy") == "" ||
		plain.Header().Get("Permissions-Policy") == "" ||
		plain.Header().Get("Strict-Transport-Security") != "" {
		t.Fatalf("plain security headers = %#v", plain.Header())
	}
	if secure.Header().Get("Strict-Transport-Security") == "" {
		t.Fatalf("secure response omitted HSTS: %#v", secure.Header())
	}
}

// TestCORSAllowsExactOriginAndValidPreflight 验证实际请求和合法预检只回显精确授权来源。
func TestCORSAllowsExactOriginAndValidPreflight(t *testing.T) {
	// Arrange：只授权一个 HTTPS 管理后台来源。
	origin := "https://console.example.com"
	handler := NewHandler(Dependencies{
		Info:           Info{Service: "aster-gateway", Version: "test"},
		AllowedOrigins: []string{origin},
	})

	// Act：执行实际 GET 和携带允许方法、允许头部的预检。
	actualRequest := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	actualRequest.Header.Set("Origin", origin)
	actual := httptest.NewRecorder()
	handler.ServeHTTP(actual, actualRequest)
	preflightRequest := httptest.NewRequest(http.MethodOptions, "/api/v1/auth/login", nil)
	preflightRequest.Header.Set("Origin", origin)
	preflightRequest.Header.Set("Access-Control-Request-Method", http.MethodPost)
	preflightRequest.Header.Set("Access-Control-Request-Headers", "Content-Type, Authorization")
	preflight := httptest.NewRecorder()
	handler.ServeHTTP(preflight, preflightRequest)

	// Assert：响应不启用跨域 Cookie，预检在业务路由前以 204 完成。
	if actual.Code != http.StatusOK || actual.Header().Get("Access-Control-Allow-Origin") != origin {
		t.Fatalf("actual response = %d, headers = %#v", actual.Code, actual.Header())
	}
	if actual.Header().Get("Access-Control-Allow-Credentials") != "" ||
		!strings.Contains(actual.Header().Get("Access-Control-Expose-Headers"), "X-Request-ID") {
		t.Fatalf("actual CORS headers = %#v", actual.Header())
	}
	if preflight.Code != http.StatusNoContent ||
		preflight.Header().Get("Access-Control-Allow-Origin") != origin ||
		preflight.Header().Get("Access-Control-Allow-Methods") == "" ||
		preflight.Header().Get("Access-Control-Allow-Headers") == "" ||
		preflight.Header().Get("Access-Control-Max-Age") != "600" {
		t.Fatalf("preflight response = %d, headers = %#v", preflight.Code, preflight.Header())
	}
}

// TestCORSRejectsUnauthorizedOriginsAndPreflightCapabilities 验证来源、方法和头部均采用失败关闭策略。
func TestCORSRejectsUnauthorizedOriginsAndPreflightCapabilities(t *testing.T) {
	// Arrange：构造单一精确来源策略。
	handler := NewHandler(Dependencies{
		Info:           Info{Service: "aster-gateway", Version: "test"},
		AllowedOrigins: []string{"https://console.example.com"},
	})
	tests := []struct {
		// name 是安全拒绝场景名称。
		name string
		// origin 是浏览器请求来源。
		origin string
		// method 是预检声明的方法；空值表示实际请求。
		method string
		// headers 是预检声明的请求头。
		headers string
	}{
		{name: "untrusted origin", origin: "https://evil.example"},
		{name: "wildcard-like subdomain", origin: "https://sub.console.example.com"},
		{name: "unsupported method", origin: "https://console.example.com", method: http.MethodConnect},
		{name: "unsupported header", origin: "https://console.example.com", method: http.MethodPost, headers: "X-Internal-Secret"},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			// Act：实际请求使用 GET，预检场景使用 OPTIONS 和对应声明头。
			requestMethod := http.MethodGet
			if testCase.method != "" {
				requestMethod = http.MethodOptions
			}
			request := httptest.NewRequest(requestMethod, "/healthz", nil)
			request.Header.Set("Origin", testCase.origin)
			if testCase.method != "" {
				request.Header.Set("Access-Control-Request-Method", testCase.method)
				request.Header.Set("Access-Control-Request-Headers", testCase.headers)
			}
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)

			// Assert：所有场景返回统一 403，未授权来源不会得到允许来源头。
			if recorder.Code != http.StatusForbidden || !strings.Contains(recorder.Body.String(), `"code":"forbidden"`) {
				t.Fatalf("response = %d %s", recorder.Code, recorder.Body.String())
			}
			if testCase.origin != "https://console.example.com" && recorder.Header().Get("Access-Control-Allow-Origin") != "" {
				t.Fatalf("rejected origin received allow header: %#v", recorder.Header())
			}
		})
	}
}

// TestManagementJSONRequiresMediaTypeAndStrictBody 验证管理写接口统一区分媒体类型与正文格式错误。
func TestManagementJSONRequiresMediaTypeAndStrictBody(t *testing.T) {
	// Arrange：真实身份夹具可以验证严格解码后仍能完成正常登录。
	fixture := newAuthFixture(t)
	body := `{"email":"admin@example.com","password":"administrator-password"}`
	tests := []struct {
		// name 是请求契约场景。
		name string
		// contentType 是待发送的媒体类型。
		contentType string
		// body 是待发送正文。
		body string
		// status 是期望状态码。
		status int
		// code 是期望稳定错误码；成功场景为空。
		code string
	}{
		{name: "missing content type", body: body, status: http.StatusUnsupportedMediaType, code: "unsupported_media_type"},
		{name: "wrong content type", contentType: "text/plain", body: body, status: http.StatusUnsupportedMediaType, code: "unsupported_media_type"},
		{name: "charset accepted", contentType: "application/json; charset=utf-8", body: body, status: http.StatusOK},
		{name: "unknown field", contentType: "application/json", body: `{"email":"admin@example.com","password":"administrator-password","admin":true}`, status: http.StatusBadRequest, code: "invalid_request"},
		{name: "multiple values", contentType: "application/json", body: body + `{}`, status: http.StatusBadRequest, code: "invalid_request"},
		{name: "oversized body", contentType: "application/json", body: `{"email":"admin@example.com","password":"` + strings.Repeat("a", (1<<20)+1) + `"}`, status: http.StatusRequestEntityTooLarge, code: "request_too_large"},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			// Act：直接构造请求以保留缺失媒体类型场景。
			request := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(testCase.body))
			if testCase.contentType != "" {
				request.Header.Set("Content-Type", testCase.contentType)
			}
			recorder := httptest.NewRecorder()
			fixture.handler.ServeHTTP(recorder, request)

			// Assert：状态码和可选稳定错误码符合统一契约。
			if recorder.Code != testCase.status {
				t.Fatalf("response = %d %s, want %d", recorder.Code, recorder.Body.String(), testCase.status)
			}
			if testCase.code != "" && !strings.Contains(recorder.Body.String(), `"code":"`+testCase.code+`"`) {
				t.Fatalf("response body = %s", recorder.Body.String())
			}
		})
	}
}
