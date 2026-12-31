package httpapi

import (
	"net/http"

	"github.com/ragstack/ragstack/internal/tenantapi/obs"
	"github.com/ragstack/ragstack/internal/tenantapi/version"
	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

const loggerKey = obs.LoggerKey

// health is GET /health: liveness, no authentication, no store access.
func health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, wire.HealthResponse{Status: "ok"})
}

// versionHandler is GET /v1/version (any credential; behind authn).
func versionHandler(v version.Info) http.Handler {
	body := v.Response()
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, body)
	})
}
