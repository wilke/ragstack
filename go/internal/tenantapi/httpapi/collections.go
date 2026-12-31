package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"

	"github.com/ragstack/ragstack/internal/tenantapi/authn"
	"github.com/ragstack/ragstack/internal/tenantapi/authz"
	"github.com/ragstack/ragstack/internal/tenantapi/filters"
	"github.com/ragstack/ragstack/internal/tenantapi/jobstore"
	"github.com/ragstack/ragstack/internal/tenantapi/obs"
	"github.com/ragstack/ragstack/internal/tenantapi/tenancy"
	"github.com/ragstack/ragstack/internal/tenantapi/text"
	"github.com/ragstack/ragstack/internal/tenantapi/vector"
	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// The listing handlers (plan step P19): GET /v1/collections, GET
// /v1/documents, GET /v1/ingest/{job_id} and GET /v1/jobs.
//
// # What a listing may show
//
// A listing shows a caller exactly what the Python API shows the same
// caller, never more:
//
//   - /v1/collections lists the decisions of authz.Visible (the allowlist
//     intersected with what the caller may read, in registry order) and
//     nothing else; each count is read under that entry's own tenant scope
//     (tenancy.For, the scope a query of that collection gets), built per
//     entry and never shared between entries.
//   - /v1/documents lists the caller's default collection (authz.ResolveRead
//     with no id), after authz.Enforce and the lifecycle gate, under the
//     caller's own scope (tenancy.Own: own tenant and public, never
//     share-widened). The cursor names only a position: the scope is built
//     from the authenticated principal on every page, never read from the
//     cursor.
//   - /v1/ingest/{job_id} reads one job under jobstore.CallerScope built from
//     the authenticated principal; a job the scope may not see and a job
//     that does not exist give the same 200 body.
//   - /v1/jobs answers only an administrator (403 otherwise, before the
//     store is read).
//
// None of the four takes a tenant, a subject, a role or a collection id from
// the request.

// ListingAuthorizer is the part of *authz.Authorizer the listings use.
type ListingAuthorizer interface {
	Visible(ctx context.Context, p authz.Principal) (authz.Listing, error)
	ResolveRead(ctx context.Context, p authz.Principal, collection *string) (authz.Decision, error)
}

// CountVector is the part of vector.Collection the collection listing uses.
type CountVector interface {
	CountTenants(ctx context.Context, scope filters.Scoped) (int64, error)
}

// CountText is the part of text.Store the collection listing uses.
type CountText interface {
	CountTenants(ctx context.Context, s filters.Scoped) (int64, error)
}

// ListText is the part of text.Store the document listing uses.
type ListText interface {
	ListDocuments(ctx context.Context, s filters.Scoped, limit int, cursor string) (text.DocumentPage, error)
}

// ListingStores hands out the store handles of an authorized collection
// (c is the Collection of an allowing decision). Building a handle sends
// nothing.
type ListingStores interface {
	VectorCounter(c authz.Collection) (CountVector, error)
	TextCounter(c authz.Collection) (CountText, error)
	TextLister(c authz.Collection) (ListText, error)
}

// Describer fills the static part of one collection's listing entry: every
// wire.CollectionInfo field except Default, IsDefault, Count and TextCount.
// It reads the registry entry, the settings and the collection's manifest
// file; it reaches no store.
type Describer interface {
	Describe(c authz.Collection) (wire.CollectionInfo, error)
}

// JobReader is the part of *jobstore.Store the job routes use.
type JobReader interface {
	Get(ctx context.Context, jobID string, scope jobstore.Scope) (wire.IngestResponse, error)
	List(ctx context.Context, limit int) (wire.JobsResponse, error)
}

// ListingOptions are the dependencies of the listing handlers. Authz,
// Gate, Stores and Describe are required; Jobs nil leaves the two job routes
// unserved (501), which app does when the job store is not one this process
// can read.
type ListingOptions struct {
	Authz    ListingAuthorizer
	Gate     LifecycleGate
	Stores   ListingStores
	Describe Describer
	Jobs     JobReader
	// MaxListLimit is MAX_LIST_LIMIT, the upper bound of /v1/documents'
	// limit (>= 1).
	MaxListLimit int
	// Touch records that a registry-tracked collection was served (the
	// document listing). nil = no tracking.
	Touch func(id string)
	// CountConcurrency bounds the concurrent count calls of one collection
	// listing (Python gathers them all at once); <= 0 means 16.
	CountConcurrency int
	Logger           *slog.Logger
}

