package filters

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
)

// Readable is the set of tenants a caller may read: Python's
// readable_tenants (own tenant, "public", share-owner extras).
//
// It is an interface so that this package does not depend on the tenancy
// package (plan §4.3.2, step P10). That package's opaque scope type, built
// only from an authorization decision that allows read (tenancy.For), is
// meant to be the ONLY implementation in production code. A handler must
// never implement Readable, or build a value of one, from request data: the
// tenant set comes from the authenticated principal and the registry entry,
// never from the body, the query string or a header. Tests may implement it.
//
// A Readable is made for ONE collection and says which: CollectionID is the
// registry entry id (never a Qdrant collection or ES index name) the tenant
// set was computed for. Scope carries it into the Scoped, and every store
// handle compares it with the entry id it was built for (Scoped.For), so a
// tenant set computed for one collection cannot filter a read of another.
type Readable interface {
	ReadableTenants() []string
	CollectionID() string
}

// Scoped is an Expr bound to the tenants the caller may read: the only value
// the store builders accept (see the package doc). Its fields are unexported,
// so the only ways to hold one are Expr.Scope and the zero value. The zero
// Scoped fails closed: Clauses, Tenants and CheckChunkKeys return
// ErrUnscoped and Matches is false.
type Scoped struct {
	conds      []Cond
	tenants    []string
	collection string // the registry entry id the tenant set was made for
}

var (
	// ErrNoTenants is returned by Scope for a nil Readable or an empty
	// tenant list: an unscoped read would cross every tenant (the ES
	// builder's fail-closed rule).
	ErrNoTenants = errors.New("filters: a scoped filter needs at least one readable tenant")
	// ErrBadTenant is returned by Scope for an empty or whitespace-only
	// tenant name.
	ErrBadTenant = errors.New("filters: a readable tenant name is empty or whitespace-only")
	// ErrUnscoped is returned by every Scoped accessor a builder uses when
	// the value was not made by Scope (the zero Scoped) or does not hold
	// exactly one tenant condition over its tenant list. A builder must
	// answer it with an internal error, never send a query without a filter.
	ErrUnscoped = errors.New("filters: filter is not tenant-scoped (a Scoped not made by Expr.Scope)")
	// ErrNoCollection is returned by Scope for a Readable that names no
	// collection (an empty or whitespace-only CollectionID): a tenant set
	// that belongs to no collection cannot be checked against a store.
	ErrNoCollection = errors.New("filters: a scoped filter needs the collection id it was made for")
	// ErrWrongCollection is returned by Scoped.For, and so by every store
	// read, when the Scoped was made for another collection than the one
	// about to be read. A store must answer it with an internal error and
	// send nothing.
	ErrWrongCollection = errors.New("filters: the scoped filter was made for another collection")
)

// Scope binds e to r's tenants, Python's scope_filters: the tenant condition
// `tenant_id IN readable` takes the position of a caller-sent tenant_id (whose
// value is discarded) or is appended last. Nothing in e can widen, negate or
// remove it: e holds no tenant condition, and WithExcludeBoilerplate is the
// only source of a negation.
//
// The tenant list is normalised as readable_tenants does, order kept and
// duplicates dropped. Unlike Python, which skips an empty extra, an empty or
// whitespace-only name is refused (ErrBadTenant): it would be a store-side
// tenant no one owns, and it means the caller's set was built wrongly.
func (e Expr) Scope(r Readable) (Scoped, error) {
	if r == nil {
		return Scoped{}, ErrNoTenants
	}
	tenants, err := normaliseTenants(r.ReadableTenants())
	if err != nil {
		return Scoped{}, err
	}
	collection := r.CollectionID()
	if strings.TrimSpace(collection) == "" {
		return Scoped{}, ErrNoCollection
	}
	vals := make([]Scalar, len(tenants))
	for i, t := range tenants {
		vals[i] = StringScalar(t)
	}
	tc := Cond{key: OwnerField, op: In, vals: vals, elem: KindString}
	out := make([]Cond, 0, len(e.conds)+1)
	placed := false
	for _, c := range e.conds {
		if c.op == opTenantSlot {
			out = append(out, tc)
			placed = true
			continue
		}
		out = append(out, c)
	}
	if !placed {
		out = append(out, tc)
	}
	s := Scoped{conds: out, tenants: tenants, collection: collection}
	if err := s.check(); err != nil {
		return Scoped{}, err
	}
	return s, nil
}

