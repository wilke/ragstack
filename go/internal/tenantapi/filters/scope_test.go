package filters

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
)

var mine = []string{"default", "public"}

func tenantCond(t *testing.T, s Scoped) Cond {
	t.Helper()
	var found []Cond
	for _, c := range s.Must() {
		if c.Key() == OwnerField {
			found = append(found, c)
		}
	}
	for _, c := range s.MustNot() {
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
			if got := strsOf(tenantCond(t, s)); !reflect.DeepEqual(got, mine) {
				t.Errorf("%s exclude=%v: tenant scope %v, want %v", h.in, exclude, got, mine)
			}
			if !reflect.DeepEqual(s.Tenants(), mine) {
				t.Errorf("Tenants() %v", s.Tenants())
			}
			for _, c := range e.Conds() {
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
		if n := len(s.MustNot()); n != 0 {
			t.Errorf("%s produced %d negations", row.In, n)
		}
		s, _ = e.WithExcludeBoilerplate().Scope(mine)
		not := s.MustNot()
		if len(not) != 1 || not[0].Key() != BoilerplateKey || not[0].Value().JSON() != true {
			t.Errorf("%s: exclude_boilerplate built %+v", row.In, not)
		}
		tenantCond(t, s)
	}
}

func TestServerNegationReplacesCallerKey(t *testing.T) {
	e, _ := Parse(json.RawMessage(`{"is_boilerplate":true,"a":1}`))
	s, _ := e.WithExcludeBoilerplate().WithExcludeBoilerplate().Scope(mine)
	if len(s.Must()) != 2 || len(s.MustNot()) != 1 {
		t.Fatalf("must %d must_not %d", len(s.Must()), len(s.MustNot()))
	}
	for _, c := range s.Must() {
		if c.Key() == BoilerplateKey {
			t.Fatal("caller's is_boilerplate kept beside the negation")
		}
	}
}

func TestScopeIsMandatory(t *testing.T) {
	e, _ := Parse(json.RawMessage(`{"a":1}`))
	if _, err := e.Scope(nil); !errors.Is(err, ErrNoTenants) {
		t.Errorf("nil tenants: %v", err)
	}
	if _, err := e.Scope([]string{}); !errors.Is(err, ErrNoTenants) {
		t.Errorf("empty tenants: %v", err)
	}
	var zero Scoped
	if !zero.IsZero() || zero.Matches(map[string]any{"a": json.Number("1")}) {
		t.Error("the zero Scoped must be refusable and match nothing")
	}
	s, _ := Expr{}.Scope(mine)
	if s.IsZero() || len(s.Must()) != 1 {
		t.Error("an empty caller filter still scopes")
	}
}

func TestScopeDoesNotAlias(t *testing.T) {
	e, _ := Parse(json.RawMessage(`{"a":["x","y"]}`))
	r := []string{"t1", "public"}
	s, _ := e.Scope(r)
	r[0] = "victim"
	if got := strsOf(tenantCond(t, s)); got[0] != "t1" || s.Tenants()[0] != "t1" {
		t.Errorf("scope aliased the caller's slice: %v", got)
	}
	v := s.Must()[0].Values()
	v[0] = StringScalar("mut")
	if s.Must()[0].Values()[0].Str() != "x" {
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
