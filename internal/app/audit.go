package app

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"aster-gateway/internal/apierror"
	"aster-gateway/internal/audit"
	"aster-gateway/internal/httpx"
	"aster-gateway/internal/identity"
)

// auditEventsResponse 包装管理端审计事件列表。
type auditEventsResponse struct {
	// Data 是按时间和 ID 稳定倒序返回的审计事件。
	Data []audit.Event `json:"data"`
}

// registerAuditRoutes 注册管理员审计事件只读查询接口。
func registerAuditRoutes(
	mux *http.ServeMux,
	logger *slog.Logger,
	identityService *identity.Service,
	auditService *audit.Service,
) {
	// 审计读取只允许管理员，不生成新的审计写事件。
	mux.HandleFunc("/api/v1/admin/audit-events", method(http.MethodGet,
		authenticate(logger, identityService, requireAdmin(func(w http.ResponseWriter, r *http.Request, _ identity.User) {
			if auditService == nil {
				httpx.WriteError(w, errors.New("audit service is unavailable"))
				return
			}
			// 1. limit 缺失时保留零值，由服务层应用默认条数。
			limit := 0
			if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
				parsed, err := strconv.Atoi(rawLimit)
				if err != nil {
					httpx.WriteError(w, apierror.New(http.StatusBadRequest, apierror.CodeInvalidRequest, "limit must be an integer"))
					return
				}
				limit = parsed
			}
			// 2. 服务层校验固定动作、结果、标识长度和数量上限。
			events, err := auditService.List(r.Context(), audit.ListOptions{
				Action:      audit.Action(strings.TrimSpace(r.URL.Query().Get("action"))),
				Outcome:     audit.Outcome(strings.TrimSpace(r.URL.Query().Get("outcome"))),
				ActorUserID: r.URL.Query().Get("actor_user_id"),
				APITokenID:  r.URL.Query().Get("api_token_id"),
				Limit:       limit,
			})
			if err != nil {
				var validationErr *audit.ValidationError
				if errors.As(err, &validationErr) {
					httpx.WriteError(w, apierror.New(http.StatusBadRequest, apierror.CodeInvalidRequest, validationErr.Message))
					return
				}
				logger.Error("audit event query failed", "error", err)
				httpx.WriteError(w, err)
				return
			}
			httpx.WriteJSON(w, http.StatusOK, auditEventsResponse{Data: events})
		})),
	))
}

// appendRequestAudit 根据固定方法和路径映射请求结果并追加审计事件。
func appendRequestAudit(
	logger *slog.Logger,
	service *audit.Service,
	r *http.Request,
	status int,
) {
	// 1. 没有服务或当前方法路径不属于审计白名单时直接结束。
	if service == nil {
		return
	}
	action, subjectType, subjectID, ok := auditedRequest(r.Method, r.URL.Path)
	if !ok {
		return
	}
	metadata := metadataFrom(r)
	if metadata == nil {
		logger.Error("audit request metadata is unavailable", "action", action)
		return
	}
	// 2. 处理器补充的成功主体优先于从路径推导的成员主体。
	if metadata.subjectType != "" {
		subjectType = metadata.subjectType
		subjectID = metadata.subjectID
	}
	// 3. 客户端断开不应取消审计写入，同时用短超时限制数据库异常时的占用。
	auditContext, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Second)
	defer cancel()
	event, err := service.Record(auditContext, audit.RecordInput{
		RequestID:   metadata.requestID,
		ActorUserID: metadata.actorUserID,
		APITokenID:  metadata.apiTokenID,
		Action:      action,
		Outcome:     auditOutcome(status),
		SubjectType: subjectType,
		SubjectID:   subjectID,
		SourceIP:    metadata.sourceIP,
		HTTPStatus:  status,
	})
	if err != nil {
		// 只记录固定动作和随机请求 ID，不记录请求头、查询或正文。
		logger.Error("audit event append failed", "request_id", metadata.requestID, "action", action, "error", err)
		return
	}
	logger.Debug("audit event appended", "event_id", event.ID, "request_id", event.RequestID, "action", event.Action)
}

// auditedRequest 把精确 HTTP 方法和路径映射为固定动作及可推导资源主体。
func auditedRequest(method, path string) (audit.Action, string, string, bool) {
	// 1. 集合动作和模型动作使用精确路径匹配。
	switch {
	case method == http.MethodPost && path == "/api/v1/auth/login":
		return audit.ActionLogin, "", "", true
	case method == http.MethodPost && path == "/api/v1/admin/users":
		return audit.ActionUserCreate, "user", "", true
	case method == http.MethodPost && path == "/api/v1/admin/api-tokens":
		return audit.ActionAPITokenCreate, "api_token", "", true
	case method == http.MethodPost && path == "/api/v1/admin/channels":
		return audit.ActionChannelCreate, "provider_channel", "", true
	case method == http.MethodPost && path == "/v1/chat/completions":
		return audit.ActionChatCompletions, "", "", true
	case method == http.MethodPost && path == "/v1/responses":
		return audit.ActionResponses, "", "", true
	}

	// 2. 用户成员写操作只接受固定 status 子资源。
	if strings.HasPrefix(path, "/api/v1/admin/users/") {
		member := strings.TrimPrefix(path, "/api/v1/admin/users/")
		parts := strings.Split(member, "/")
		if len(parts) == 2 && parts[0] != "" && parts[1] == "status" && method == http.MethodPatch {
			return audit.ActionUserStatusUpdate, "user", parts[0], true
		}
	}

	// 3. API 令牌成员路径只接受一层 ID 和可选 quota 子资源。
	if strings.HasPrefix(path, "/api/v1/admin/api-tokens/") {
		member := strings.TrimPrefix(path, "/api/v1/admin/api-tokens/")
		parts := strings.Split(member, "/")
		if len(parts) == 1 && parts[0] != "" && method == http.MethodDelete {
			return audit.ActionAPITokenRevoke, "api_token", parts[0], true
		}
		if len(parts) == 2 && parts[0] != "" && parts[1] == "quota" && method == http.MethodPut {
			return audit.ActionAPITokenQuotaUpdate, "api_token", parts[0], true
		}
	}

	// 4. 渠道成员写操作只接受固定子资源。
	if strings.HasPrefix(path, "/api/v1/admin/channels/") {
		member := strings.TrimPrefix(path, "/api/v1/admin/channels/")
		parts := strings.Split(member, "/")
		if len(parts) == 2 && parts[0] != "" {
			switch parts[1] {
			case "status":
				if method != http.MethodPatch {
					break
				}
				return audit.ActionChannelStatusUpdate, "provider_channel", parts[0], true
			case "credential":
				if method != http.MethodPut {
					break
				}
				return audit.ActionChannelCredentialRotate, "provider_channel", parts[0], true
			case "routing":
				if method != http.MethodPut {
					break
				}
				return audit.ActionChannelRoutingUpdate, "provider_channel", parts[0], true
			}
		}
	}
	return "", "", "", false
}

// auditOutcome 根据最终 HTTP 状态码生成稳定结果类别。
func auditOutcome(status int) audit.Outcome {
	// 权限和流量拒绝与普通输入拒绝分开，便于安全告警筛选。
	switch {
	case status >= 200 && status < 300:
		return audit.OutcomeSuccess
	case status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusTooManyRequests:
		return audit.OutcomeDenied
	case status >= 400 && status < 500:
		return audit.OutcomeRejected
	default:
		return audit.OutcomeFailure
	}
}
