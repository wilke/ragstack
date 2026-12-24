package text

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/ragstack/ragstack/internal/tenantapi/filters"
)

// Every read refuses a Scoped not made by Expr.Scope and sends nothing.
func TestUnscopedRefusedBeforeIO(t *testing.T) {
	rec := newRecorder(t)
	ctx := context.Background()
	for name, st := range map[string]Store{
		"es":     storeAt(t, rec.URL, "ragstack", 1.5, true),
		"memory": Memory(testEntry, "ragstack"),
	} {
		var zero filters.Scoped
		_, err1 := st.Search(ctx, "q", 5, zero)
		_, err2 := st.CountTenants(ctx, zero)
		_, err3 := st.ListDocuments(ctx, zero, 10, "")
		_, err4 := st.SymbolGlossaries(ctx, []string{"c1"}, zero, 0)
		for i, err := range []error{err1, err2, err3, err4} {
			if !errors.Is(err, filters.ErrUnscoped) {
				t.Errorf("%s call %d: err = %v, want ErrUnscoped", name, i, err)
			}
			var se *Error
			if errors.As(err, &se) {
				t.Errorf("%s call %d: an unscoped call must not look like a store error", name, i)
			}
		}
	}
	if got := rec.take(t); len(got) != 0 {
		t.Fatalf("%d requests sent for unscoped calls", len(got))
	}
}

// A builder output always carries exactly one tenant terms clause in
// bool.filter and never a tenant clause in must_not, for random filters.
func TestTenantClauseProperty(t *testing.T) {
	rng := rand.New(rand.NewSource(14))
	keys := []string{"doc_type", "year", "is_oa", "tenant_id", "is_boilerplate", "tags", "x"}
	vals := []string{`"a"`, `1`, `true`, `false`, `["a","b"]`, `[1,2]`, `[]`, `"victim"`, `["victim","public"]`}
	for i := 0; i < 2000; i++ {
		n := rng.Intn(5)
		parts := make([]string, 0, n)
		for j := 0; j < n; j++ {
			parts = append(parts, fmt.Sprintf("%q: %s", keys[rng.Intn(len(keys))], vals[rng.Intn(len(vals))]))
		}
		raw := "{" + strings.Join(parts, ", ") + "}"
		e, err := filters.Parse(json.RawMessage(raw))
		if err != nil {
			continue // a grammar refusal (e.g. year: "a") never reaches a builder
		}
		if rng.Intn(2) == 0 {
			e = e.WithExcludeBoilerplate()
		}
		s, err := e.Scope(tset{"acme", "public"})
		if err != nil {
			t.Fatal(err)
		}
		for _, build := range []func() ([]byte, error){
			func() ([]byte, error) { return searchBody("q", 5, float64(rng.Intn(2)), s) },
			func() ([]byte, error) { return countBody(s) },
			func() ([]byte, error) { return listBody(s, 10, nil) },
			func() ([]byte, error) { return glossaryBody([]string{"c"}, s) },
		} {
			body, err := build()
			if err != nil {
				t.Fatal(err)
			}
			var doc struct {
				Query struct {
					Bool struct {
						Filter  []map[string]map[string]any `json:"filter"`
						MustNot []map[string]map[string]any `json:"must_not"`
					} `json:"bool"`
				} `json:"query"`
			}
			if err := json.Unmarshal(body, &doc); err != nil {
				t.Fatalf("%s: %v", body, err)
			}
			tenantClauses := 0
			for _, c := range doc.Query.Bool.Filter {
				if v, ok := c["terms"]["metadata.tenant_id"]; ok {
					tenantClauses++
					if fmt.Sprint(v) != "[acme public]" {
						t.Fatalf("%s: tenant clause %v", raw, v)
					}
				}
				if _, ok := c["term"]["metadata.tenant_id"]; ok {
					t.Fatalf("%s: caller tenant_id survived: %s", raw, body)
				}
			}
			if tenantClauses != 1 {
				t.Fatalf("%s: %d tenant clauses in %s", raw, tenantClauses, body)
			}
			for _, c := range doc.Query.Bool.MustNot {
				for _, inner := range c {
					if _, ok := inner["metadata.tenant_id"]; ok {
						t.Fatalf("%s: tenant clause negated: %s", raw, body)
					}
				}
			}
		}
	}
}

// A Scoped carrying caller conditions narrows a count/listing (Go-only: Python
// passes a bare tenant list there), it never widens it.
func TestScopeQueryKeepsCallerConditions(t *testing.T) {
	s := scoped(t, `{"doc_type": "a"}`, true, tset{"acme"})
	body, err := countBody(s)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"query":{"bool":{"filter":[{"term":{"metadata.doc_type":"a"}},{"terms":{"metadata.tenant_id":["acme"]}}],"must_not":[{"term":{"metadata.is_boilerplate":true}}]}}}`
	if string(body) != want {
		t.Fatalf("got %s", body)
	}
}
