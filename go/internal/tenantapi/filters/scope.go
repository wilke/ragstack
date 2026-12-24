package filters

import (
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"strconv"
	"strings"
)

// Scoped is an Expr bound to the tenants the caller may read: the only value
// the store builders accept (see the package doc). The zero Scoped is
// invalid and must be refused by every builder.
type Scoped struct {
	conds   []Cond
	tenants []string
}

// ErrNoTenants is returned by Scope for an empty tenant list: an unscoped
// read would cross every tenant (the ES builder's fail-closed rule).
var ErrNoTenants = errors.New("filters: a scoped filter needs at least one readable tenant")

// Scope binds e to readable, Python's scope_filters: the tenant condition
// `tenant_id IN readable` takes the position of a caller-sent tenant_id (whose
// value is discarded) or is appended last. Nothing in e can widen, negate or
// remove it: e holds no tenant condition, and WithExcludeBoilerplate is the
// only source of a negation.
func (e Expr) Scope(readable []string) (Scoped, error) {
	if len(readable) == 0 {
		return Scoped{}, ErrNoTenants
	}
	vals := make([]Scalar, len(readable))
	for i, t := range readable {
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
	return Scoped{conds: out, tenants: append([]string{}, readable...)}, nil
}

// IsZero reports a Scoped not made by Scope.
func (s Scoped) IsZero() bool { return len(s.conds) == 0 }

// Tenants is a copy of the readable tenant list.
func (s Scoped) Tenants() []string { return append([]string{}, s.tenants...) }

// Conds is every condition in Python's dict order.
func (s Scoped) Conds() []Cond { return append([]Cond{}, s.conds...) }

// Must is the Eq and In conditions in order; exactly one is the tenant In.
func (s Scoped) Must() []Cond {
	var out []Cond
	for _, c := range s.conds {
		if c.op == Eq || c.op == In {
			out = append(out, c)
		}
	}
	return out
}

// MustNot is the NotEq conditions in order (today at most is_boilerplate).
func (s Scoped) MustNot() []Cond {
	var out []Cond
	for _, c := range s.conds {
		if c.op == NotEq {
			out = append(out, c)
		}
	}
	return out
}

// CheckChunkKeys is validate_filters, run by get_chunks (and so by context
// expansion) before any lookup: a key that can never match a Chunk.metadata
// field (PayloadReserved, library_id) is an UnknownKey *Error. The query
// boundary does not run it; Python reaches it only when context expansion
// runs, so callers must run it at that same point to answer identically.
func (s Scoped) CheckChunkKeys() error {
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
func (s Scoped) Matches(meta map[string]any) bool {
	if s.IsZero() {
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