func normaliseTenants(names []string) ([]string, error) {
	out := make([]string, 0, len(names))
	seen := make(map[string]bool, len(names))
	for _, t := range names {
		if strings.TrimSpace(t) == "" {
			return nil, ErrBadTenant
		}
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	if len(out) == 0 {
		return nil, ErrNoTenants
	}
	return out, nil
}

// check is the invariant every accessor asserts: a non-empty tenant list, a
// collection id, and exactly one OwnerField condition, an In over exactly
// that list. A Scoped
// that fails it is used by no builder.
func (s Scoped) check() error {
	if len(s.tenants) == 0 || s.collection == "" {
		return ErrUnscoped
	}
	n := 0
	for _, c := range s.conds {
		if c.op == opTenantSlot {
			return ErrUnscoped
		}
		if c.key != OwnerField {
			continue
		}
		if c.op != In || c.elem != KindString || len(c.vals) != len(s.tenants) {
			return ErrUnscoped
		}
		for i, v := range c.vals {
			if v.kind != KindString || v.s != s.tenants[i] {
				return ErrUnscoped
			}
		}
		n++
	}
	if n != 1 {
		return ErrUnscoped
	}
	return nil
}

// CollectionID is the registry entry id the Scoped was made for;
// ErrUnscoped for a Scoped not made by Scope.
func (s Scoped) CollectionID() (string, error) {
	if err := s.check(); err != nil {
		return "", err
	}
	return s.collection, nil
}

// For is the check every store read runs first, before it builds or sends
// anything: entryID is the registry entry id the store handle was built
// for. It returns ErrUnscoped for a Scoped not made by Scope and
// ErrWrongCollection (wrapped) when the Scoped was made for another entry
// or entryID is empty. Ids are compared exactly; physical store names are
// never compared, because two entries can share one.
func (s Scoped) For(entryID string) error {
	if err := s.check(); err != nil {
		return err
	}
	if entryID == "" || s.collection != entryID {
		return fmt.Errorf("%w: made for %q, used on %q", ErrWrongCollection, s.collection, entryID)
	}
	return nil
}

// Tenants is a copy of the readable tenant list, normalised; ErrUnscoped for
// a Scoped not made by Scope.
func (s Scoped) Tenants() ([]string, error) {
	if err := s.check(); err != nil {
		return nil, err
	}
	return append([]string{}, s.tenants...), nil
}

// Clauses is what a store builder sends: must is the Eq and In conditions
// and mustNot the NotEq conditions (today at most is_boilerplate), each in
// Python's dict order. When err is nil, must holds exactly one OwnerField
// condition (an In over Tenants()) and mustNot holds none; must is never
// empty, mustNot may be. When err is non-nil (ErrUnscoped) both are nil and
// the builder must not send anything.
func (s Scoped) Clauses() (must, mustNot []Cond, err error) {
	if err := s.check(); err != nil {
		return nil, nil, err
	}
	for _, c := range s.conds {
		switch c.op {
		case Eq, In:
			must = append(must, c)
		case NotEq:
			mustNot = append(mustNot, c)
		}
	}
	return must, mustNot, nil
}

// CheckChunkKeys is validate_filters, run by get_chunks (and so by context
// expansion) before any lookup: a key that can never match a Chunk.metadata
// field (PAYLOAD_RESERVED, library_id) is an UnknownKey *Error, and a Scoped
// not made by Scope is ErrUnscoped. The query boundary does not run it;
// Python reaches it only when context expansion runs, so callers must run it
// at that same point to answer identically.
func (s Scoped) CheckChunkKeys() error {
	if err := s.check(); err != nil {
		return err
	}
	for _, c := range s.conds {
		if refusedChunkKey(c.key) {
			return &Error{Kind: UnknownKey, Key: c.key,
				msg: "unsupported get_chunks filter key: " + pyStr(c.key)}
		}
	}
	return nil
}

// Matches is payload_matches: does a chunk's metadata (the payload with the
// reserved Chunk fields removed, numbers as json.Number or float64) satisfy
// every condition, tenant included? A list-valued field matches by any
// element (#828); an absent field satisfies a NotEq and nothing else.
// Equality is Python's: 1 == 1.0 == True, "1" != 1.
//
// A Scoped not made by Scope matches nothing.
func (s Scoped) Matches(meta map[string]any) bool {
	if s.check() != nil {
		return false
	}
	for _, c := range s.conds {
		if !c.matches(meta[c.key]) {
			return false
		}
	}
	return true
}

func (c Cond) matches(actual any) bool {
	elems, many := actual.([]any)
	hit := func(v Scalar) bool {
		if !many {
			return pyEq(actual, v)
		}
		for _, a := range elems {
			if pyEq(a, v) {
				return true
			}
		}
		return false
	}
	switch c.op {
	case Eq:
		return hit(c.val)
	case NotEq:
		return !hit(c.val)
	case In:
		for _, v := range c.vals {
			if hit(v) {
				return true
			}
		}
	}
	return false
}

// pyEq is Python's == between a decoded payload value and a filter scalar.
func pyEq(actual any, v Scalar) bool {
	if v.kind == KindString {
		s, ok := actual.(string)
		return ok && s == v.s
	}
	want := new(big.Rat)
	if v.kind == KindBool {
		if v.b {
			want.SetInt64(1)
		}
	} else if _, ok := want.SetString(v.s); !ok {
		return false
	}
	got, ok := numberOf(actual)
	return ok && got.Cmp(want) == 0
}

// numberOf is a payload value as an exact number, if Python would compare it
// numerically (bool, int, float; NaN and ±inf never equal an integer).
func numberOf(a any) (*big.Rat, bool) {
	switch t := a.(type) {
	case bool:
		if t {
			return big.NewRat(1, 1), true
		}
		return new(big.Rat), true
	case int:
		return new(big.Rat).SetInt64(int64(t)), true
	case int64:
		return new(big.Rat).SetInt64(t), true
	case float64:
		return ratOfFloat(t)
	case json.Number:
		lit := t.String()
		if !strings.ContainsAny(lit, ".eE") {
			return new(big.Rat).SetString(lit)
		}
		f, err := strconv.ParseFloat(lit, 64)
		if err != nil && !errors.Is(err, strconv.ErrRange) {
			return nil, false
		}
		return ratOfFloat(f)
	}
	return nil, false
}

func ratOfFloat(f float64) (*big.Rat, bool) {
	if math.IsInf(f, 0) || math.IsNaN(f) {
		return nil, false
	}
	return new(big.Rat).SetFloat64(f), true
}