type listingHandlers struct {
	o  ListingOptions
	rh *readHandlers // the shared refusal writers (failAuthz, internal)
}

// ListingHandlers returns the handlers of the four listing routes, keyed for
// Options.Handlers. The job routes are left out when o.Jobs is nil.
func ListingHandlers(o ListingOptions) (map[string]http.Handler, error) {
	switch {
	case o.Authz == nil:
		return nil, errors.New("httpapi: the listing handlers need an authorizer")
	case o.Gate == nil:
		return nil, errors.New("httpapi: the listing handlers need a lifecycle gate")
	case o.Stores == nil:
		return nil, errors.New("httpapi: the listing handlers need the collection stores")
	case o.Describe == nil:
		return nil, errors.New("httpapi: the listing handlers need a collection describer")
	case o.MaxListLimit < 1:
		return nil, errors.New("httpapi: MAX_LIST_LIMIT must be >= 1")
	}
	if o.CountConcurrency <= 0 {
		o.CountConcurrency = 16
	}
	log := o.Logger
	if log == nil {
		log = discardLogger()
	}
	h := &listingHandlers{o: o, rh: &readHandlers{log: log}}
	out := map[string]http.Handler{
		"GET /v1/collections": http.HandlerFunc(h.collections),
		"GET /v1/documents":   http.HandlerFunc(h.documents),
	}
	if o.Jobs != nil {
		out["GET /v1/ingest/{job_id}"] = http.HandlerFunc(h.ingestStatus)
		out["GET /v1/jobs"] = http.HandlerFunc(h.listJobs)
	}
	return out, nil
}

// Detail texts of the listings that Python does not have.
const (
	// DetailListingRejected: the text index refused the listing's request
	// (credentials or cluster security); never answered as "no documents".
	DetailListingRejected = "document listing unavailable: the text index rejected the request (fail closed)"
)

func (h *listingHandlers) principal(w http.ResponseWriter, r *http.Request, where string) (authn.Principal, bool) {
	p, ok := authn.FromContext(r.Context())
	if !ok {
		h.rh.internal(w, r, where, errors.New("no principal in the request context"))
	}
	return p, ok
}

// collections is GET /v1/collections (api/routers/collections.py
// list_collections, 319-386). It takes no query parameter; unknown ones are
// ignored, as FastAPI does.
//
//  1. visible entries:  authz.Visible (allowlist ∩ readable, registry order,
//     pick_default); no lifecycle gate (filter_readable runs none)
//  2. one scope per entry: tenancy.For on that entry's decision, the scope a
//     query of the entry gets (scope.count_scope_many)
//  3. counts:           vector and text CountTenants per entry, concurrently;
//     a store failure is a null count (deps.probe_tenant_count)
//  4. shape:            Describer + counts + is_default (the global pointer)
//     and default (this caller's default; "" when nothing is visible)
func (h *listingHandlers) collections(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, ok := h.principal(w, r, "collections")
	if !ok {
		return
	}
	ap := authz.FromAuthn(p)

	end := stage(ctx, "authz")
	listing, err := h.o.Authz.Visible(ctx, ap)
	if err != nil {
		end()
		h.rh.failAuthz(w, r, err)
		return
	}
	cols := make([]authz.Collection, len(listing.Decisions))
	for i, d := range listing.Decisions {
		c, ok := d.Collection()
		if !ok {
			end()
			h.rh.internal(w, r, "collections", errors.New("a visible decision carries no collection"))
			return
		}
		cols[i] = c
	}
	scopes, err := tenancy.ForEach(ap, listing.Decisions)
	end()
	if err != nil {
		h.rh.internal(w, r, "tenancy", err)
		return
	}

	// Describe before any store call: a row this process cannot describe
	// refuses the listing, and nothing has been sent.
	infos := make([]wire.CollectionInfo, len(cols))
	for i, c := range cols {
		info, err := h.o.Describe.Describe(c)
		if err != nil {
			h.rh.failConfig(w, r, c.ID, err)
			return
		}
		info.Default = c.Pointer
		info.IsDefault = c.Pointer
		infos[i] = info
	}

	endCount := stage(ctx, "count")
	counts, err := h.counts(ctx, cols, scopes)
	endCount()
	if err != nil {
		if ctx.Err() != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				FailStore(w, r, wire.ReasonTimeout, DetailDeadline)
			}
			return
		}
		h.rh.internal(w, r, "count", err)
		return
	}
	for i := range infos {
		infos[i].Count = counts[i].vec
		infos[i].TextCount = counts[i].txt
	}
	if rq := obs.FromContext(ctx); rq != nil && len(cols) > 0 {
		rq.SetCollections(cols[len(cols)-1].ID, len(cols))
	}
	writeJSON(w, http.StatusOK, wire.CollectionsResponse{Collections: infos, Default: listing.Default})
}

