package filters

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

// tset is the test's Readable; production code gets one from tenancy only.
type tset []string

func (t tset) ReadableTenants() []string { return t }
func (t tset) CollectionID() string      { return testEntry }

// testEntry is the registry entry id the tests' scopes are made for.
const testEntry = "entry-1"

// bound is a Readable for a chosen collection id.
type bound struct {
	tset
	id string
}

func (b bound) CollectionID() string { return b.id }

// A Scoped carries the collection id of its Readable; For accepts exactly
// that id and nothing else, and the zero Scoped is refused before the id is
// looked at.
func TestScopedIsBoundToItsCollection(t *testing.T) {
	for _, id := range []string{"", " ", "\t\n"} {
		if s, err := (Expr{}).Scope(bound{mine, id}); !errors.Is(err, ErrNoCollection) || s.check() == nil {
			t.Errorf("collection id %q: err = %v", id, err)
		}
	}
	a, err := Expr{}.Scope(bound{mine, "A"})
	if err != nil {
		t.Fatal(err)
	}
	if id, err := a.CollectionID(); err != nil || id != "A" {
		t.Fatalf("CollectionID = %q, %v", id, err)
	}
	if err := a.For("A"); err != nil {
		t.Fatalf("For(own id): %v", err)
	}
	for _, other := range []string{"B", "a", "A ", " A", "", "A\x00"} {
		if err := a.For(other); !errors.Is(err, ErrWrongCollection) {
			t.Errorf("For(%q) = %v, want ErrWrongCollection", other, err)
		}
	}
	// WithExcludeBoilerplate and a caller filter keep the binding.
	e, _ := Parse([]byte(`{"year": 2020, "tenant_id": "x"}`))
	s, _ := e.WithExcludeBoilerplate().Scope(bound{mine, "A"})
	if s.For("A") != nil || !errors.Is(s.For("B"), ErrWrongCollection) {
		t.Error("the binding did not survive a filter and an exclusion")
	}
	var zero Scoped
	if err := zero.For("A"); !errors.Is(err, ErrUnscoped) {
		t.Errorf("zero.For = %v", err)
	}
	if err := zero.For(""); !errors.Is(err, ErrUnscoped) {
		t.Errorf("zero.For(\"\") = %v", err)
	}
	if id, err := zero.CollectionID(); id != "" || !errors.Is(err, ErrUnscoped) {
		t.Errorf("zero.CollectionID = %q, %v", id, err)
	}
	// A Scoped with tenants and conditions but no collection is not usable.
	forged := Scoped{conds: a.conds, tenants: a.tenants}
	if _, _, err := forged.Clauses(); !errors.Is(err, ErrUnscoped) {
		t.Errorf("a Scoped without a collection built clauses: %v", err)
	}
	if forged.Matches(map[string]any{"tenant_id": "default"}) {
		t.Error("a Scoped without a collection matched")
	}
}

var mine = tset{"default", "public"}

