package app

import (
	"bytes"
	"encoding/json"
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
	// OutputTokenLimit 是可选的令牌全生命周期输出额度；null 表示无限。
	OutputTokenLimit *int64 `json:"output_token_limit"`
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

// updateAPITokenQuotaRequest 保存额度更新字段的原始 JSON，以区分缺失与显式 null。
type updateAPITokenQuotaRequest struct {
	// OutputTokenLimit 是有限正整数或表示无限额度的 null。
	OutputTokenLimit json.RawMessage `json:"output_token_limit"`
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
				created, err := tokenService.CreateWithQuota(
					r.Context(),
					request.UserID,
					request.Name,
					request.ExpiresAt,
					request.OutputTokenLimit,
				)
				if err != nil {
					writeAPITokenError(w, logger, err)
					return
				}
				setAuditSubject(r, "api_token", created.Token.ID)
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

	// 2. 成员路由分派令牌撤销与额度更新，并复用后台 JWT 与管理员校验。
	mux.HandleFunc("/api/v1/admin/api-tokens/", authenticate(logger, identityService,
		requireAdmin(func(w http.ResponseWriter, r *http.Request, _ identity.User) {
			if tokenService == nil {
				httpx.WriteError(w, errors.New("API token service is unavailable"))
				return
			}
			// 3. 解析固定的一层令牌 ID 和可选 quota 子资源。
			memberPath := strings.TrimPrefix(r.URL.Path, "/api/v1/admin/api-tokens/")
			parts := strings.Split(memberPath, "/")
			if len(parts) < 1 || len(parts) > 2 || parts[0] == "" || (len(parts) == 2 && parts[1] != "quota") {
				httpx.WriteError(w, apierror.New(http.StatusNotFound, apierror.CodeTokenNotFound, "API token not found"))
				return
			}
			id := parts[0]
			if len(parts) == 1 {
				if r.Method != http.MethodDelete {
					w.Header().Set("Allow", http.MethodDelete)
					httpx.WriteError(w, apierror.New(http.StatusMethodNotAllowed, apierror.CodeMethodNotAllowed, "method not allowed"))
					return
				}
				if err := tokenService.Revoke(r.Context(), id); err != nil {
					writeAPITokenError(w, logger, err)
					return
				}
				// 成功撤销不返回响应体，重复撤销同样返回 204。
				w.WriteHeader(http.StatusNoContent)
				return
			}

			// 4. quota 子资源只支持 PUT，并要求显式提供可为 null 的额度字段。
			if r.Method != http.MethodPut {
				w.Header().Set("Allow", http.MethodPut)
				httpx.WriteError(w, apierror.New(http.StatusMethodNotAllowed, apierror.CodeMethodNotAllowed, "method not allowed"))
				return
			}
			var request updateAPITokenQuotaRequest
			if err := httpx.DecodeJSON(w, r, &request); err != nil || len(request.OutputTokenLimit) == 0 {
				httpx.WriteError(w, apierror.New(http.StatusBadRequest, apierror.CodeInvalidRequest, "output_token_limit is required"))
				return
			}
			var outputTokenLimit *int64
			if !bytes.Equal(bytes.TrimSpace(request.OutputTokenLimit), []byte("null")) {
				var value int64
				if err := json.Unmarshal(request.OutputTokenLimit, &value); err != nil {
					httpx.WriteError(w, apierror.New(http.StatusBadRequest, apierror.CodeInvalidRequest, "output_token_limit must be an integer or null"))
					return
				}
				outputTokenLimit = &value
			}
			token, err := tokenService.SetQuota(r.Context(), id, outputTokenLimit)
			if err != nil {
				writeAPITokenError(w, logger, err)
				return
			}
			httpx.WriteJSON(w, http.StatusOK, token)
		})))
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
	case errors.Is(err, apitoken.ErrQuotaConflict):
		httpx.WriteError(w, apierror.New(http.StatusConflict, apierror.CodeTokenQuotaConflict, "output token quota conflicts with current usage"))
	case errors.As(err, &validationErr):
		httpx.WriteError(w, apierror.New(http.StatusBadRequest, apierror.CodeInvalidRequest, validationErr.Message))
	default:
		logger.Error("API token operation failed", "error", err)
		httpx.WriteError(w, err)
	}
}
