package app

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"aster-gateway/internal/abuse"
	"aster-gateway/internal/apierror"
	"aster-gateway/internal/httpx"
	"aster-gateway/internal/identity"
)

// loginRequest 是后台用户登录请求。
type loginRequest struct {
	// Email 是后台用户邮箱。
	Email string `json:"email"`
	// Password 是仅用于本次比较的明文密码。
	Password string `json:"password"`
}

// loginResponse 是登录成功后返回的令牌和用户信息。
type loginResponse struct {
	// AccessToken 是新签发的后台 JWT。
	AccessToken string `json:"access_token"`
	// TokenType 固定为 Bearer。
	TokenType string `json:"token_type"`
	// ExpiresIn 是访问令牌有效秒数。
	ExpiresIn int64 `json:"expires_in"`
	// User 是通过认证的公开用户实体。
	User identity.User `json:"user"`
}

// userResponse 包装单个公开用户实体。
type userResponse struct {
	// User 是响应中的用户数据。
	User identity.User `json:"user"`
}

// usersResponse 包装用户列表，空结果编码为 JSON 空数组。
type usersResponse struct {
	// Data 是按稳定顺序返回的用户集合。
	Data []identity.User `json:"data"`
}

// createUserRequest 是管理员创建后台用户的请求。
type createUserRequest struct {
	// Email 是新用户登录邮箱。
	Email string `json:"email"`
	// Password 是新用户初始明文密码。
	Password string `json:"password"`
	// Role 是 admin 或 operator。
	Role identity.Role `json:"role"`
}

// updateUserStatusRequest 是管理员启用或停用后台用户的请求。
type updateUserStatusRequest struct {
	// Status 是用户更新后的 active 或 disabled 状态。
	Status identity.Status `json:"status"`
}

