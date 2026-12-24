// Package jobstore reads the Python API's ingest job store (jobs, job_items)
// for the Go tenant API: the single-job poll GET /v1/ingest/{job_id} and the
// admin listing GET /v1/jobs (docs/design/go-api-phase1.md, step P8).
//
// It is a reader only. It never runs DDL, never migrates, never writes a
// row (in particular never fail_interrupted, plan 4.4 point 3), and never
// creates the database: Python owns the schema. The source of truth for
// every rule here is python/ragstack/jobstore.py and the two routes,
// api/routers/documents.py ingest_status and api/routers/jobs.py list_jobs.
//
// Backends: sqlite (a tenant's JOB_STORE_PATH) and an in-process memory
// store for tests (NewMemory). JOB_STORE_BACKEND=memory in settings is a
// startup error: Python's memory store lives in the Python process, so a Go
// API would answer "unknown" for every job that exists. postgres is "not
// supported in this build".
package jobstore

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// Backends (jobstore.py make_job_store, 993-999).
const (
	BackendMemory   = "memory"
	BackendSQLite   = "sqlite"
	BackendPostgres = "postgres"
)

// Status values (jobstore.py:27-33). The store reports whatever string the
// row holds; these are the ones Python writes.
const (
	StatusAccepted  = "accepted"
	StatusRunning   = "running"
	StatusCompleted = "completed"
	StatusFailed    = "failed"
	StatusUnknown   = wire.StatusUnknown // never stored: the poll's answer for a job not visible
	ItemPending     = "pending"
	// ErrorInterrupted is the error label fail_interrupted stamps.
	ErrorInterrupted = "interrupted"
	KindIngest       = ""
	KindGraph        = "graph"
)

// The GET /v1/jobs limit: Query(default=25, ge=1, le=100) (routers/jobs.py:44).
const (
	DefaultLimit = 25
	MinLimit     = 1
	MaxLimit     = 100
)

// Config selects the backend. ConfigFromSettings fills it as make_job_store
// reads the settings.
type Config struct {
	Backend    string // JOB_STORE_BACKEND: sqlite | memory | postgres
	SQLitePath string // JOB_STORE_PATH
	// AllowForeignOwner skips the uid check on the database file (the access
	// check stays). Tests and break-glass only; plan 4.4 point 5.
	AllowForeignOwner bool
	Logger            *slog.Logger
}

// ConfigFromSettings maps the tenant settings onto a Config.
func ConfigFromSettings(st *settings.Settings) Config {
	return Config{Backend: st.JobStoreBackend, SQLitePath: st.JobStorePath}
}

// Scope is who is asking, the inputs of _apply_tenant_scope
// (jobstore.py:221-256). The zero value is a scoped caller with tenant ""
// that is not an admin: it sees nothing, so a forgotten scope fails closed.
type Scope struct {
	tenant   string
	admin    bool
	unscoped bool
}

// CallerScope is an API caller: its principal's tenant and whether its role
// is admin (documents.py:2469-2471: is_admin=principal.role == ROLE_ADMIN).
func CallerScope(tenant string, admin bool) Scope { return Scope{tenant: tenant, admin: admin} }

// Unscoped is Python's tenant_id=None: internal callers only (the deep
// health check's existence probe, health_deep.py:342). Never for a request.
func Unscoped() Scope { return Scope{unscoped: true} }

// ItemCounts is item_counts(job_id): the job_items rows of a job grouped by
// status (jobstore.py:650-656, folded onto zero-seeded pending, completed,
// failed). Other holds any other status string mark_item was given; it
// counts in Total (the poll's items.total) but not in /v1/jobs.
type ItemCounts struct {
	Pending, Completed, Failed int
	Other                      map[string]int
}

// Total is sum(counts.values()) (documents.py:2475).
func (c ItemCounts) Total() int {
	n := c.Pending + c.Completed + c.Failed
	for _, v := range c.Other {
		n += v
	}
	return n
}

// Map is the dict Python's item_counts returns.
func (c ItemCounts) Map() map[string]int {
	m := map[string]int{ItemPending: c.Pending, StatusCompleted: c.Completed, StatusFailed: c.Failed}
	for k, v := range c.Other {
		m[k] = v
	}
	return m
}

func (c *ItemCounts) add(status string, n int) {
	switch status {
	case ItemPending:
		c.Pending = n
	case StatusCompleted:
		c.Completed = n
	case StatusFailed:
		c.Failed = n
	default:
		if c.Other == nil {
			c.Other = map[string]int{}
		}
		c.Other[status] += n
	}
}

