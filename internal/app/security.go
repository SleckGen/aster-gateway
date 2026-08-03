package app

import (
	"net/http"
	"strings"

	"aster-gateway/internal/apierror"
	"aster-gateway/internal/httpx"
)

const (
	// corsAllowedMethods 是浏览器预检可以请求的固定 HTTP 方法集合。
	corsAllowedMethods = "GET, POST, PUT, PATCH, DELETE, OPTIONS"
	// corsAllowedHeaders 是浏览器预检可以请求的固定 HTTP 头集合。
	corsAllowedHeaders = "Authorization, Content-Type, traceparent"
	// corsExposedHeaders 是浏览器脚本可以读取的诊断响应头集合。
	corsExposedHeaders = "X-Request-ID, traceparent"
)

// corsMethods 用于无分配判断单个预检方法是否处于固定白名单。
var corsMethods = map[string]struct{}{
	http.MethodGet:     {},
	http.MethodPost:    {},
	http.MethodPut:     {},
	http.MethodPatch:   {},
	http.MethodDelete:  {},
	http.MethodOptions: {},
}

// corsHeaders 用于大小写不敏感地校验浏览器声明的请求头。
var corsHeaders = map[string]struct{}{
	"authorization": {},
	"content-type":  {},
	"traceparent":   {},
}

// cors 使用精确来源白名单处理实际跨域请求和浏览器预检。
func cors(allowedOrigins []string, next http.Handler) http.Handler {
	// 1. 在构造阶段复制来源集合，避免请求处理中依赖可变切片。
	allowed := make(map[string]struct{}, len(allowedOrigins))
	for _, origin := range allowedOrigins {
		if origin != "" {
			allowed[origin] = struct{}{}
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 2. 配置跨域策略时始终声明缓存键依赖 Origin，包括同源和无 Origin 请求。
		if len(allowed) > 0 {
			addVary(w.Header(), "Origin")
		}
		origin := r.Header.Get("Origin")
		if origin == "" {
			next.ServeHTTP(w, r)
			return
		}
		if _, exists := allowed[origin]; !exists {
			httpx.WriteError(w, apierror.New(http.StatusForbidden, apierror.CodeForbidden, "origin is not allowed"))
			return
		}

		// 3. 精确回显已授权来源，不使用通配符，也不启用跨域 Cookie。
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Set("Access-Control-Expose-Headers", corsExposedHeaders)
		requestedMethod := r.Header.Get("Access-Control-Request-Method")
		if r.Method != http.MethodOptions || requestedMethod == "" {
			next.ServeHTTP(w, r)
			return
		}
		addVary(w.Header(), "Access-Control-Request-Method")
		addVary(w.Header(), "Access-Control-Request-Headers")

		// 4. 预检方法与声明请求头必须全部位于固定集合，否则拒绝且不进入业务路由。
		if _, exists := corsMethods[requestedMethod]; !exists ||
			!validCORSRequestHeaders(r.Header.Get("Access-Control-Request-Headers")) {
			httpx.WriteError(w, apierror.New(http.StatusForbidden, apierror.CodeForbidden, "cross-origin request is not allowed"))
			return
		}
		w.Header().Set("Access-Control-Allow-Methods", corsAllowedMethods)
		w.Header().Set("Access-Control-Allow-Headers", corsAllowedHeaders)
		w.Header().Set("Access-Control-Max-Age", "600")
		w.WriteHeader(http.StatusNoContent)
	})
}

// securityHeaders 为所有成功、错误和未找到响应添加统一浏览器安全策略。
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 1. 固定头部在业务处理前写入，确保下游提前提交状态码也不会遗漏。
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		w.Header().Set("Cache-Control", "no-store")
		// 2. 只有当前连接确实使用 TLS 时才声明 HSTS，不信任可由客户端伪造的转发头。
		if r.TLS != nil {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		next.ServeHTTP(w, r)
	})
}

// validCORSRequestHeaders 判断预检声明的每个头是否属于固定白名单。
func validCORSRequestHeaders(value string) bool {
	// 1. 未声明额外头部是合法预检。
	if strings.TrimSpace(value) == "" {
		return true
	}
	// 2. 逗号分隔项必须非空且大小写不敏感地命中白名单。
	for _, item := range strings.Split(value, ",") {
		header := strings.ToLower(strings.TrimSpace(item))
		if header == "" {
			return false
		}
		if _, exists := corsHeaders[header]; !exists {
			return false
		}
	}
	return true
}

// addVary 在不覆盖其他缓存维度的前提下追加一个不重复的 Vary 值。
func addVary(header http.Header, value string) {
	// 1. 逐项检查现有逗号分隔值，避免中间件嵌套时重复追加。
	for _, current := range header.Values("Vary") {
		for _, item := range strings.Split(current, ",") {
			if strings.EqualFold(strings.TrimSpace(item), value) {
				return
			}
		}
	}
	header.Add("Vary", value)
}
