package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sort"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/authn"
	"github.com/ragstack/ragstack/internal/tenantapi/authz"
	"github.com/ragstack/ragstack/internal/tenantapi/filters"
	"github.com/ragstack/ragstack/internal/tenantapi/tenancy"
	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// GET /v1/stats/stores and GET /v1/stats/tenants
// (api/routers/stats.py): tenant-filtered counts of what the caller may
// read, for any authenticated caller.
//
// Which collections: the caller's allowlist and readability,
// authz.FilterReadable (the same intersection GET /v1/collections applies).
// Whose chunks: tenancy.For per collection, own + public widened by the
// collection's owner when a share makes it readable (scope.count_scope).
// A per-tenant cell narrows that scope to one tenant (tenancy.Scope.Only):
// a cell can never count a tenant the collection's scope does not hold.
//
// Counts run under CountsDeadline with at most AdminFanOut at once; a count
// that fails or is not answered in time is unavailable (null), never a 500.
// An authorization failure (the ACL store cannot answer) fails the request
// closed with its 503, as Python's filter_readable does.

// readableOwn is tenancy.readable_tenants(tenant) without extras.
func readableOwn(tenant string) []string {
	if tenant == tenancy.PublicTenant {
		return []string{tenancy.PublicTenant}
	}
	return []string{tenant, tenancy.PublicTenant}
}

// readable is the caller's readable collections and one scope per
// collection, in registry order.
func (h *adminHandlers) readable(ctx context.Context, ap authz.Principal) ([]authz.Collection, []tenancy.Scope, error) {
	cols, err := h.o.Authz.Collections()
	if err != nil {
		return nil, nil, err
	}
	ds, err := h.o.Authz.FilterReadable(ctx, ap, cols)
	if err != nil {
		return nil, nil, err
	}
	scopes, err := tenancy.ForEach(ap, ds)
	if err != nil {
		return nil, nil, err
	}
	out := make([]authz.Collection, len(ds))
	for i, d := range ds {
		c, ok := d.Collection()
		if !ok {
			return nil, nil, errors.New("an allowing decision carries no collection")
		}
		out[i] = c
	}
	return out, scopes, nil
}

// countJob is one tenant-filtered count.
type countJob struct {
	col    authz.Collection
	scope  tenancy.Scope
	vector bool // the vector leg, else the text leg
}

// count runs jobs (bounded) and returns one result per job; nil = not
// available.
func (h *adminHandlers) count(ctx context.Context, jobs []countJob) []*int {
	out := make([]*int, len(jobs))
	ctx, cancel := context.WithTimeout(ctx, CountsDeadline)
	defer cancel()
	fanOut(ctx, len(jobs), func(ctx context.Context, i int) {
		j := jobs[i]
		vc, tc, err := h.o.Counts.Counters(j.col)
		if err != nil {
			h.log.WarnContext(ctx, "stats: collection clients cannot be built; count unavailable",
				slog.String(loggerKey, "ragstack.api"), slog.String("coll", j.col.ID), slog.String("error", err.Error()))
			return
		}
		c := tc
		if j.vector {
			c = vc
		}
		if c == nil {
			return
		}
		scoped, err := filters.Expr{}.Scope(j.scope)
		if err != nil {
			return
		}
		n, err := c.CountTenants(ctx, scoped)
		if err != nil {
			h.log.WarnContext(ctx, "count_tenants probe failed",
				slog.String(loggerKey, "ragstack.api"), slog.String("coll", j.col.ID),
				slog.Bool("vector", j.vector), slog.String("error", err.Error()))
			return
		}
		v := int(n)
		out[i] = &v
	})
	return out
}

func (h *adminHandlers) statsStores(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, ok := authn.FromContext(ctx)
	if !ok {
		h.internal(w, r, "stats", errors.New("no principal in the request context"))
		return
	}
	ap := authz.FromAuthn(p)
	cols, scopes, err := h.readable(ctx, ap)
	if err != nil {
		h.failAuthz(w, r, err)
		return
	}
	// One count per PHYSICAL store and leg, the first entry's scope
	// (stats.py setdefault keyed by e.collection / e.es_index()).
	var jobs []countJob
	var vecIdx, txtIdx []int
	seenV, seenT := map[string]bool{}, map[string]bool{}
	for i, c := range cols {
		if !seenV[c.Physical] {
			seenV[c.Physical] = true
			vecIdx = append(vecIdx, len(jobs))
			jobs = append(jobs, countJob{col: c, scope: scopes[i], vector: true})
		}
		if !seenT[c.TextIndex] {
			seenT[c.TextIndex] = true
			txtIdx = append(txtIdx, len(jobs))
			jobs = append(jobs, countJob{col: c, scope: scopes[i]})
		}
	}
	res := h.count(ctx, jobs)
	sum := func(backend string, idx []int) wire.StoreCount {
		total := 0
		for _, i := range idx {
			if res[i] == nil { // all-or-nothing: no partial sum as a total
				return wire.StoreCount{Backend: backend}
			}
			total += *res[i]
		}
		return wire.StoreCount{Backend: backend, Available: true, Count: &total}
	}
	writeJSON(w, http.StatusOK, wire.StoreStatsResponse{
		Tenants: readableOwn(p.Tenant),
		Vector:  sum(h.st.VectorBackend, vecIdx),
		Text:    sum(h.st.TextBackend, txtIdx),
		Graph:   graphCount(h.st),
	})
}

