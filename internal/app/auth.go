package app

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"aster-gateway/internal/apierror"
	"aster-gateway/internal/httpx"
	"aster-gateway/internal/identity"
)

type loginRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

type loginResponse struct {
	AccessToken string        `json:"access_token"`
	TokenType   string        `json:"token_type"`
	ExpiresIn   int64         `json:"expires_in"`
	User        identity.User `json:"user"`
}

type userResponse struct {
	User identity.User `json:"user"`
}

type usersResponse struct {
	Data []identity.User `json:"data"`
}

type createUserRequest struct {
	Email    string        `json:"email"`
	Password string        `json:"password"`
	Role     identity.Role `json:"role"`
}

func registerIdentityRoutes(mux *http.ServeMux, logger *slog.Logger, service *identity.Service) {
	mux.HandleFunc("/api/v1/auth/login", method(http.MethodPost, func(w http.ResponseWriter, r *http.Request) {
		if service == nil {
			httpx.WriteError(w, errors.New("identity service is unavailable"))
			return
		}
		var request loginRequest
		if err := httpx.DecodeJSON(w, r, &request); err != nil {
			httpx.WriteError(w, apierror.New(http.StatusBadRequest, apierror.CodeInvalidRequest, "invalid request body"))
			return
		}
		result, err := service.Login(r.Context(), request.Email, request.Password)
		if err != nil {
			writeIdentityError(w, logger, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, loginResponse{
			AccessToken: result.AccessToken,
			TokenType:   "Bearer",
			ExpiresIn:   result.ExpiresIn,
			User:        result.User,
		})
	}))

	mux.HandleFunc("/api/v1/auth/me", method(http.MethodGet,
		authenticate(logger, service, func(w http.ResponseWriter, _ *http.Request, user identity.User) {
			httpx.WriteJSON(w, http.StatusOK, userResponse{User: user})
		}),
	))

	mux.HandleFunc("/api/v1/admin/users", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			authenticate(logger, service, requireAdmin(func(w http.ResponseWriter, r *http.Request, _ identity.User) {
				users, err := service.ListUsers(r.Context())
				if err != nil {
					writeIdentityError(w, logger, err)
					return
				}
				httpx.WriteJSON(w, http.StatusOK, usersResponse{Data: users})
			}))(w, r)
		case http.MethodPost:
			authenticate(logger, service, requireAdmin(func(w http.ResponseWriter, r *http.Request, _ identity.User) {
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
				httpx.WriteJSON(w, http.StatusCreated, userResponse{User: user})
			}))(w, r)
		default:
			w.Header().Set("Allow", http.MethodGet+", "+http.MethodPost)
			httpx.WriteError(w, apierror.New(http.StatusMethodNotAllowed, apierror.CodeMethodNotAllowed, "method not allowed"))
		}
	})
}

type authenticatedHandler func(http.ResponseWriter, *http.Request, identity.User)

func authenticate(logger *slog.Logger, service *identity.Service, next authenticatedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if service == nil {
			httpx.WriteError(w, errors.New("identity service is unavailable"))
			return
		}
		token, ok := bearerToken(r.Header.Get("Authorization"))
		if !ok {
			httpx.WriteError(w, apierror.New(http.StatusUnauthorized, apierror.CodeUnauthorized, "authentication required"))
			return
		}
		user, err := service.Resolve(r.Context(), token)
		if err != nil {
			if errors.Is(err, identity.ErrInvalidToken) {
				httpx.WriteError(w, apierror.New(http.StatusUnauthorized, apierror.CodeUnauthorized, "authentication required"))
				return
			}
			logger.Error("authentication failed", "error", err)
			httpx.WriteError(w, err)
			return
		}
		next(w, r, user)
	}
}

func requireAdmin(next authenticatedHandler) authenticatedHandler {
	return func(w http.ResponseWriter, r *http.Request, user identity.User) {
		if user.Role != identity.RoleAdmin {
			httpx.WriteError(w, apierror.New(http.StatusForbidden, apierror.CodeForbidden, "insufficient permissions"))
			return
		}
		next(w, r, user)
	}
}

func bearerToken(header string) (string, bool) {
	parts := strings.Fields(header)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") || parts[1] == "" {
		return "", false
	}
	return parts[1], true
}

func writeIdentityError(w http.ResponseWriter, logger *slog.Logger, err error) {
	var validationErr *identity.ValidationError
	switch {
	case errors.Is(err, identity.ErrInvalidCredentials):
		httpx.WriteError(w, apierror.New(http.StatusUnauthorized, apierror.CodeInvalidCredentials, "invalid email or password"))
	case errors.Is(err, identity.ErrEmailConflict):
		httpx.WriteError(w, apierror.New(http.StatusConflict, apierror.CodeEmailConflict, "email already exists"))
	case errors.As(err, &validationErr):
		httpx.WriteError(w, apierror.New(http.StatusBadRequest, apierror.CodeInvalidRequest, validationErr.Message))
	default:
		logger.Error("identity operation failed", "error", err)
		httpx.WriteError(w, err)
	}
}