// reader is one consistent read of the store (one SQLite read transaction).
type reader interface {
	job(ctx context.Context, id string) (row, error) // nil, nil = no such row
	jobs(ctx context.Context, limit int) ([]row, error)
	counts(ctx context.Context, id string) (ItemCounts, error)
}

type source interface {
	view(ctx context.Context, fn func(reader) error) error
	describe() string
}

// Store reads the job store. Safe for concurrent use; it holds no
// connection between calls.
type Store struct {
	src    source
	log    *slog.Logger
	closed atomic.Bool
}

// Open builds the configured reader and reads the store's shape once. Any
// error (memory or unknown backend, postgres, a missing or foreign-owned
// file, an unknown table shape) is a startup failure.
func Open(ctx context.Context, cfg Config) (*Store, error) {
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	backend := strings.ToLower(strings.TrimSpace(cfg.Backend))
	switch backend {
	case BackendSQLite:
	case BackendPostgres:
		return nil, errors.New("job store: JOB_STORE_BACKEND=postgres is not supported in this " +
			"build of the Go API; run the tenant on the Python API, or use the sqlite job store")
	case BackendMemory, "":
		return nil, errors.New("job store: JOB_STORE_BACKEND=memory keeps jobs inside the Python " +
			"API's process, so the Go API cannot see them and would answer \"unknown\" for every " +
			"job; set JOB_STORE_BACKEND=sqlite and an absolute JOB_STORE_PATH for the tenant " +
			"(REQUIRE_DURABLE_BACKENDS already demands a durable store)")
	default:
		// make_job_store falls back to the memory store for any other value.
		return nil, fmt.Errorf("job store: JOB_STORE_BACKEND=%q is not a backend; the Python API "+
			"treats it as memory (process-local), which the Go API cannot read; set it to sqlite",
			cfg.Backend)
	}
	src, err := openSQLite(cfg.SQLitePath, cfg.AllowForeignOwner, log)
	if err != nil {
		return nil, err
	}
	s := &Store{src: src, log: log}
	// The startup shape check: one read that runs it and nothing else.
	if err := src.view(ctx, func(reader) error { return nil }); err != nil {
		var u *UnavailableError
		if errors.As(err, &u) {
			return nil, u.Err
		}
		return nil, err
	}
	return s, nil
}

// Close marks the store closed; later reads fail. It holds no resources.
func (s *Store) Close() error {
	s.closed.Store(true)
	return nil
}

// Describe names the backend and file, for logs and health.
func (s *Store) Describe() string { return s.src.describe() }

func (s *Store) view(ctx context.Context, fn func(reader) error) error {
	if s.closed.Load() {
		return unavailable(s.src.describe(), errors.New("closed"))
	}
	return s.src.view(ctx, fn)
}

// visible is _apply_tenant_scope's decision for an existing row, in its
// order: unscoped sees all; an admin sees all (logged on every use, like
// Python's "jobstore admin-bypass" line); a caller whose own tenant is ""
// sees nothing; otherwise exact, case-sensitive equality with the row's
// stamp (a legacy "" row matches no real tenant).
func (s *Store) visible(scope Scope, rowTenant, jobID string) bool {
	switch {
	case scope.unscoped:
		return true
	case scope.admin:
		s.log.Info("jobstore admin-bypass", "tenant", scope.tenant, "job_id", jobID)
		return true
	case scope.tenant == "":
		return false
	}
	return rowTenant == scope.tenant
}

// getJob fetches and scopes one job inside r. The scope is decided on the
// tenant_id column BEFORE the rest of the row is decoded: a foreign or
// unstamped row is reported as absent even when its other columns would
// not decode. (Python decodes first, so its foreign caller gets a 500 for a
// damaged row of another tenant; Go keeps that row indistinguishable from
// a missing one. The owner and an admin still get the decode error.)
func (s *Store) getJob(ctx context.Context, r reader, id string, scope Scope) (*Job, error) {
	raw, err := r.job(ctx, id)
	if err != nil || raw == nil {
		return nil, err
	}
	tenant, err := raw.tenant(s.src.describe())
	if err != nil {
		if !scope.unscoped && !scope.admin {
			// The stamp itself is unreadable: no scoped caller can own it.
			return nil, nil
		}
		return nil, err
	}
	if !s.visible(scope, tenant, raw.id()) {
		return nil, nil
	}
	return raw.decode(s.src.describe())
}

// GetJob is JobStore.get(job_id, tenant_id, is_admin=): the job, or nil when
// there is none the scope may see (absent, another tenant's, or unstamped).
func (s *Store) GetJob(ctx context.Context, jobID string, scope Scope) (*Job, error) {
	var job *Job
	err := s.view(ctx, func(r reader) error {
		var err error
		job, err = s.getJob(ctx, r, jobID, scope)
		return err
	})
	if err != nil {
		return nil, err // fn may still be writing (sqliteSource.view)
	}
	return job, nil
}

