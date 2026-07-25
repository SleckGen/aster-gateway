package app

import (
	"context"
	"io"
	"log/slog"
	"net/http"

	"aster-gateway/internal/apierror"
	"aster-gateway/internal/apitoken"
	"aster-gateway/internal/httpx"
	"aster-gateway/internal/identity"
)

// Info contains public build information returned by operational endpoints.
type Info struct {
	Service string
	Version string
}

type Readiness interface {
	Ping(context.Context) error
}

type Dependencies struct {
	Info      Info
	Logger    *slog.Logger
	Readiness Readiness
	Identity  *identity.Service
	APITokens *apitoken.Service
}

type healthResponse struct {
	Status  string `json:"status"`
	Service string `json:"service"`
	Version string `json:"version"`
}

type readinessResponse struct {
	Status string `json:"status"`
}

// NewHandler builds the application's public HTTP surface.
func NewHandler(dependencies Dependencies) http.Handler {
	logger := dependencies.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", method(http.MethodGet, func(w http.ResponseWriter, _ *http.Request) {
		httpx.WriteJSON(w, http.StatusOK, healthResponse{
			Status:  "ok",
			Service: dependencies.Info.Service,
			Version: dependencies.Info.Version,
		})
	}))
	mux.HandleFunc("/readyz", method(http.MethodGet, func(w http.ResponseWriter, r *http.Request) {
		if dependencies.Readiness == nil {
			logger.Error("readiness dependency is unavailable")
			httpx.WriteError(w, apierror.New(http.StatusServiceUnavailable, apierror.CodeNotReady, "service not ready"))
			return
		}
		if err := dependencies.Readiness.Ping(r.Context()); err != nil {
			logger.Error("readiness check failed", "error", err)
			httpx.WriteError(w, apierror.Wrap(err, http.StatusServiceUnavailable, apierror.CodeNotReady, "service not ready"))
			return
		}
		httpx.WriteJSON(w, http.StatusOK, readinessResponse{Status: "ready"})
	}))
	registerIdentityRoutes(mux, logger, dependencies.Identity)
	registerAPITokenRoutes(mux, logger, dependencies.Identity, dependencies.APITokens)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		httpx.WriteError(w, apierror.New(http.StatusNotFound, apierror.CodeRouteNotFound, "route not found"))
	})

	return accessLog(logger, mux)
}

func method(allowed string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != allowed {
			w.Header().Set("Allow", allowed)
			httpx.WriteError(w, apierror.New(http.StatusMethodNotAllowed, apierror.CodeMethodNotAllowed, "method not allowed"))
			return
		}
		next(w, r)
	}
}
