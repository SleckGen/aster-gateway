package app

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"aster-gateway/internal/apierror"
	"aster-gateway/internal/httpx"
	"aster-gateway/internal/identity"
	"aster-gateway/internal/provider"
	openaiupstream "aster-gateway/internal/upstream/openai"
)

// createProviderChannelRequest 是管理员创建上游渠道的请求。
type createProviderChannelRequest struct {
	// Name 是渠道显示名称。
	Name string `json:"name"`
	// Provider 是服务商协议类型。
	Provider provider.Kind `json:"provider"`
	// BaseURL 是上游 API 根地址。
	BaseURL string `json:"base_url"`
	// Credential 是只用于本次加密写入的上游凭据。
	Credential string `json:"credential"`
	// Status 是可选初始状态，空值默认为禁用。
	Status provider.Status `json:"status"`
	// Priority 是可选路由优先级；省略时使用领域默认值。
	Priority *int `json:"priority"`
	// Weight 是可选相对路由权重；省略时使用领域默认值。
	Weight *int `json:"weight"`
}

// providerChannelsResponse 包装公开渠道列表。
type providerChannelsResponse struct {
	// Data 是按稳定顺序返回的渠道集合。
	Data []provider.Channel `json:"data"`
}

// providerModelsResponse 包装指定渠道实时发现的模型集合。
type providerModelsResponse struct {
	// ChannelID 是本次模型发现使用的渠道。
	ChannelID string `json:"channel_id"`
	// Data 是按模型 ID 稳定排序的官方模型元数据。
	Data []openaiupstream.Model `json:"data"`
}

// updateProviderChannelStatusRequest 是管理员切换渠道状态的请求。
type updateProviderChannelStatusRequest struct {
	// Status 是目标启用或禁用状态。
	Status provider.Status `json:"status"`
}

// updateProviderChannelRoutingRequest 是管理员完整替换渠道路由配置的请求。
type updateProviderChannelRoutingRequest struct {
	// Priority 是必填路由优先级。
	Priority *int `json:"priority"`
	// Weight 是必填相对路由权重。
	Weight *int `json:"weight"`
}

// rotateProviderCredentialRequest 是管理员轮换上游凭据的请求。
type rotateProviderCredentialRequest struct {
	// Credential 是只用于替换密文的新凭据。
	Credential string `json:"credential"`
}

