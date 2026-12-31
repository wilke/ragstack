package text

import (
	"context"
	"errors"
	"testing"

	"github.com/ragstack/ragstack/internal/tenantapi/filters"
)

type boundSet struct {
	tenants []string
	id      string
}

func (b boundSet) ReadableTenants() []string { return b.tenants }
func (b boundSet) CollectionID() string      { return b.id }

// A Scoped made for entry A is refused by the Store of entry B, on every
// read and on both backends, before anything is sent; also when A and B
// share the index, and also when B's id equals A's index name. The Store of
// A accepts it.
func TestScopeForAnotherEntryIsRefused(t *testing.T) {
	rec := newRecorder(t)
	ctx := context.Background()
	scopeA, err := filters.Expr{}.Scope(boundSet{[]string{"reader", "public", "owner-of-a"}, "A"})
	if err != nil {
		t.Fatal(err)
	}
	timeout := 30.0
	es, err := NewPool(Options{Backend: BackendElasticsearch, URL: NewEndpoint(rec.URL), Timeout: &timeout})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(es.Close)
	mem, err := NewPool(Options{Backend: "memory"})
	if err != nil {
		t.Fatal(err)
	}
	stores := map[string]Store{}
	for name, p := range map[string]*Pool{"es": es, "memory": mem} {
		for _, h := range []struct{ entry, index string }{
			{"B", "index_b"},       // another entry, another index
			{"B", "index_a"},       // another entry sharing A's index
			{"index_a", "index_a"}, // an entry whose id is A's index name
			{"a", "index_a"},       // ids are compared exactly
		} {
			st, err := p.Store(h.entry, h.index)
			if err != nil {
				t.Fatal(err)
			}
			if st.EntryID() != h.entry || st.Index() != h.index {
				t.Fatalf("store %+v reports %q/%q", h, st.EntryID(), st.Index())
			}
			stores[name+" "+h.entry+"@"+h.index] = st
		}
	}
	stores["memory without an entry"] = Memory("", "index_a")
	for name, st := range stores {
		_, err1 := st.Search(ctx, "q", 5, scopeA)
		_, err2 := st.CountTenants(ctx, scopeA)
		_, err3 := st.ListDocuments(ctx, scopeA, 10, "")
		_, err4 := st.SymbolGlossaries(ctx, []string{"c1"}, scopeA, 0)
		_, err5 := st.SymbolGlossaries(ctx, nil, scopeA, 0)
		for i, err := range []error{err1, err2, err3, err4, err5} {
			if !errors.Is(err, filters.ErrWrongCollection) {
				t.Errorf("%s call %d: err = %v, want ErrWrongCollection", name, i, err)
			}
			var se *Error
			if errors.As(err, &se) {
				t.Errorf("%s call %d: a scope refusal must not look like a store error", name, i)
			}
		}
	}
	if got := rec.take(t); len(got) != 0 {
		t.Fatalf("%d requests sent with a scope made for another entry", len(got))
	}
	// The control: A's own Store reads under it.
	own, _ := mem.Store("A", "index_a")
	if _, err := own.Search(ctx, "q", 5, scopeA); err != nil {
		t.Errorf("own store search: %v", err)
	}
	if n, err := own.CountTenants(ctx, scopeA); err != nil || n != 0 {
		t.Errorf("own store count: %d %v", n, err)
	}
	// A Store needs an entry id.
	for _, p := range []*Pool{es, mem} {
		for _, id := range []string{"", " "} {
			if _, err := p.Store(id, "index_a"); err == nil {
				t.Errorf("entry id %q accepted", id)
			}
		}
	}
}
