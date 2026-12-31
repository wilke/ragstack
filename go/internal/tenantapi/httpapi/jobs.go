package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/ragstack/ragstack/internal/tenantapi/authn"
	"github.com/ragstack/ragstack/internal/tenantapi/jobstore"
	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// DetailInsufficientRole is require_role's 403 (api/security.py:1254-1257).
const DetailInsufficientRole = "insufficient role for this resource"

// ingestStatus is GET /v1/ingest/{job_id} (api/routers/documents.py
// ingest_status, 2450-2492). The job is read under jobstore.CallerScope of
// the authenticated principal: its tenant, and admin iff its role is admin
// (documents.py:2469-2471). A job of another tenant, an unstamped job and a
// job that does not exist all answer 200 {"job_id": <the requested id>,
// "status": "unknown", "chunk_ids": [], "items": null, "collection": null,
// "warnings": []}: the same status and the same bytes. The store's
// unavailability is a 503 and never "unknown".
func (h *listingHandlers) ingestStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, ok := h.principal(w, r, "ingest_status")
	if !ok {
		return
	}
	jobID := chi.URLParam(r, "job_id")
	if r.URL.RawPath != "" {
		// chi matched the escaped path; Starlette matches the decoded one, in
		// which an escaped "/" splits the segment and no route matches.
		v, err := url.PathUnescape(jobID)
		if err != nil || strings.Contains(v, "/") {
			Fail(w, http.StatusNotFound, DetailNotFound)
			return
		}
		jobID = v
	}
	scope := jobstore.CallerScope(p.Tenant, p.Role == authn.RoleAdmin)
	end := stage(ctx, "jobs")
	resp, err := h.o.Jobs.Get(ctx, jobID, scope)
	end()
	if err != nil {
		h.failJobs(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// listJobs is GET /v1/jobs (api/routers/jobs.py list_jobs, 42-65): the
// newest jobs of every tenant, for an administrator only. The role is
// checked before the limit is validated and before the store is read, as
// the router-level require_role(ROLE_ADMIN) dependency runs first.
func (h *listingHandlers) listJobs(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, ok := h.principal(w, r, "list_jobs")
	if !ok {
		return
	}
	if p.Role != authn.RoleAdmin {
		Fail(w, http.StatusForbidden, DetailInsufficientRole)
		return
	}
	limit := jobstore.DefaultLimit
	if raw, ok := lastParam(r.URL.Query(), "limit"); ok {
		n, fe := queryInt("limit", raw, jobstore.MinLimit, jobstore.MaxLimit)
		if fe != nil {
			FailValidation(w, &wire.ValidationError{Errors: []wire.FieldError{*fe}})
			return
		}
		limit = n
	}
	end := stage(ctx, "jobs")
	resp, err := h.o.Jobs.List(ctx, limit)
	end()
	if err != nil {
		h.failJobs(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// DetailJobStoreUnavailable: the job store could not be read.
const DetailJobStoreUnavailable = "job store unavailable"

// failJobs maps a job store error: unavailable 503 (no Retry-After: it is
// not a retrieval store), the request deadline 503 timeout, a row Python
// could not decode either 500, anything else 500.
func (h *listingHandlers) failJobs(w http.ResponseWriter, r *http.Request, err error) {
	ctx := r.Context()
	switch {
	case ctx.Err() != nil:
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			FailStore(w, r, wire.ReasonTimeout, DetailDeadline)
		}
	case errors.Is(err, jobstore.ErrUnavailable):
		h.rh.log.WarnContext(ctx, "job store unavailable", slog.String(loggerKey, "ragstack.api"),
			slog.String("error", err.Error()))
		Fail(w, http.StatusServiceUnavailable, DetailJobStoreUnavailable)
	default:
		h.rh.internal(w, r, "jobs", err)
	}
}
