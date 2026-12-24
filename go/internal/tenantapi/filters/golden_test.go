package filters

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
)

// python_golden.json is produced by testdata/gen_python_golden.py from the
// Python implementation; every error string in it is Python's str(e). These
// tests pin the client-visible 400 text byte for byte.
type golden struct {
	Tenant   string   `json:"tenant"`
	Extra    []string `json:"extra"`
	Validate []struct {
		In         string `json:"in"`
		OK         bool   `json:"ok"`
		Parse      bool   `json:"parse"` // json.loads raised; FastAPI's parse 400
		Error      string `json:"error"`
		Key        string `json:"key"`
		ChunkError string `json:"chunk_error"`
	} `json:"validate"`
	Scope []struct {
		In      string  `json:"in"`
		Exclude bool    `json:"exclude_boilerplate"`
		Conds   [][]any `json:"conds"`
	} `json:"scope"`
	Matches []struct {
		Filters  string `json:"filters"`
		Exclude  bool   `json:"exclude_boilerplate"`
		Metadata string `json:"metadata"`
		Match    bool   `json:"match"`
	} `json:"matches"`
}

func loadGolden(t *testing.T) golden {
	t.Helper()
	b, err := os.ReadFile("testdata/python_golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var g golden
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if err := d.Decode(&g); err != nil {
		t.Fatal(err)
	}
	if len(g.Validate) == 0 || len(g.Scope) == 0 || len(g.Matches) == 0 {
		t.Fatal("empty golden file")
	}
	return g
}

func readable(g golden) tset {
	base := tset{g.Tenant, "public"}
	return append(base, g.Extra...)
}

func TestGoldenValidate(t *testing.T) {
	g := loadGolden(t)
	for _, row := range g.Validate {
		name := row.In
		if len(name) > 80 {
			name = fmt.Sprintf("%s...(%d bytes)", name[:60], len(name))
		}
		t.Run(name, func(t *testing.T) {
			e, err := Parse(json.RawMessage(row.In))
			if row.OK {
				if err != nil {
					t.Fatalf("Python accepts, Go refused: %v", err)
				}
				s, err := e.Scope(tset{g.Tenant, "public"})
				if err != nil {
					t.Fatal(err)
				}
				got := ""
				if err := s.CheckChunkKeys(); err != nil {
					fe := err.(*Error)
					if fe.Kind != UnknownKey {
						t.Fatalf("kind %v", fe.Kind)
					}
					got = err.Error()
				}
				if got != row.ChunkError {
					t.Fatalf("chunk check:\n got %q\nwant %q", got, row.ChunkError)
				}
				return
			}
			fe, ok := err.(*Error)
			if !ok {
				t.Fatalf("Python refuses with %q, Go: %v", row.Error, err)
			}
			if fe.Error() != row.Error {
				t.Fatalf("message:\n got %q\nwant %q", fe.Error(), row.Error)
			}
			kind := InvalidValue
			if row.Parse {
				kind = Unparseable
			}
			if fe.Key != row.Key || fe.Kind != kind || fe.Status() != 400 {
				t.Fatalf("key %q kind %v status %d, want key %q kind %v", fe.Key, fe.Kind, fe.Status(), row.Key, kind)
			}
		})
	}
}

// FromMap sees what wire.QueryRequest holds: same verdict always, same text
// whenever key order cannot matter. Rows encoding/json cannot decode (NaN and
// Infinity, nesting past its 10,000 levels) never reach FromMap.
func TestGoldenFromMap(t *testing.T) {
	g := loadGolden(t)
	for _, row := range g.Validate {
		var m map[string]any
		d := json.NewDecoder(strings.NewReader(row.In))
		d.UseNumber()
		if err := d.Decode(&m); err != nil {
			if !row.Parse && !strings.Contains(row.In, "NaN") && !strings.Contains(row.In, "Infinity") {
				t.Fatalf("%s: %v", row.In, err)
			}
			continue
		}
		_, err := FromMap(m)
		if (err == nil) != row.OK {
			t.Errorf("%s: FromMap err=%v, Python ok=%v", row.In, err, row.OK)
			continue
		}
		orderFree := len(m) == 1 && strings.Count(row.In, "{") == 1
		if err != nil && orderFree && err.Error() != row.Error {
			t.Errorf("%s:\n got %q\nwant %q", row.In, err.Error(), row.Error)
		}
	}
}

func opName(o Op) string {
	return map[Op]string{Eq: "eq", In: "in", NotEq: "not"}[o]
}

func condJSON(c Cond) any {
	if c.Op() == In {
		vs := make([]any, 0)
		for _, v := range c.Values() {
			vs = append(vs, v.JSON())
		}
		return vs
	}
	return c.Value().JSON()
}

func TestGoldenScopeOrder(t *testing.T) {
	g := loadGolden(t)
	for _, row := range g.Scope {
		e, err := Parse(json.RawMessage(row.In))
		if err != nil {
			t.Fatal(err)
		}
		if row.Exclude {
			e = e.WithExcludeBoilerplate()
		}
		s, err := e.Scope(readable(g))
		if err != nil {
			t.Fatal(err)
		}
		var got [][]any
		for _, c := range s.conds {
			got = append(got, []any{c.Key(), opName(c.Op()), condJSON(c)})
		}
		gb, _ := json.Marshal(got)
		wb, _ := json.Marshal(row.Conds)
		if !bytes.Equal(gb, wb) {
			t.Errorf("%s exclude=%v:\n got %s\nwant %s", row.In, row.Exclude, gb, wb)
		}
	}
}

func TestGoldenMatches(t *testing.T) {
	g := loadGolden(t)
	for _, row := range g.Matches {
		e, err := Parse(json.RawMessage(row.Filters))
		if err != nil {
			t.Fatal(err)
		}
		s, err := e.Scope(readable(g))
		if err != nil {
			t.Fatal(err)
		}
		if row.Exclude {
			// Python applies the negation to the scoped dict here; the
			// predicate does not depend on order.
			s, _ = e.WithExcludeBoilerplate().Scope(readable(g))
		}
		var meta map[string]any
		d := json.NewDecoder(strings.NewReader(row.Metadata))
		d.UseNumber()
		if err := d.Decode(&meta); err != nil {
			t.Fatal(err)
		}
		if got := s.Matches(meta); got != row.Match {
			t.Errorf("filters %s exclude=%v metadata %s: got %v, Python %v",
				row.Filters, row.Exclude, row.Metadata, got, row.Match)
		}
	}
}

func TestGoldenCounts(t *testing.T) {
	g := loadGolden(t)
	var refused int
	for _, r := range g.Validate {
		if !r.OK {
			refused++
		}
	}
	var parse int
	for _, r := range g.Validate {
		if r.Parse {
			parse++
		}
	}
	t.Logf("golden: %d validate rows (%d refused, %d by json.loads), %d scope rows, %d match rows",
		len(g.Validate), refused, parse, len(g.Scope), len(g.Matches))
	if parse == 0 {
		t.Fatal("no parse-400 rows")
	}
	if !reflect.DeepEqual([]string(readable(g)[:2]), []string{"acme", "public"}) {
		t.Fatal("unexpected golden tenant")
	}
}