// registerIdentityRoutes 注册登录、当前用户和管理员用户管理接口。
func registerIdentityRoutes(
	mux *http.ServeMux,
	logger *slog.Logger,
	service *identity.Service,
	controls *abuse.Controls,
) {
	// 1. 登录接口严格解码凭据并签发 JWT。
	mux.HandleFunc("/api/v1/auth/login", method(http.MethodPost, func(w http.ResponseWriter, r *http.Request) {
		if service == nil {
			httpx.WriteError(w, errors.New("identity service is unavailable"))
			return
		}
		// 来源地址总限制在解析正文和执行高成本密码哈希前生效。
		if controls != nil {
			decision := controls.AllowLoginIP(requestSourceIP(r))
			if !decision.Allowed {
				writeManagementRateLimit(w, decision.RetryAfter)
				return
			}
		}
		// request 只在当前请求生命周期内保存明文密码。
		var request loginRequest
		if err := httpx.DecodeJSON(w, r, &request); err != nil {
			httpx.WriteError(w, apierror.New(http.StatusBadRequest, apierror.CodeInvalidRequest, "invalid request body"))
			return
		}
		// 规范化邮箱只以 SHA-256 摘要进入限制器，内存中不保存邮箱原文。
		identityKey := ""
		if controls != nil {
			identityKey = abuse.LoginIdentityKey(requestSourceIP(r), request.Email)
			decision := controls.AllowLoginIdentity(identityKey)
			if !decision.Allowed {
				writeManagementRateLimit(w, decision.RetryAfter)
				return
			}
		}
		// result 包含一次登录结果，不会写入日志。
		result, err := service.Login(r.Context(), request.Email, request.Password)
		if err != nil {
			writeIdentityError(w, logger, err)
			return
		}
		// 成功认证清除当前组合失败窗口，并把可信用户关联到审计事件。
		if controls != nil {
			controls.ResetLoginIdentity(identityKey)
		}
		setAuditActor(r, result.User.ID)
		setAuditSubject(r, "user", result.User.ID)
		httpx.WriteJSON(w, http.StatusOK, loginResponse{
			AccessToken: result.AccessToken,
			TokenType:   "Bearer",
			ExpiresIn:   result.ExpiresIn,
			User:        result.User,
		})
	}))

	// 2. 当前用户接口要求有效 Bearer JWT。
	mux.HandleFunc("/api/v1/auth/me", method(http.MethodGet,
		authenticate(logger, service, func(w http.ResponseWriter, _ *http.Request, user identity.User) {
			httpx.WriteJSON(w, http.StatusOK, userResponse{User: user})
		}),
	))

	// 3. 用户集合接口根据 HTTP 方法分派列表和创建操作。
	mux.HandleFunc("/api/v1/admin/users", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			authenticate(logger, service, requireAdmin(func(w http.ResponseWriter, r *http.Request, _ identity.User) {
				// 只有数据库中的当前角色为 admin 才会到达此处。
				users, err := service.ListUsers(r.Context())
				if err != nil {
					writeIdentityError(w, logger, err)
					return
				}
				httpx.WriteJSON(w, http.StatusOK, usersResponse{Data: users})
			}))(w, r)
		case http.MethodPost:
			authenticate(logger, service, requireAdmin(func(w http.ResponseWriter, r *http.Request, _ identity.User) {
				// request 保存本次创建输入，明文密码不会进入响应或日志。
				var request createUserRequest
				if err := httpx.DecodeJSON(w, r, &request); err != nil {
					httpx.WriteError(w, apierror.New(http.StatusBadRequest, apierror.CodeInvalidRequest, "invalid request body"))
					return
				}
				user, err := service.CreateUser(r.Context(), request.Email, request.Password, request.Role)
				if err != nil {
					writeIdentityError(w, logger, err)
					return
				}
				setAuditSubject(r, "user", user.ID)
				httpx.WriteJSON(w, http.StatusCreated, userResponse{User: user})
			}))(w, r)
		default:
			// 集合资源只支持读取和创建。
			w.Header().Set("Allow", http.MethodGet+", "+http.MethodPost)
			httpx.WriteError(w, apierror.New(http.StatusMethodNotAllowed, apierror.CodeMethodNotAllowed, "method not allowed"))
		}
	})

	// 4. 用户成员接口只允许管理员更新固定 status 子资源。
	mux.HandleFunc("/api/v1/admin/users/", authenticate(logger, service,
		requireAdmin(func(w http.ResponseWriter, r *http.Request, actor identity.User) {
			// 5. 成员路径必须恰好包含用户 ID 和 status 子资源。
			memberPath := strings.TrimPrefix(r.URL.Path, "/api/v1/admin/users/")
			parts := strings.Split(memberPath, "/")
			if len(parts) != 2 || parts[0] == "" || parts[1] != "status" {
				httpx.WriteError(w, apierror.New(http.StatusNotFound, apierror.CodeUserNotFound, "user not found"))
				return
			}
			if r.Method != http.MethodPatch {
				w.Header().Set("Allow", http.MethodPatch)
				httpx.WriteError(w, apierror.New(http.StatusMethodNotAllowed, apierror.CodeMethodNotAllowed, "method not allowed"))
				return
			}

			// 6. 严格解码状态，并阻止当前管理员主动销毁自己的管理会话。
			var request updateUserStatusRequest
			if err := httpx.DecodeJSON(w, r, &request); err != nil {
				httpx.WriteError(w, apierror.New(http.StatusBadRequest, apierror.CodeInvalidRequest, "invalid request body"))
				return
			}
			userID := parts[0]
			if userID == actor.ID && request.Status == identity.StatusDisabled {
				httpx.WriteError(w, apierror.New(
					http.StatusConflict,
					apierror.CodeCannotDisableCurrentUser,
					"current user cannot be disabled",
				))
				return
			}

			// 7. 领域服务校验枚举并返回最新公开实体，审计主体使用可信路径 ID。
			user, err := service.SetUserStatus(r.Context(), userID, request.Status)
			if err != nil {
				writeIdentityError(w, logger, err)
				return
			}
			setAuditSubject(r, "user", user.ID)
			httpx.WriteJSON(w, http.StatusOK, userResponse{User: user})
		})))
}

