// Package tenancy holds the opaque tenant scope of a store read (plan
// 4.3.2, step P10).
//
// Every stored chunk carries a tenant_id: the subject that wrote it. A store
// read is always filtered to a set of tenant ids, and Scope is that set. It
// is the production implementation of filters.Readable, and it can only be
// obtained from an authorization decision that allows read: there is no
// constructor that takes tenant names, so no handler can build a scope from
// a request body, a query string or a header. The zero Scope holds no
// tenant, and filters.Expr.Scope refuses it (filters.ErrNoTenants).
//
// # Which tenants
//
// Python: tenancy.readable_tenants (tenancy.py:39-50) fed by
// scope.shared_scope (api/scope.py:39-77).
//
//	own tenant, then "public"                      always (only "public" when the caller IS "public")
//	then the collection's OWNER                    when all of:
//	    auth is configured                         (scope.py:64)
//	    the entry is not the legacy shared surface (scope.py:30)
//	    no other entry shares its Qdrant collection or ES index (scope.py:33-37)
//	    it has an owner, and the owner is not the caller (scope.py:75)
//	    the owner row is granted to a user (authz: Ownership); a row
//	    granted to a group or any other type names no owner and widens
//	    nothing
//
// So a caller who reads a collection through a direct share, a group share,
// the public grant or the admin bypass reads the owner's chunks of THAT
// collection plus its own and the public tenant's; nothing else. The grant
// type does not matter, only that read was allowed and who owns the
// collection.
//
// # One scope per collection
//
// A multi-collection read gets one Scope per collection (ForEach), as in
// Python (query.py:1073-1085: scope_filters(filters, tenant, extra) per
// leg). There is deliberately no function that merges scopes: owner A's
// tenant must not become readable in collection B.
//
// # A scope belongs to its collection
//
// A Scope carries the registry entry id of the decision it was made from
// (CollectionID, part of filters.Readable). filters.Expr.Scope copies it
// into the filters.Scoped, and every store handle (vector.Collection,
// text.Store) is built for one entry id and refuses a Scoped made for
// another (filters.ErrWrongCollection) before it sends anything. So the
// scope built for collection A cannot filter a read of collection B, also
// when both share a physical store: ids are compared, never physical names.
package tenancy

import (
	"errors"
	"strings"

	"github.com/ragstack/ragstack/internal/tenantapi/authz"
)

// PublicTenant is tenancy.PUBLIC_TENANT: the shared, world-readable tenant.
const PublicTenant = "public"

var (
	// ErrDenied: the decision does not allow read (including the zero
	// Decision). No scope exists for it.
	ErrDenied = errors.New("tenancy: no scope for a decision that does not allow read")
	// ErrPrincipal: the decision was made for a different principal, or the
	// principal is unusable.
	ErrPrincipal = errors.New("tenancy: the decision was not made for this principal")
	// ErrBadTenant: a tenant name is empty or whitespace-only.
	ErrBadTenant = errors.New("tenancy: a readable tenant name is empty or whitespace-only")
)

// Scope is the set of tenants one read of one collection may see. Fields
// are unexported; the zero value holds no tenant.
type Scope struct {
	tenants    []string
	collection string
}

// ReadableTenants implements filters.Readable. The slice is a copy. The
// zero Scope returns nil.
func (s Scope) ReadableTenants() []string {
	if len(s.tenants) == 0 {
		return nil
	}
	return append([]string(nil), s.tenants...)
}

// CollectionID implements filters.Readable: the registry entry id the scope
// was made for; "" for the zero Scope. A store handle built for another
// entry refuses the filters.Scoped made from this scope.
func (s Scope) CollectionID() string { return s.collection }

// IsZero reports whether the scope holds no tenant.
func (s Scope) IsZero() bool { return len(s.tenants) == 0 }

func check(p authz.Principal, d authz.Decision) (string, error) {
	if !d.Allows(authz.Read) {
		return "", ErrDenied
	}
	if p == nil {
		return "", ErrPrincipal
	}
	tenant := p.Tenant()
	if strings.TrimSpace(tenant) == "" || tenant != p.Subject() || tenant != d.Subject() {
		return "", ErrPrincipal
	}
	return tenant, nil
}

// readable is tenancy.readable_tenants (tenancy.py:39-50).
func readable(tenant string, extra ...string) ([]string, error) {
	base := []string{tenant, PublicTenant}
	if tenant == PublicTenant {
		base = base[1:]
	}
	for _, t := range extra {
		if t == "" {
			continue // Python: `if t and ...`
		}
		if strings.TrimSpace(t) == "" {
			return nil, ErrBadTenant
		}
		dup := false
		for _, b := range base {
			dup = dup || b == t
		}
		if !dup {
			base = append(base, t)
		}
	}
	return base, nil
}

// For is the scope of a read of the decision's collection by p:
// readable_tenants(tenant, shared_scope(entry)), the scope of query,
// retrieve, chunks and per-collection counts (query.py:1057, 1085, 1311;
// scope.count_scope). d must allow read and must have been made for p.
func For(p authz.Principal, d authz.Decision) (Scope, error) {
	tenant, err := check(p, d)
	if err != nil {
		return Scope{}, err
	}
	var extra []string
	// scope.shared_scope (scope.py:64-77).
	if !d.Open() && d.WideningEligible() {
		if owner, ok := d.Owner(); ok && owner != "" && owner != tenant {
			extra = append(extra, owner)
		}
	}
	tenants, err := readable(tenant, extra...)
	if err != nil {
		return Scope{}, err
	}
	return Scope{tenants: tenants, collection: d.ID()}, nil
}

// Own is the scope WITHOUT share widening: readable_tenants(tenant), own
// plus public. It is what GET /v1/documents uses on the caller's default
// collection (documents.py:2541; plan 4.2 row 10). d must allow read and
// must have been made for p.
func Own(p authz.Principal, d authz.Decision) (Scope, error) {
	tenant, err := check(p, d)
	if err != nil {
		return Scope{}, err
	}
	tenants, err := readable(tenant)
	if err != nil {
		return Scope{}, err
	}
	return Scope{tenants: tenants, collection: d.ID()}, nil
}

// ForEach is For for every decision of a multi-collection read or a
// listing: one Scope per decision, in order, never merged. Any decision
// that does not allow read fails the whole call.
func ForEach(p authz.Principal, ds []authz.Decision) ([]Scope, error) {
	out := make([]Scope, len(ds))
	for i, d := range ds {
		s, err := For(p, d)
		if err != nil {
			return nil, err
		}
		out[i] = s
	}
	return out, nil
}
