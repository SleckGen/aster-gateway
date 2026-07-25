package app

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"aster-gateway/internal/apierror"
	"aster-gateway/internal/apitoken"
	"aster-gateway/internal/httpx"
	"aster-gateway/internal/identity"
)

// createAPITokenRequest 是管理员创建下游 API 令牌的请求。
type createAPITokenRequest struct {
	// UserID 是令牌所属的启用用户 ID。
	UserID string `json:"user_id"`
	// Name 是便于管理员识别用途的名称。
	Name string `json:"name"`
	// ExpiresAt 是可选的令牌失效时间。
	ExpiresAt *time.Time `json:"expires_at"`
}

// createAPITokenResponse 包含只出现一次的完整令牌和公开元数据。
type createAPITokenResponse struct {
	// Token 是调用方必须立即安全保存的完整令牌。
	Token string `json:"token"`
	// APIToken 是不包含 secret 摘要的公开实体。
	APIToken apitoken.Token `json:"api_token"`
}

// apiTokensResponse 包装 API 令牌元数据列表。
type apiTokensResponse struct {
	// Data 是按稳定顺序返回的令牌集合。
	Data []apitoken.Token `json:"data"`
}

// registerAPITokenRoutes 注册管理员 API 令牌创建、列表和撤销接口。
func registerAPITokenRoutes(
	mux *http.ServeMux,
	logger *slog.Logger,
	identityService *identity.Service,
	tokenService *apitoken.Service,
) {
	// 1. 集合路由根据 HTTP 方法分派列表和创建操作。
	mux.HandleFunc("/api/v1/admin/api-tokens", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			authenticate(logger, identityService, requireAdmin(func(w http.ResponseWriter, r *http.Request, _ identity.User) {
				// 依赖缺失属于服务端组装错误，不伪装成空列表。
				if tokenService == nil {
					httpx.WriteError(w, errors.New("API token service is unavailable"))
					return
				}
				// user_id 是可选筛选条件，领域服务负责清理。
				tokens, err := tokenService.List(r.Context(), r.URL.Query().Get("user_id"))
				if err != nil {
					writeAPITokenError(w, logger, err)
					return
				}
				httpx.WriteJSON(w, http.StatusOK, apiTokensResponse{Data: tokens})
			}))(w, r)
		case http.MethodPost:
			authenticate(logger, identityService, requireAdmin(func(w http.ResponseWriter, r *http.Request, _ identity.User) {
				if tokenService == nil {
					httpx.WriteError(w, errors.New("API token service is unavailable"))
					return
				}
				// request 只包含归属、名称和可选过期时间，不接受客户端提供 secret。
				var request createAPITokenRequest
				if err := httpx.DecodeJSON(w, r, &request); err != nil {
					httpx.WriteError(w, apierror.New(http.StatusBadRequest, apierror.CodeInvalidRequest, "invalid request body"))
					return
				}
				// created.Plaintext 只允许进入本次创建响应。
				created, err := tokenService.Create(r.Context(), request.UserID, request.Name, request.ExpiresAt)
				if err != nil {
					writeAPITokenError(w, logger, err)
					return
				}
				// no-store 阻止浏览器和中间缓存保存一次性明文令牌。
				w.Header().Set("Cache-Control", "no-store")
				httpx.WriteJSON(w, http.StatusCreated, createAPITokenResponse{
					Token:    created.Plaintext,
					APIToken: created.Token,
				})
			}))(w, r)
		default:
			// 集合路由仅支持读取和创建。
			w.Header().Set("Allow", http.MethodGet+", "+http.MethodPost)
			httpx.WriteError(w, apierror.New(http.StatusMethodNotAllowed, apierror.CodeMethodNotAllowed, "method not allowed"))
		}
	})

	// 2. 成员路由只支持 DELETE，并复用后台 JWT 与管理员校验。
	mux.HandleFunc("/api/v1/admin/api-tokens/", method(http.MethodDelete,
		authenticate(logger, identityService, requireAdmin(func(w http.ResponseWriter, r *http.Request, _ identity.User) {
			if tokenService == nil {
				httpx.WriteError(w, errors.New("API token service is unavailable"))
				return
			}
			// id 从固定路径前缀后提取，额外层级一律视为不存在。
			id := strings.TrimPrefix(r.URL.Path, "/api/v1/admin/api-tokens/")
			if id == "" || strings.Contains(id, "/") {
				httpx.WriteError(w, apierror.New(http.StatusNotFound, apierror.CodeTokenNotFound, "API token not found"))
				return
			}
			if err := tokenService.Revoke(r.Context(), id); err != nil {
				writeAPITokenError(w, logger, err)
				return
			}
			// 成功撤销不返回响应体，重复撤销同样返回 204。
			w.WriteHeader(http.StatusNoContent)
		})),
	))
}

// writeAPITokenError 把令牌领域错误映射为稳定管理 API 契约。
func writeAPITokenError(w http.ResponseWriter, logger *slog.Logger, err error) {
	// validationErr 用于提取可安全公开的输入提示。
	var validationErr *apitoken.ValidationError
	// 已知领域错误使用固定状态码，未知错误只记录服务端日志。
	switch {
	case errors.Is(err, apitoken.ErrOwnerUnavailable):
		httpx.WriteError(w, apierror.New(http.StatusBadRequest, apierror.CodeTokenOwnerUnavailable, "token owner is unavailable"))
	case errors.Is(err, apitoken.ErrTokenNotFound):
		httpx.WriteError(w, apierror.New(http.StatusNotFound, apierror.CodeTokenNotFound, "API token not found"))
	case errors.As(err, &validationErr):
		httpx.WriteError(w, apierror.New(http.StatusBadRequest, apierror.CodeInvalidRequest, validationErr.Message))
	default:
		logger.Error("API token operation failed", "error", err)
		httpx.WriteError(w, err)
	}
}