// authenticatedHandler 是已经解析出可信当前用户的业务处理器签名。
type authenticatedHandler func(http.ResponseWriter, *http.Request, identity.User)

// authenticate 验证 Bearer JWT、重新读取用户并向下游传递可信身份。
func authenticate(logger *slog.Logger, service *identity.Service, next authenticatedHandler) http.HandlerFunc {
	// 返回闭包以保留身份服务、日志器和下游处理器。
	return func(w http.ResponseWriter, r *http.Request) {
		// 1. 缺少服务依赖属于内部配置错误。
		if service == nil {
			httpx.WriteError(w, errors.New("identity service is unavailable"))
			return
		}
		// 2. 严格提取 Authorization Bearer 令牌。
		token, ok := bearerToken(r.Header.Get("Authorization"))
		if !ok {
			httpx.WriteError(w, apierror.New(http.StatusUnauthorized, apierror.CodeUnauthorized, "authentication required"))
			return
		}
		// 3. 验证 JWT 并根据数据库当前状态解析用户。
		user, err := service.Resolve(r.Context(), token)
		if err != nil {
			if errors.Is(err, identity.ErrInvalidToken) {
				// 所有无效令牌状态都返回统一的 401，避免泄露原因。
				httpx.WriteError(w, apierror.New(http.StatusUnauthorized, apierror.CodeUnauthorized, "authentication required"))
				return
			}
			logger.Error("authentication failed", "error", err)
			httpx.WriteError(w, err)
			return
		}
		// 4. 把可信用户写入请求审计元数据，不保存原始 JWT。
		setAuditActor(r, user.ID)
		// 5. 仅把可信用户传递给业务处理器，不传递原始 JWT。
		next(w, r, user)
	}
}

// requireAdmin 在已认证用户之上增加管理员角色约束。
func requireAdmin(next authenticatedHandler) authenticatedHandler {
	// 返回闭包以在不重复路由代码的情况下叠加角色检查。
	return func(w http.ResponseWriter, r *http.Request, user identity.User) {
		// 角色来自数据库当前用户实体，而不是 JWT 中的历史声明。
		if user.Role != identity.RoleAdmin {
			httpx.WriteError(w, apierror.New(http.StatusForbidden, apierror.CodeForbidden, "insufficient permissions"))
			return
		}
		// 管理员校验通过后继续执行受保护操作。
		next(w, r, user)
	}
}

// bearerToken 严格解析 Authorization 头中的 Bearer 方案和令牌值。
func bearerToken(header string) (string, bool) {
	// Fields 会规范化空白，但仍要求恰好两个组成部分。
	parts := strings.Fields(header)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") || parts[1] == "" {
		return "", false
	}
	return parts[1], true
}

// writeIdentityError 把身份领域错误映射为稳定 API 契约，并记录未知内部错误。
func writeIdentityError(w http.ResponseWriter, logger *slog.Logger, err error) {
	// validationErr 用于识别可以安全返回的输入校验消息。
	var validationErr *identity.ValidationError
	// 按领域错误类别选择固定状态码和公开错误码。
	switch {
	case errors.Is(err, identity.ErrInvalidCredentials):
		httpx.WriteError(w, apierror.New(http.StatusUnauthorized, apierror.CodeInvalidCredentials, "invalid email or password"))
	case errors.Is(err, identity.ErrEmailConflict):
		httpx.WriteError(w, apierror.New(http.StatusConflict, apierror.CodeEmailConflict, "email already exists"))
	case errors.Is(err, identity.ErrUserNotFound):
		httpx.WriteError(w, apierror.New(http.StatusNotFound, apierror.CodeUserNotFound, "user not found"))
	case errors.As(err, &validationErr):
		httpx.WriteError(w, apierror.New(http.StatusBadRequest, apierror.CodeInvalidRequest, validationErr.Message))
	default:
		logger.Error("identity operation failed", "error", err)
		httpx.WriteError(w, err)
	}
}