// ItemCounts is JobStore.item_counts(job_id). Not scoped, like Python's;
// callers ask it only for a job GetJob returned.
func (s *Store) ItemCounts(ctx context.Context, jobID string) (ItemCounts, error) {
	var c ItemCounts
	err := s.view(ctx, func(r reader) error {
		var err error
		c, err = r.counts(ctx, jobID)
		return err
	})
	if err != nil {
		return ItemCounts{}, err // fn may still be writing (sqliteSource.view)
	}
	return c, nil
}

// ListJobs is JobStore.list_jobs(limit): newest first (SQLite: ORDER BY
// rowid DESC, i.e. reverse insertion order; memory: reverse insertion
// order), at most limit. Not tenant-scoped: GET /v1/jobs is admin-only.
func (s *Store) ListJobs(ctx context.Context, limit int) ([]Job, error) {
	var out []Job
	err := s.view(ctx, func(r reader) error {
		var err error
		out, _, err = s.list(ctx, r, limit, false)
		return err
	})
	if err != nil {
		return nil, err // fn may still be writing (sqliteSource.view)
	}
	return out, nil
}

func (s *Store) list(ctx context.Context, r reader, limit int, counts bool) ([]Job, []ItemCounts, error) {
	if limit < MinLimit || limit > MaxLimit {
		return nil, nil, &LimitError{Limit: limit}
	}
	rows, err := r.jobs(ctx, limit)
	if err != nil {
		return nil, nil, err
	}
	jobs := make([]Job, 0, len(rows))
	var cs []ItemCounts
	for _, raw := range rows {
		j, err := raw.decode(s.src.describe())
		if err != nil {
			return nil, nil, err // Python's list raises for one bad row; so does Go
		}
		jobs = append(jobs, *j)
		if counts {
			c, err := r.counts(ctx, j.JobID)
			if err != nil {
				return nil, nil, err
			}
			cs = append(cs, c)
		}
	}
	return jobs, cs, nil
}

// Get is GET /v1/ingest/{job_id}'s body (documents.py:2450-2492): for a job
// not visible to scope, status "unknown" with the requested id, empty
// chunk_ids and warnings, null items and collection (same 200 shape for
// absent and foreign); otherwise the job with items null when it has no
// job_items rows and collection null when the row's collection_id is "".
// The job and its counts come from one read.
func (s *Store) Get(ctx context.Context, jobID string, scope Scope) (wire.IngestResponse, error) {
	var resp wire.IngestResponse
	err := s.view(ctx, func(r reader) error {
		job, err := s.getJob(ctx, r, jobID, scope)
		if err != nil {
			return err
		}
		if job == nil {
			resp = wire.IngestResponse{JobID: jobID, Status: StatusUnknown}
			return nil
		}
		c, err := r.counts(ctx, jobID)
		if err != nil {
			return err
		}
		resp = wire.IngestResponse{JobID: job.JobID, Status: job.Status, ChunkIDs: job.ChunkIDs,
			Warnings: job.Warnings}
		if t := c.Total(); t > 0 {
			resp.Items = &wire.IngestItemCounts{Total: t, Completed: c.Completed,
				Failed: c.Failed, Pending: c.Pending}
		}
		if job.CollectionID != "" {
			resp.Collection = wire.Ptr(job.CollectionID)
		}
		return nil
	})
	if err != nil {
		return wire.IngestResponse{}, err
	}
	return resp, nil
}

// List is GET /v1/jobs's body (routers/jobs.py:42-65): the newest limit
// jobs with chunks = len(chunk_ids) and their pending/completed/failed item
// counts, from one read. Admin-only at the route; the store does not scope
// it. limit must already be validated (LimitError otherwise).
func (s *Store) List(ctx context.Context, limit int) (wire.JobsResponse, error) {
	var resp wire.JobsResponse
	err := s.view(ctx, func(r reader) error {
		jobs, counts, err := s.list(ctx, r, limit, true)
		if err != nil {
			return err
		}
		resp.Jobs = make([]wire.JobSummary, len(jobs))
		for i, j := range jobs {
			resp.Jobs[i] = wire.JobSummary{JobID: j.JobID, Status: j.Status, Source: j.Source,
				Error: j.Error, Chunks: len(j.ChunkIDs), Warnings: j.Warnings,
				Items: wire.JobItemCounts{Pending: counts[i].Pending,
					Completed: counts[i].Completed, Failed: counts[i].Failed}}
		}
		return nil
	})
	if err != nil {
		return wire.JobsResponse{}, err
	}
	return resp, nil
}