// must and mustNot are Clauses for a Scoped the test knows is valid.
func must(t *testing.T, s Scoped) []Cond {
	t.Helper()
	m, _, err := s.Clauses()
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func mustNot(t *testing.T, s Scoped) []Cond {
	t.Helper()
	_, n, err := s.Clauses()
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func tenantsOf(t *testing.T, s Scoped) []string {
	t.Helper()
	ts, err := s.Tenants()
	if err != nil {
		t.Fatal(err)
	}
	return ts
}

func tenantCond(t *testing.T, s Scoped) Cond {
	t.Helper()
	var found []Cond
	for _, c := range must(t, s) {
		if c.Key() == OwnerField {
			found = append(found, c)
		}
	}
	for _, c := range mustNot(t, s) {
		if c.Key() == OwnerField {
			t.Fatalf("tenant field negated: %+v", c)
		}
	}
	if len(found) != 1 {
		t.Fatalf("want exactly one tenant condition in Must, got %d", len(found))
	}
	return found[0]
}

func strsOf(c Cond) []string {
	var out []string
	for _, v := range c.Values() {
		out = append(out, v.Str())
	}
	return out
}

// Port of tests/api/test_exclude_boilerplate.py HOSTILE_FILTERS and
// test_no_wire_value_can_construct_a_negation.
func TestHostileFiltersCannotWidenScope(t *testing.T) {
	hostile := []struct {
		in      string
		refused bool
	}{
		{`{"tenant_id":"victim"}`, false},
		{`{"tenant_id":["victim","public"]}`, false},
		{`{"tenant_id":[]}`, false},
		{`{"tenant_id":{"not":"public"}}`, true},
		{`{"is_boilerplate":{"not":true}}`, true},
		{`{"is_boilerplate":false}`, false},
		{`{"tenant_id":{"$ne":"public"}}`, true},
		{`{"is_boilerplate":{"$ne":true}}`, true},
		{`{"is_boilerplate":{"gte":1}}`, true},
		{`{"is_boilerplate":[true]}`, true},
		{`{"tenant_id":"victim","tenant_id":"other"}`, false},
	}
	for _, h := range hostile {
		for _, exclude := range []bool{false, true} {
			e, err := Parse(json.RawMessage(h.in))
			if h.refused {
				var fe *Error
				if !errors.As(err, &fe) {
					t.Errorf("%s: want a 400, got %v", h.in, err)
				}
				continue
			}
			if err != nil {
				t.Fatalf("%s: %v", h.in, err)
			}
			if exclude {
				e = e.WithExcludeBoilerplate()
			}
			s, err := e.Scope(mine)
			if err != nil {
				t.Fatal(err)
			}
			if got := strsOf(tenantCond(t, s)); !reflect.DeepEqual(got, []string(mine)) {
				t.Errorf("%s exclude=%v: tenant scope %v, want %v", h.in, exclude, got, mine)
			}
			if !reflect.DeepEqual(tenantsOf(t, s), []string(mine)) {
				t.Errorf("Tenants() %v", tenantsOf(t, s))
			}
			for _, c := range e.callerConds() {
				if c.Key() == OwnerField {
					t.Errorf("%s: caller tenant_id survived into the Expr", h.in)
				}
			}
		}
	}
}

// No wire input yields a negation; the only one is the server's.
func TestOnlyTheServerNegates(t *testing.T) {
	g := loadGolden(t)
	for _, row := range g.Validate {
		e, err := Parse(json.RawMessage(row.In))
		if err != nil {
			continue
		}
		s, _ := e.Scope(mine)
		if n := len(mustNot(t, s)); n != 0 {
			t.Errorf("%s produced %d negations", row.In, n)
		}
		s, _ = e.WithExcludeBoilerplate().Scope(mine)
		not := mustNot(t, s)
		if len(not) != 1 || not[0].Key() != BoilerplateKey || not[0].Value().JSON() != true {
			t.Errorf("%s: exclude_boilerplate built %+v", row.In, not)
		}
		tenantCond(t, s)
	}
}

func TestServerNegationReplacesCallerKey(t *testing.T) {
	e, _ := Parse(json.RawMessage(`{"is_boilerplate":true,"a":1}`))
	s, _ := e.WithExcludeBoilerplate().WithExcludeBoilerplate().Scope(mine)
	if len(must(t, s)) != 2 || len(mustNot(t, s)) != 1 {
		t.Fatalf("must %d must_not %d", len(must(t, s)), len(mustNot(t, s)))
	}
	for _, c := range must(t, s) {
		if c.Key() == BoilerplateKey {
			t.Fatal("caller's is_boilerplate kept beside the negation")
		}
	}
}

func TestScopeIsMandatory(t *testing.T) {
	e, _ := Parse(json.RawMessage(`{"a":1}`))
	for name, r := range map[string]Readable{"nil": nil, "nil-list": tset(nil), "empty": tset{}} {
		if s, err := e.Scope(r); !errors.Is(err, ErrNoTenants) || s.check() == nil {
			t.Errorf("%s tenants: %v", name, err)
		}
	}
	s, _ := Expr{}.Scope(mine)
	if len(must(t, s)) != 1 || len(mustNot(t, s)) != 0 {
		t.Error("an empty caller filter still scopes")
	}
}

// Finding 4: an empty or whitespace-only tenant is refused, never scoped;
// duplicates collapse in order, as readable_tenants does.
func TestScopeTenantNames(t *testing.T) {
	for _, bad := range []tset{{""}, {"   "}, {"\t\n"}, {"acme", ""}, {"acme", "public", " \u00a0"}} {
		if _, err := (Expr{}).Scope(bad); !errors.Is(err, ErrBadTenant) {
			t.Errorf("%q: %v", []string(bad), err)
		}
	}
	s, err := Expr{}.Scope(tset{"acme", "public", "acme", "owner", "public"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"acme", "public", "owner"}
	if got := tenantsOf(t, s); !reflect.DeepEqual(got, want) {
		t.Errorf("Tenants() %v, want %v", got, want)
	}
	if got := strsOf(tenantCond(t, s)); !reflect.DeepEqual(got, want) {
		t.Errorf("tenant condition %v, want %v", got, want)
	}
}

// Finding 3: the zero Scoped is unusable by construction. Every accessor a
// builder uses fails closed, so a builder that forgets to check cannot send
// an unscoped query.
func TestZeroScopedFailsClosed(t *testing.T) {
	for name, s := range map[string]Scoped{
		"zero":            {},
		"conds-only":      {conds: []Cond{{key: "a", op: Eq, val: IntScalar(1)}}},
		"tenants-only":    {tenants: []string{"acme"}},
		"tenant-mismatch": {conds: []Cond{{key: OwnerField, op: In, vals: []Scalar{StringScalar("victim")}, elem: KindString}}, tenants: []string{"acme"}},
		"tenant-eq":       {conds: []Cond{{key: OwnerField, op: Eq, val: StringScalar("acme")}}, tenants: []string{"acme"}},
		"tenant-negated":  {conds: []Cond{{key: OwnerField, op: NotEq, val: StringScalar("acme")}}, tenants: []string{"acme"}},
		"tenant-twice": {conds: []Cond{
			{key: OwnerField, op: In, vals: []Scalar{StringScalar("acme")}, elem: KindString},
			{key: OwnerField, op: In, vals: []Scalar{StringScalar("acme")}, elem: KindString}}, tenants: []string{"acme"}},
		"slot-unfilled": {conds: []Cond{{key: OwnerField, op: opTenantSlot},
			{key: OwnerField, op: In, vals: []Scalar{StringScalar("acme")}, elem: KindString}}, tenants: []string{"acme"}},
	} {
		m, n, err := s.Clauses()
		if !errors.Is(err, ErrUnscoped) || m != nil || n != nil {
			t.Errorf("%s: Clauses() = %v, %v, %v", name, m, n, err)
		}
		if ts, err := s.Tenants(); !errors.Is(err, ErrUnscoped) || ts != nil {
			t.Errorf("%s: Tenants() = %v, %v", name, ts, err)
		}
		if err := s.CheckChunkKeys(); !errors.Is(err, ErrUnscoped) {
			t.Errorf("%s: CheckChunkKeys() = %v", name, err)
		}
		if s.Matches(map[string]any{"tenant_id": "acme", "a": json.Number("1")}) {
			t.Errorf("%s: matched", name)
		}
	}
}

// Finding 3: every exported way to obtain a Scoped yields one whose Clauses
// hold exactly one tenant In over Tenants(), and no negated tenant.
func TestEveryScopedCarriesTheTenant(t *testing.T) {
	g := loadGolden(t)
	var exprs []Expr
	for _, row := range g.Validate {
		if e, err := Parse(json.RawMessage(row.In)); err == nil {
			exprs = append(exprs, e, e.WithExcludeBoilerplate())
		}
		var m map[string]any
		d := json.NewDecoder(strings.NewReader(row.In))
		d.UseNumber()
		if d.Decode(&m) == nil {
			if e, err := FromMap(m); err == nil {
				exprs = append(exprs, e, e.WithExcludeBoilerplate().WithExcludeBoilerplate())
			}
		}
	}
	exprs = append(exprs, Expr{}, Expr{}.WithExcludeBoilerplate())
	for _, r := range []tset{{"acme"}, {"acme", "public"}, {"public"}, {"acme", "public", "owner-t", "acme"}} {
		for _, e := range exprs {
			s, err := e.Scope(r)
			if err != nil {
				t.Fatal(err)
			}
			tc := tenantCond(t, s) // exactly one, in must, never negated
			if !reflect.DeepEqual(strsOf(tc), tenantsOf(t, s)) || tc.Op() != In {
				t.Fatalf("tenant condition %v vs Tenants %v", strsOf(tc), tenantsOf(t, s))
			}
		}
	}
	if len(exprs) < 100 {
		t.Fatalf("only %d expressions", len(exprs))
	}
}

func TestScopeDoesNotAlias(t *testing.T) {
	e, _ := Parse(json.RawMessage(`{"a":["x","y"]}`))
	r := tset{"t1", "public"}
	s, _ := e.Scope(r)
	r[0] = "victim"
	if got := strsOf(tenantCond(t, s)); got[0] != "t1" || tenantsOf(t, s)[0] != "t1" {
		t.Errorf("scope aliased the caller's slice: %v", got)
	}
	v := must(t, s)[0].Values()
	v[0] = StringScalar("mut")
	if must(t, s)[0].Values()[0].Str() != "x" {
		t.Error("Values() aliased")
	}
}

// tests/unit/test_get_chunks_filters.py: the four refused get_chunks keys.
func TestCheckChunkKeys(t *testing.T) {
	for _, k := range []string{"doc_id", "chunk_id", "content", "library_id", "start_char", "end_char"} {
		e, err := Parse(json.RawMessage(`{"` + k + `":"x"}`))
		if err != nil {
			t.Fatal(err)
		}
		s, _ := e.Scope(mine)
		err = s.CheckChunkKeys()
		var fe *Error
		if !errors.As(err, &fe) || fe.Kind != UnknownKey || fe.Key != k ||
			fe.Error() != "unsupported get_chunks filter key: '"+k+"'" {
			t.Errorf("%s: %v", k, err)
		}
	}
	s, _ := Expr{}.Scope(mine)
	if err := s.CheckChunkKeys(); err != nil {
		t.Errorf("tenant-only scope refused: %v", err)
	}
}

// field_matches: list-valued payloads and Python equality.
func TestMatchesPythonEquality(t *testing.T) {
	cases := []struct {
		filter string
		meta   map[string]any
		want   bool
	}{
		{`{"n":1}`, map[string]any{"n": true}, true},
		{`{"n":1}`, map[string]any{"n": float64(1)}, true},
		{`{"n":1}`, map[string]any{"n": json.Number("1.0")}, true},
		{`{"n":1}`, map[string]any{"n": "1"}, false},
		{`{"n":true}`, map[string]any{"n": json.Number("1")}, true},
		{`{"n":12345678901234567890}`, map[string]any{"n": json.Number("12345678901234567890")}, true},
		{`{"n":12345678901234567890}`, map[string]any{"n": json.Number("12345678901234567891")}, false},
		{`{"a":"b"}`, map[string]any{"a": []any{"x", "b"}}, true},
		{`{"a":["q","b"]}`, map[string]any{"a": []any{"x", "b"}}, true},
		{`{"a":[]}`, map[string]any{"a": []any{"x"}}, false},
		{`{"a":"b"}`, map[string]any{}, false},
		{`{"a":"b"}`, map[string]any{"a": nil}, false},
		{`{"a":"b"}`, map[string]any{"a": map[string]any{"b": "b"}}, false},
	}
	for _, c := range cases {
		e, err := Parse(json.RawMessage(c.filter))
		if err != nil {
			t.Fatal(err)
		}
		s, _ := e.Scope(mine)
		c.meta["tenant_id"] = "default"
		if got := s.Matches(c.meta); got != c.want {
			t.Errorf("%s vs %v: got %v", c.filter, c.meta, got)
		}
	}
	// the negation keeps an absent key and drops a stamped true
	s, _ := Expr{}.WithExcludeBoilerplate().Scope(mine)
	if !s.Matches(map[string]any{"tenant_id": "public"}) ||
		s.Matches(map[string]any{"tenant_id": "public", "is_boilerplate": true}) ||
		!s.Matches(map[string]any{"tenant_id": "public", "is_boilerplate": false}) {
		t.Error("negation semantics")
	}
	// the tenant is re-asserted against the payload
	if s.Matches(map[string]any{"tenant_id": "victim"}) || s.Matches(map[string]any{}) {
		t.Error("an out-of-scope or unstamped record matched")
	}
}
