package vector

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

// A Scoped made for entry A is refused by the handle of entry B, on every
// point read and on both backends, before anything is sent; also when A and
// B share the physical collection, and also when B's id equals A's physical
// name. The handle of A accepts it.
func TestScopeForAnotherEntryIsRefused(t *testing.T) {
	rec := newRecorder(t, "default")
	p := newTestPool(t, Config{URL: rec.srv.URL})
	ctx := context.Background()
	scopeA, err := filters.Expr{}.Scope(boundSet{[]string{"reader", "public", "owner-of-A"}, "A"})
	if err != nil {
		t.Fatal(err)
	}
	handles := map[string]Collection{}
	for name, be := range map[string]Backend{"qdrant": p, "empty": Empty{}} {
		for _, h := range []struct{ entry, physical string }{
			{"B", "phys_b"},      // another entry, another collection
			{"B", "phys_a"},      // another entry sharing A's physical collection
			{"phys_a", "phys_a"}, // an entry whose id is A's physical name
			{"a", "phys_a"},      // ids are compared exactly
		} {
			c, err := be.Collection(h.entry, h.physical)
			if err != nil {
				t.Fatal(err)
			}
			if c.EntryID() != h.entry || c.Name() != h.physical {
				t.Fatalf("handle %+v reports %q/%q", h, c.EntryID(), c.Name())
			}
			handles[name+" "+h.entry+"@"+h.physical] = c
		}
	}
	for name, c := range handles {
		_, err1 := c.Search(ctx, scopeA, Query{Vector: []float64{1}, TopK: 1})
		_, err2 := c.GetChunks(ctx, scopeA, []string{"c1"})
		_, err3 := c.CountTenants(ctx, scopeA)
		for i, err := range []error{err1, err2, err3} {
			if !errors.Is(err, filters.ErrWrongCollection) {
				t.Errorf("%s call %d: err = %v, want ErrWrongCollection", name, i, err)
			}
			var se *Error
			if errors.As(err, &se) {
				t.Errorf("%s call %d: a scope refusal must not look like a store error", name, i)
			}
		}
	}
	if n := len(rec.take()); n != 0 {
		t.Fatalf("%d requests sent with a scope made for another entry", n)
	}
	// The control: A's own handle reads under it.
	own, _ := Empty{}.Collection("A", "phys_a")
	if _, err := own.CountTenants(ctx, scopeA); err != nil {
		t.Errorf("own handle: %v", err)
	}
	if _, err := own.Search(ctx, scopeA, Query{Vector: []float64{1}, TopK: 1}); err != nil {
		t.Errorf("own handle search: %v", err)
	}
	// A handle needs an entry id.
	for _, be := range []Backend{p, Empty{}} {
		for _, id := range []string{"", " "} {
			if _, err := be.Collection(id, "phys_a"); !errors.Is(err, ErrInvalidArgument) {
				t.Errorf("entry id %q accepted: %v", id, err)
			}
		}
	}
}
