package app

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"

	"aster-gateway/internal/apierror"
	"aster-gateway/internal/httpx"
	"aster-gateway/internal/identity"
	"aster-gateway/internal/usage"
)

// usageResponse 包装管理端已结算用量列表。
type usageResponse struct {
	// Data 是按结算时间倒序返回的用量记录。
	Data []usage.Record `json:"data"`
}

// registerUsageRoutes 注册管理员已结算用量查询接口。
func registerUsageRoutes(
	mux *http.ServeMux,
	logger *slog.Logger,
	identityService *identity.Service,
	usageService *usage.Service,
) {
	// 1. 路由同时应用固定 GET 方法、后台身份和管理员角色约束。
	mux.HandleFunc("/api/v1/admin/usage", method(http.MethodGet,
		authenticate(logger, identityService, requireAdmin(func(w http.ResponseWriter, r *http.Request, _ identity.User) {
			if usageService == nil {
				httpx.WriteError(w, errors.New("usage service is unavailable"))
				return
			}
			// 2. limit 省略时由领域服务应用默认值，显式值必须是十进制整数。
			limit := 0
			if rawLimit := r.URL.Query().Get("limit"); rawLimit != "" {
				parsed, err := strconv.Atoi(rawLimit)
				if err != nil {
					httpx.WriteError(w, apierror.New(http.StatusBadRequest, apierror.CodeInvalidRequest, "limit must be an integer"))
					return
				}
				limit = parsed
			}
			// 3. 查询只接受用户、API 令牌和数量三个固定筛选条件。
			records, err := usageService.List(r.Context(), usage.ListOptions{
				UserID:     r.URL.Query().Get("user_id"),
				APITokenID: r.URL.Query().Get("api_token_id"),
				Limit:      limit,
			})
			if err != nil {
				var validationErr *usage.ValidationError
				if errors.As(err, &validationErr) {
					httpx.WriteError(w, apierror.New(http.StatusBadRequest, apierror.CodeInvalidRequest, validationErr.Message))
					return
				}
				logger.Error("usage query failed", "error", err)
				httpx.WriteError(w, err)
				return
			}
			httpx.WriteJSON(w, http.StatusOK, usageResponse{Data: records})
		})),
	))
}
