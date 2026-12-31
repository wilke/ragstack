package tenancy_test

import (
	"errors"
	"reflect"
	"testing"

	"github.com/ragstack/ragstack/internal/tenantapi/authz"
	"github.com/ragstack/ragstack/internal/tenantapi/filters"
	"github.com/ragstack/ragstack/internal/tenantapi/tenancy"
)

// TestScopeOnly: narrowing keeps exactly the one tenant asked for when the
// scope holds it, never adds a tenant, never changes the bound collection,
// leaves the source scope as it was, and yields the unusable zero Scope
// when there is no overlap or the source is the zero Scope.
func TestScopeOnly(t *testing.T) {
	a := fixture(t, authz.Config{Auth: authz.AuthEnforced})
	src, err := tenancy.For(bob, decide(t, a, bob, "shared")) // bob, public, alice
	if err != nil {
		t.Fatal(err)
	}
	before := src.ReadableTenants()
	for _, tenant := range before {
		n, ok := src.Only(tenant)
		if !ok || !reflect.DeepEqual(n.ReadableTenants(), []string{tenant}) || n.CollectionID() != "shared" || n.IsZero() {
			t.Errorf("Only(%q) = %q in %q (%v)", tenant, n.ReadableTenants(), n.CollectionID(), ok)
		}
		sc, err := filters.Expr{}.Scope(n)
		if err != nil {
			t.Fatalf("Only(%q): %v", tenant, err)
		}
		if got, _ := sc.Tenants(); !reflect.DeepEqual(got, []string{tenant}) || sc.For("shared") != nil ||
			!errors.Is(sc.For("mine"), filters.ErrWrongCollection) {
			t.Errorf("Only(%q) scoped: %q", tenant, got)
		}
	}
	// No overlap: nothing to read. Names that are not in the scope, close
	// variants of ones that are, and the empty name.
	for _, tenant := range []string{"carol", "eve", "", " alice", "Alice", "alice ", "*", "public,carol"} {
		n, ok := src.Only(tenant)
		if ok || !n.IsZero() || n.ReadableTenants() != nil || n.CollectionID() != "" {
			t.Errorf("Only(%q) outside the scope = %q in %q (%v)", tenant, n.ReadableTenants(), n.CollectionID(), ok)
		}
		if _, err := (filters.Expr{}).Scope(n); !errors.Is(err, filters.ErrNoTenants) {
			t.Errorf("Only(%q) outside the scope is usable: %v", tenant, err)
		}
	}
	// The source is untouched.
	if !reflect.DeepEqual(src.ReadableTenants(), before) || src.CollectionID() != "shared" {
		t.Errorf("source scope changed: %q %q", src.ReadableTenants(), src.CollectionID())
	}
	// A narrowed scope narrows only to itself.
	n, _ := src.Only("alice")
	if again, ok := n.Only("bob"); ok || !again.IsZero() {
		t.Errorf("narrowed scope widened to %q", again.ReadableTenants())
	}
	// The zero Scope stays unusable.
	var zero tenancy.Scope
	for _, tenant := range []string{"", "public", "alice"} {
		n, ok := zero.Only(tenant)
		if ok || !n.IsZero() || n.CollectionID() != "" {
			t.Errorf("zero.Only(%q) = %q (%v)", tenant, n.ReadableTenants(), ok)
		}
		if _, err := (filters.Expr{}).Scope(n); !errors.Is(err, filters.ErrNoTenants) {
			t.Errorf("zero.Only(%q) is usable: %v", tenant, err)
		}
	}
}