// graphCount is _count_graph for the graph backends this build serves:
// disabled is no store (unavailable); the in-process memory graph of this
// process is empty (this API writes no graph).
func graphCount(s *settings.Settings) wire.StoreCount {
	if s.GraphBackend == "disabled" {
		return wire.StoreCount{Backend: s.GraphBackend}
	}
	zero := 0
	return wire.StoreCount{Backend: s.GraphBackend, Available: true, Count: &zero}
}

// boolQuery is pydantic's lax bool from a query string; ok=false is a 422.
func boolQuery(v string) (bool, bool) {
	b, err := settings.ParseBool(v)
	return b, err == nil
}

func (h *adminHandlers) statsTenants(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, ok := authn.FromContext(ctx)
	if !ok {
		h.internal(w, r, "stats", errors.New("no principal in the request context"))
		return
	}
	counts := true
	if vs, ok := r.URL.Query()["counts"]; ok && len(vs) > 0 {
		b, ok := boolQuery(vs[len(vs)-1]) // the last value, as Starlette's QueryParams
		if !ok {
			FailValidation(w, &wire.ValidationError{Errors: []wire.FieldError{{
				Loc: []string{"query", "counts"}, Type: "bool_parsing",
				Msg: "Input should be a valid boolean, unable to interpret input"}}})
			return
		}
		counts = b
	}
	ap := authz.FromAuthn(p)
	restricted, isRestricted, err := h.o.Authz.Restriction(ap)
	if err != nil {
		h.failAuthz(w, r, err)
		return
	}
	cols, scopes, err := h.readable(ctx, ap)
	if err != nil {
		h.failAuthz(w, r, err)
		return
	}
	tenants := readableOwn(p.Tenant)
	own := map[string]bool{}
	for _, t := range tenants {
		own[t] = true
	}
	// A share-derived row: an owner whose chunks a share makes readable in
	// some collection (scope.shared_scope_many), only when counting.
	shared := map[string]map[string]bool{} // owner -> entry ids
	if counts {
		for i, c := range cols {
			for _, t := range scopes[i].ReadableTenants() {
				if !own[t] {
					if shared[t] == nil {
						shared[t] = map[string]bool{}
					}
					shared[t][c.ID] = true
				}
			}
		}
	}
	rowTenants := append([]string(nil), tenants...)
	extra := make([]string, 0, len(shared))
	for t := range shared {
		extra = append(extra, t)
	}
	sort.Strings(extra)
	rowTenants = append(rowTenants, extra...)

	// Cells, row-major: (vector, text) per (tenant, collection). A cell is
	// counted only for a tenant the collection's scope holds.
	type cell struct{ v, t int } // job indexes, -1 = not counted
	cells := make([]cell, len(rowTenants)*len(cols))
	var jobs []countJob
	for ti, t := range rowTenants {
		for ci, c := range cols {
			k := ti*len(cols) + ci
			cells[k] = cell{-1, -1}
			if !counts || !(own[t] || shared[t][c.ID]) {
				continue
			}
			one, ok := scopes[ci].Only(t)
			if !ok {
				continue
			}
			cells[k] = cell{len(jobs), len(jobs) + 1}
			jobs = append(jobs, countJob{col: c, scope: one, vector: true}, countJob{col: c, scope: one})
		}
	}
	res := h.count(ctx, jobs)
	pick := func(i int) *int {
		if i < 0 {
			return nil
		}
		return res[i]
	}
	rows := make([]wire.TenantRow, 0, len(rowTenants))
	for ti, t := range rowTenants {
		row := wire.TenantRow{Tenant: t, Own: t == p.Tenant, Collections: make([]wire.TenantCollectionCount, len(cols))}
		carries := false
		for ci, c := range cols {
			cl := cells[ti*len(cols)+ci]
			vc, tc := pick(cl.v), pick(cl.t)
			carries = carries || (vc != nil && *vc != 0) || (tc != nil && *tc != 0)
			row.Collections[ci] = wire.TenantCollectionCount{Collection: c.ID, Label: collectionLabel(c), VectorCount: vc, TextCount: tc}
		}
		// A share-derived row is shown only when it carries a non-zero
		// count: an all-zero row would name an owner the caller cannot
		// learn otherwise (stats.py:305-318).
		if !own[t] && !carries {
			continue
		}
		rows = append(rows, row)
	}
	body := wire.TenantsResponse{
		Tenant:      p.Tenant,
		Role:        p.Role,
		Readable:    tenants,
		AuthEnabled: h.st.APIKeysConfigured(),
		Tenants:     rows,
	}
	if isRestricted {
		body.RestrictedTo = restricted
		if body.RestrictedTo == nil {
			body.RestrictedTo = []string{}
		}
	}
	if p.Role == authn.RoleAdmin {
		body.Policy = h.o.Authz.Policy()
	}
	writeJSON(w, http.StatusOK, body)
}

// collectionLabel is CollectionEntry.label: `spec.label or spec.id` for a
// registry row (deps.py:599), the id for the settings-derived entry
// (deps.py:1173).
func collectionLabel(c authz.Collection) string {
	if c.Entry != nil && c.Entry.Label != "" {
		return c.Entry.Label
	}
	return c.ID
}
