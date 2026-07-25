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

type createAPITokenRequest struct {
	UserID    string     `json:"user_id"`
	Name      string     `json:"name"`
	ExpiresAt *time.Time `json:"expires_at"`
}

type createAPITokenResponse struct {
	Token    string         `json:"token"`
	APIToken apitoken.Token `json:"api_token"`
}

type apiTokensResponse struct {
	Data []apitoken.Token `json:"data"`
}

func registerAPITokenRoutes(
	mux *http.ServeMux,
	logger *slog.Logger,
	identityService *identity.Service,
	tokenService *apitoken.Service,
) {
	mux.HandleFunc("/api/v1/admin/api-tokens", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			authenticate(logger, identityService, requireAdmin(func(w http.ResponseWriter, r *http.Request, _ identity.User) {
				if tokenService == nil {
					httpx.WriteError(w, errors.New("API token service is unavailable"))
					return
				}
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
				var request createAPITokenRequest
				if err := httpx.DecodeJSON(w, r, &request); err != nil {
					httpx.WriteError(w, apierror.New(http.StatusBadRequest, apierror.CodeInvalidRequest, "invalid request body"))
					return
				}
				created, err := tokenService.Create(r.Context(), request.UserID, request.Name, request.ExpiresAt)
				if err != nil {
					writeAPITokenError(w, logger, err)
					return
				}
				w.Header().Set("Cache-Control", "no-store")
				httpx.WriteJSON(w, http.StatusCreated, createAPITokenResponse{
					Token:    created.Plaintext,
					APIToken: created.Token,
				})
			}))(w, r)
		default:
			w.Header().Set("Allow", http.MethodGet+", "+http.MethodPost)
			httpx.WriteError(w, apierror.New(http.StatusMethodNotAllowed, apierror.CodeMethodNotAllowed, "method not allowed"))
		}
	})

	mux.HandleFunc("/api/v1/admin/api-tokens/", method(http.MethodDelete,
		authenticate(logger, identityService, requireAdmin(func(w http.ResponseWriter, r *http.Request, _ identity.User) {
			if tokenService == nil {
				httpx.WriteError(w, errors.New("API token service is unavailable"))
				return
			}
			id := strings.TrimPrefix(r.URL.Path, "/api/v1/admin/api-tokens/")
			if id == "" || strings.Contains(id, "/") {
				httpx.WriteError(w, apierror.New(http.StatusNotFound, apierror.CodeTokenNotFound, "API token not found"))
				return
			}
			if err := tokenService.Revoke(r.Context(), id); err != nil {
				writeAPITokenError(w, logger, err)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		})),
	))
}

func writeAPITokenError(w http.ResponseWriter, logger *slog.Logger, err error) {
	var validationErr *apitoken.ValidationError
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