type entryCounts struct{ vec, txt *int }

// counts reads every entry's two counts under that entry's scope. A store
// failure (or a handle that cannot be built) is a null count, logged, as
// probe_tenant_count degrades; an error that is not a store state (a scope
// the handle refuses, a scope that cannot be built) fails the listing.
func (h *listingHandlers) counts(ctx context.Context, cols []authz.Collection, scopes []tenancy.Scope) ([]entryCounts, error) {
	out := make([]entryCounts, len(cols))
	type job struct {
		i   int
		vec bool
	}
	jobs := make(chan job)
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
	)
	fail := func(err error) {
		mu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		mu.Unlock()
	}
	workers := h.o.CountConcurrency
	if n := 2 * len(cols); n < workers {
		workers = n
	}
	for k := 0; k < workers; k++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				n, err := h.count(ctx, cols[j.i], scopes[j.i], j.vec)
				if err != nil {
					fail(err)
					continue
				}
				mu.Lock()
				if j.vec {
					out[j.i].vec = n
				} else {
					out[j.i].txt = n
				}
				mu.Unlock()
			}
		}()
	}
	for i := range cols {
		jobs <- job{i, true}
		jobs <- job{i, false}
	}
	close(jobs)
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	return out, nil
}

func (h *listingHandlers) count(ctx context.Context, c authz.Collection, scope tenancy.Scope, vec bool) (*int, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	scoped, err := filters.Expr{}.Scope(scope)
	if err != nil {
		return nil, err
	}
	store := "text"
	var n int64
	if vec {
		store = "vector"
		hd, herr := h.o.Stores.VectorCounter(c)
		if herr != nil {
			h.countUnavailable(ctx, c.ID, store, herr)
			return nil, nil
		}
		n, err = hd.CountTenants(ctx, scoped)
	} else {
		hd, herr := h.o.Stores.TextCounter(c)
		if herr != nil {
			h.countUnavailable(ctx, c.ID, store, herr)
			return nil, nil
		}
		n, err = hd.CountTenants(ctx, scoped)
	}
	if err != nil {
		var (
			ve *vector.Error
			te *text.Error
		)
		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case errors.As(err, &ve), errors.As(err, &te):
			h.countUnavailable(ctx, c.ID, store, err)
			return nil, nil
		}
		return nil, err
	}
	v := int(n)
	return &v, nil
}

// countUnavailable logs a count that is reported as null. A text index
// that rejected the request (credentials, cluster security) is an ERROR: it
// is a misconfiguration, not an outage.
func (h *listingHandlers) countUnavailable(ctx context.Context, id, store string, err error) {
	level := slog.LevelWarn
	var te *text.Error
	if errors.As(err, &te) && te.Kind == text.KindRejected {
		level = slog.LevelError
	}
	h.rh.log.Log(ctx, level, "count_tenants probe failed; reporting a null count",
		slog.String(loggerKey, "ragstack.api"), slog.String("coll", id), slog.String("store", store),
		slog.String("error", err.Error()))
}