// registerProviderChannelRoutes 注册渠道创建、列表、启停和凭据轮换接口。
func registerProviderChannelRoutes(
	mux *http.ServeMux,
	logger *slog.Logger,
	identityService *identity.Service,
	channelService *provider.Service,
	openAIClient *openaiupstream.Client,
) {
	// 1. 集合路由根据方法分派列表和创建操作。
	mux.HandleFunc("/api/v1/admin/channels", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			authenticate(logger, identityService, requireAdmin(func(w http.ResponseWriter, r *http.Request, _ identity.User) {
				if channelService == nil {
					httpx.WriteError(w, errors.New("provider channel service is unavailable"))
					return
				}
				channels, err := channelService.List(r.Context())
				if err != nil {
					writeProviderChannelError(w, logger, err)
					return
				}
				httpx.WriteJSON(w, http.StatusOK, providerChannelsResponse{Data: channels})
			}))(w, r)
		case http.MethodPost:
			// 创建请求包含上游凭据，认证失败和校验失败响应同样禁止缓存。
			w.Header().Set("Cache-Control", "no-store")
			authenticate(logger, identityService, requireAdmin(func(w http.ResponseWriter, r *http.Request, _ identity.User) {
				if channelService == nil {
					httpx.WriteError(w, errors.New("provider channel service is unavailable"))
					return
				}
				// request 的凭据只在当前处理栈中短暂存在。
				var request createProviderChannelRequest
				if err := httpx.DecodeJSON(w, r, &request); err != nil {
					httpx.WriteError(w, apierror.New(http.StatusBadRequest, apierror.CodeInvalidRequest, "invalid request body"))
					return
				}
				channel, err := channelService.Create(r.Context(), provider.CreateInput{
					Name:       request.Name,
					Provider:   request.Provider,
					BaseURL:    request.BaseURL,
					Credential: request.Credential,
					Status:     request.Status,
					Priority:   request.Priority,
					Weight:     request.Weight,
				})
				if err != nil {
					writeProviderChannelError(w, logger, err)
					return
				}
				setAuditSubject(r, "provider_channel", channel.ID)
				// 响应禁止缓存且只包含公开渠道元数据。
				w.Header().Set("Cache-Control", "no-store")
				httpx.WriteJSON(w, http.StatusCreated, channel)
			}))(w, r)
		default:
			w.Header().Set("Allow", http.MethodGet+", "+http.MethodPost)
			httpx.WriteError(w, apierror.New(http.StatusMethodNotAllowed, apierror.CodeMethodNotAllowed, "method not allowed"))
		}
	})

	// 2. 成员路由解析固定 ID 和操作后缀。
	memberHandler := authenticate(logger, identityService,
		requireAdmin(func(w http.ResponseWriter, r *http.Request, _ identity.User) {
			if channelService == nil {
				httpx.WriteError(w, errors.New("provider channel service is unavailable"))
				return
			}
			suffix := strings.TrimPrefix(r.URL.Path, "/api/v1/admin/channels/")
			parts := strings.Split(suffix, "/")
			if len(parts) != 2 || parts[0] == "" {
				httpx.WriteError(w, apierror.New(http.StatusNotFound, apierror.CodeChannelNotFound, "provider channel not found"))
				return
			}
			// models 使用 GET 实时读取启用 OpenAI 渠道可访问的官方模型。
			if parts[1] == "models" {
				if r.Method != http.MethodGet {
					w.Header().Set("Allow", http.MethodGet)
					httpx.WriteError(w, apierror.New(http.StatusMethodNotAllowed, apierror.CodeMethodNotAllowed, "method not allowed"))
					return
				}
				if openAIClient == nil {
					httpx.WriteError(w, errors.New("OpenAI upstream client is unavailable"))
					return
				}
				// 1. 在凭据解密前确认渠道使用 OpenAI 协议，阻止其他服务商密钥进入 OpenAI 客户端。
				resolved, err := channelService.ResolveForKind(r.Context(), parts[0], provider.KindOpenAI)
				if err != nil {
					writeProviderChannelError(w, logger, err)
					return
				}
				// 2. 只有协议匹配且启用的渠道才会执行既有 OpenAI 模型发现流程。
				models, err := openAIClient.ListModels(r.Context(), resolved)
				if err != nil {
					writeOpenAIError(w, logger, err)
					return
				}
				w.Header().Set("Cache-Control", "no-store")
				httpx.WriteJSON(w, http.StatusOK, providerModelsResponse{
					ChannelID: resolved.Channel.ID,
					Data:      models,
				})
				return
			}
			// status 使用 PATCH 并返回更新后的公开实体。
			if parts[1] == "status" {
				if r.Method != http.MethodPatch {
					w.Header().Set("Allow", http.MethodPatch)
					httpx.WriteError(w, apierror.New(http.StatusMethodNotAllowed, apierror.CodeMethodNotAllowed, "method not allowed"))
					return
				}
				var request updateProviderChannelStatusRequest
				if err := httpx.DecodeJSON(w, r, &request); err != nil {
					httpx.WriteError(w, apierror.New(http.StatusBadRequest, apierror.CodeInvalidRequest, "invalid request body"))
					return
				}
				channel, err := channelService.SetStatus(r.Context(), parts[0], request.Status)
				if err != nil {
					writeProviderChannelError(w, logger, err)
					return
				}
				httpx.WriteJSON(w, http.StatusOK, channel)
				return
			}
			// routing 使用 PUT 一次性原子替换优先级和权重。
			if parts[1] == "routing" {
				if r.Method != http.MethodPut {
					w.Header().Set("Allow", http.MethodPut)
					httpx.WriteError(w, apierror.New(http.StatusMethodNotAllowed, apierror.CodeMethodNotAllowed, "method not allowed"))
					return
				}
				// 1. 指针字段用于区分必填零优先级与字段缺失。
				var request updateProviderChannelRoutingRequest
				if err := httpx.DecodeJSON(w, r, &request); err != nil {
					httpx.WriteError(w, apierror.New(http.StatusBadRequest, apierror.CodeInvalidRequest, "invalid request body"))
					return
				}
				if request.Priority == nil || request.Weight == nil {
					httpx.WriteError(w, apierror.New(http.StatusBadRequest, apierror.CodeInvalidRequest, "priority and weight are required"))
					return
				}
				// 2. 服务层统一校验范围，仓储层使用单条语句写入两个字段。
				channel, err := channelService.SetRouting(
					r.Context(),
					parts[0],
					*request.Priority,
					*request.Weight,
				)
				if err != nil {
					writeProviderChannelError(w, logger, err)
					return
				}
				// 3. 响应只返回包含新路由配置的公开渠道实体。
				httpx.WriteJSON(w, http.StatusOK, channel)
				return
			}
			// credential 使用 PUT 幂等替换，不返回任何凭据内容。
			if parts[1] == "credential" {
				if r.Method != http.MethodPut {
					w.Header().Set("Allow", http.MethodPut)
					httpx.WriteError(w, apierror.New(http.StatusMethodNotAllowed, apierror.CodeMethodNotAllowed, "method not allowed"))
					return
				}
				var request rotateProviderCredentialRequest
				if err := httpx.DecodeJSON(w, r, &request); err != nil {
					httpx.WriteError(w, apierror.New(http.StatusBadRequest, apierror.CodeInvalidRequest, "invalid request body"))
					return
				}
				if err := channelService.RotateCredential(r.Context(), parts[0], request.Credential); err != nil {
					writeProviderChannelError(w, logger, err)
					return
				}
				w.Header().Set("Cache-Control", "no-store")
				w.WriteHeader(http.StatusNoContent)
				return
			}
			httpx.WriteError(w, apierror.New(http.StatusNotFound, apierror.CodeChannelNotFound, "provider channel not found"))
		}),
	)
	mux.HandleFunc("/api/v1/admin/channels/", func(w http.ResponseWriter, r *http.Request) {
		// 成员操作可能读取账户模型或轮换凭据，所有成功和错误响应统一禁止缓存。
		w.Header().Set("Cache-Control", "no-store")
		memberHandler(w, r)
	})
}

// writeProviderChannelError 把渠道领域错误映射为稳定管理 API 契约。
func writeProviderChannelError(w http.ResponseWriter, logger *slog.Logger, err error) {
	// validationErr 提取不包含凭据的安全校验消息。
	var validationErr *provider.ValidationError
	switch {
	case errors.Is(err, provider.ErrChannelNotFound):
		httpx.WriteError(w, apierror.New(http.StatusNotFound, apierror.CodeChannelNotFound, "provider channel not found"))
	case errors.Is(err, provider.ErrChannelDisabled):
		httpx.WriteError(w, apierror.New(http.StatusConflict, apierror.CodeChannelDisabled, "provider channel is disabled"))
	case errors.Is(err, provider.ErrProviderOperationUnsupported):
		httpx.WriteError(w, apierror.New(
			http.StatusConflict,
			apierror.CodeProviderOperationUnsupported,
			"provider operation is not supported for this channel",
		))
	case errors.Is(err, provider.ErrNameConflict):
		httpx.WriteError(w, apierror.New(http.StatusConflict, apierror.CodeChannelNameConflict, "provider channel name already exists"))
	case errors.As(err, &validationErr):
		httpx.WriteError(w, apierror.New(http.StatusBadRequest, apierror.CodeInvalidRequest, validationErr.Message))
	default:
		// 未知错误只记录安全错误链，领域实现不会把凭据拼入错误。
		logger.Error("provider channel operation failed", "error", err)
		httpx.WriteError(w, err)
	}
}

// writeOpenAIError 把 OpenAI 适配器错误映射为稳定管理 API 契约。
func writeOpenAIError(w http.ResponseWriter, logger *slog.Logger, err error) {
	// 所有上游诊断只进入服务端日志，公开响应使用固定文案。
	switch {
	case errors.Is(err, openaiupstream.ErrAuthentication):
		logger.Warn("OpenAI model discovery authentication failed", "error", err)
		httpx.WriteError(w, apierror.New(
			http.StatusBadGateway,
			apierror.CodeProviderAuthenticationFailed,
			"provider authentication failed",
		))
	case errors.Is(err, openaiupstream.ErrRateLimited):
		logger.Warn("OpenAI model discovery rate limited", "error", err)
		httpx.WriteError(w, apierror.New(
			http.StatusBadGateway,
			apierror.CodeProviderRateLimited,
			"provider rate limited",
		))
	case errors.Is(err, openaiupstream.ErrTimeout):
		logger.Warn("OpenAI model discovery timed out", "error", err)
		httpx.WriteError(w, apierror.New(
			http.StatusGatewayTimeout,
			apierror.CodeProviderTimeout,
			"provider request timed out",
		))
	case errors.Is(err, openaiupstream.ErrUnavailable):
		logger.Warn("OpenAI model discovery unavailable", "error", err)
		httpx.WriteError(w, apierror.New(
			http.StatusBadGateway,
			apierror.CodeProviderUnavailable,
			"provider unavailable",
		))
	case errors.Is(err, openaiupstream.ErrInvalidResponse):
		logger.Warn("OpenAI model discovery returned invalid response", "error", err)
		httpx.WriteError(w, apierror.New(
			http.StatusBadGateway,
			apierror.CodeProviderInvalidResponse,
			"provider returned invalid response",
		))
	default:
		logger.Error("OpenAI model discovery failed", "error", err)
		httpx.WriteError(w, err)
	}
}
