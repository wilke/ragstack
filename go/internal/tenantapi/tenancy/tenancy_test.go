package tenancy_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	"github.com/ragstack/ragstack/internal/tenantapi/aclstore"
	"github.com/ragstack/ragstack/internal/tenantapi/authz"
	"github.com/ragstack/ragstack/internal/tenantapi/filters"
	"github.com/ragstack/ragstack/internal/tenantapi/registry"
	"github.com/ragstack/ragstack/internal/tenantapi/tenancy"
	"github.com/ragstack/ragstack/internal/tenantapi/text"
	"github.com/ragstack/ragstack/internal/tenantapi/vector"
)

var ctx = context.Background()

type principal struct{ tenant, role string }

func (p principal) Subject() string  { return p.tenant }
func (p principal) Tenant() string   { return p.tenant }
func (p principal) Role() string     { return p.role }
func (p principal) Kind() string     { return "" }
func (p principal) Groups() []string { return nil }

func share(id, cid, gtype, gid, perm string) aclstore.Share {
	return aclstore.Share{ID: id, CollectionID: cid, GranteeType: gtype, GranteeID: gid,
		Permission: perm, GrantedBy: "t", GrantedAt: "2026-01-01T00:00:00+00:00"}
}

// fixture: mine/shared/pub owned by alice (shared -> bob, pub -> public),
// secret owned by carol, noowner without ACL rows but public, and the
// settings-derived shared surface "legacy" (backfill owner + public).
func fixture(t testing.TB, cfg authz.Config) *authz.Authorizer {
	t.Helper()
	ids := []string{"mine", "shared", "pub", "secret", "noowner"}
	rows := make([]string, len(ids))
	for i, id := range ids {
		rows[i] = fmt.Sprintf(`{"id":%q,"collection":"phys_%s","embedding_model_dim":8}`, id, id)
	}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	reg, err := registry.Open(ctx, registry.Config{Backend: registry.BackendJSON,
		CollectionsJSON: "[" + strings.Join(rows, ",") + "]", Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	acl := aclstore.NewMemory(aclstore.MemoryData{Shares: []aclstore.Share{
		share("1", "mine", "user", "alice", "owner"),
		share("2", "shared", "user", "alice", "owner"),
		share("3", "shared", "user", "bob", "read"),
		share("4", "pub", "user", "alice", "owner"),
		share("5", "pub", "group", "public", "read"),
		share("6", "secret", "user", "carol", "owner"),
		share("7", "noowner", "group", "public", "read"),
		share("8", "legacy", "user", "system:backfill", "owner"),
		share("9", "legacy", "group", "public", "read"),
	}})
	cfg.Logger = quiet
	cfg.Derived = &authz.Derived{Collection: "legacy"}
	a, err := authz.New(cfg, acl, reg)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func decide(t testing.TB, a *authz.Authorizer, p principal, id string) authz.Decision {
	t.Helper()
	d, err := a.ResolveAccess(ctx, p, id)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

var (
	alice = principal{"alice", "user"}
	bob   = principal{"bob", "user"}
	eve   = principal{"eve", "user"}
	root  = principal{"root", "admin"}
	pub   = principal{"public", "user"}
)

// TestSharedScopeRule pins the rule in the package doc.
func TestSharedScopeRule(t *testing.T) {
	a := fixture(t, authz.Config{Auth: authz.AuthEnforced})
	cases := []struct {
		p    principal
		id   string
		want []string
	}{
		{alice, "mine", []string{"alice", "public"}},          // the owner: nothing to add
		{bob, "shared", []string{"bob", "public", "alice"}},   // direct share: the owner's tenant
		{eve, "pub", []string{"eve", "public", "alice"}},      // public grant: the owner's tenant
		{root, "secret", []string{"root", "public", "carol"}}, // admin bypass: the owner's tenant
		{eve, "noowner", []string{"eve", "public"}},           // no owner row: nothing to add
		{eve, "legacy", []string{"eve", "public"}},            // shared surface: never widened
		{root, "legacy", []string{"root", "public"}},          // not even for an admin
		{pub, "pub", []string{"public", "alice"}},             // the caller named "public"
		{principal{"system:backfill", "user"}, "legacy", []string{"system:backfill", "public"}},
	}
	for _, c := range cases {
		d := decide(t, a, c.p, c.id)
		s, err := tenancy.For(c.p, d)
		if err != nil || !reflect.DeepEqual(s.ReadableTenants(), c.want) || s.CollectionID() != c.id {
			t.Errorf("For(%s, %s) = %q (%v), want %q", c.p.tenant, c.id, s.ReadableTenants(), err, c.want)
		}
		// Own never widens.
		own, err := tenancy.Own(c.p, d)
		wantOwn := []string{c.p.tenant, "public"}
		if c.p.tenant == "public" {
			wantOwn = []string{"public"}
		}
		if err != nil || !reflect.DeepEqual(own.ReadableTenants(), wantOwn) {
			t.Errorf("Own(%s, %s) = %q (%v), want %q", c.p.tenant, c.id, own.ReadableTenants(), err, wantOwn)
		}
	}
	// Auth unconfigured: never widened (scope.py:64).
	open := fixture(t, authz.Config{Auth: authz.AuthOpen})
	d := decide(t, open, eve, "secret")
	if s, err := tenancy.For(eve, d); err != nil || !reflect.DeepEqual(s.ReadableTenants(), []string{"eve", "public"}) {
		t.Errorf("open mode: %q %v", s.ReadableTenants(), err)
	}
}

// TestOneScopePerCollection: a multi-collection read never merges tenants.
func TestOneScopePerCollection(t *testing.T) {
	a := fixture(t, authz.Config{Auth: authz.AuthEnforced})
	ds, err := a.ResolveReadEach(ctx, root, []string{"mine", "secret", "legacy"})
	if err != nil {
		t.Fatal(err)
	}
	scopes, err := tenancy.ForEach(root, ds)
	if err != nil {
		t.Fatal(err)
	}
	want := [][]string{{"root", "public", "alice"}, {"root", "public", "carol"}, {"root", "public"}}
	for i, s := range scopes {
		if !reflect.DeepEqual(s.ReadableTenants(), want[i]) || s.CollectionID() != ds[i].ID() {
			t.Errorf("leg %d (%s): %q, want %q", i, ds[i].ID(), s.ReadableTenants(), want[i])
		}
	}
	// One denied decision fails the whole batch; nothing partial comes back.
	denied := decide(t, a, eve, "secret")
	ok := decide(t, a, eve, "pub")
	if out, err := tenancy.ForEach(eve, []authz.Decision{ok, denied}); !errors.Is(err, tenancy.ErrDenied) || out != nil {
		t.Errorf("ForEach with a denied decision: %v %v", out, err)
	}
}

// TestZeroScopeIsRefusedByFilters: the zero Scope yields no tenants, and
// filters.Expr.Scope refuses it, so no store query can be built from it.
func TestZeroScopeIsRefusedByFilters(t *testing.T) {
	var zero tenancy.Scope
	if zero.ReadableTenants() != nil || !zero.IsZero() || zero.CollectionID() != "" {
		t.Fatalf("zero scope: %q", zero.ReadableTenants())
	}
	exprs := []filters.Expr{{}}
	if e, err := filters.FromMap(map[string]any{"year": 2020, "tenant_id": "alice"}); err == nil {
		exprs = append(exprs, e, e.WithExcludeBoilerplate())
	} else {
		t.Fatal(err)
	}
	for _, e := range exprs {
		if s, err := e.Scope(zero); !errors.Is(err, filters.ErrNoTenants) {
			t.Errorf("filters accepted the zero scope: %v %v", s, err)
		}
		if _, err := e.Scope(&zero); !errors.Is(err, filters.ErrNoTenants) {
			t.Errorf("filters accepted a pointer to the zero scope: %v", err)
		}
	}
	// A real scope is accepted, and the caller's tenant_id cannot widen it.
	a := fixture(t, authz.Config{Auth: authz.AuthEnforced})
	s, err := tenancy.For(bob, decide(t, a, bob, "shared"))
	if err != nil {
		t.Fatal(err)
	}
	scoped, err := exprs[1].Scope(s)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := scoped.Tenants(); err != nil || !reflect.DeepEqual(got, []string{"bob", "public", "alice"}) {
		t.Errorf("scoped tenants %q %v", got, err)
	}
	// The returned slice is a copy: mutating it changes nothing.
	got := s.ReadableTenants()
	got[0] = "carol"
	if s.ReadableTenants()[0] != "bob" {
		t.Error("ReadableTenants exposes the scope's own slice")
	}
}

// TestNoScopeForNone: no exported function returns a scope for a decision
// that does not allow read; the property holds for every caller x target of
// the fixture, for the zero Decision, and for a decision made for another
// principal.
func TestNoScopeForNone(t *testing.T) {
	isZero := func(s tenancy.Scope) bool { return s.IsZero() && s.ReadableTenants() == nil && s.CollectionID() == "" }
	callers := []principal{alice, bob, eve, root, pub, {"carol", "user"}, {"ALICE", "user"}, {"alice ", "user"}}
	targets := []string{"mine", "shared", "pub", "secret", "noowner", "legacy", "nope", "default", "", "MINE"}
	denied, allowed := 0, 0
	for _, cfg := range []authz.Config{
		{Auth: authz.AuthEnforced},
		{Auth: authz.AuthOpen},
		{Auth: authz.AuthEnforced, TenantCollections: map[string][]string{"alice": {"pub"}, "root": {}, "bob": {"default"}}},
	} {
		a := fixture(t, cfg)
		for _, p := range callers {
			for _, id := range targets {
				d := decide(t, a, p, id)
				s1, err1 := tenancy.For(p, d)
				s2, err2 := tenancy.Own(p, d)
				s3, err3 := tenancy.ForEach(p, []authz.Decision{d})
				if !d.Allows(authz.Read) {
					denied++
					if !errors.Is(err1, tenancy.ErrDenied) || !errors.Is(err2, tenancy.ErrDenied) ||
						!errors.Is(err3, tenancy.ErrDenied) || !isZero(s1) || !isZero(s2) || s3 != nil {
						t.Fatalf("%s on %q is denied but a scope came back: %v %v %v", p.tenant, id, s1, s2, s3)
					}
					continue
				}
				allowed++
				if err1 != nil || err2 != nil || err3 != nil || s1.IsZero() || s2.IsZero() {
					t.Fatalf("%s on %q is allowed but no scope: %v %v %v", p.tenant, id, err1, err2, err3)
				}
				// The caller's own tenant always leads; "public" is always there.
				ts := s1.ReadableTenants()
				if ts[0] != p.tenant && p.tenant != "public" {
					t.Fatalf("%s on %q: scope %q does not start with the caller", p.tenant, id, ts)
				}
				// A decision made for p gives NO scope to anyone else.
				for _, other := range callers {
					if other == p {
						continue
					}
					if s, err := tenancy.For(other, d); !errors.Is(err, tenancy.ErrPrincipal) || !isZero(s) {
						t.Fatalf("%s used %s's decision on %q: %v %v", other.tenant, p.tenant, id, s, err)
					}
					if s, err := tenancy.Own(other, d); !errors.Is(err, tenancy.ErrPrincipal) || !isZero(s) {
						t.Fatalf("%s used %s's decision on %q (Own): %v %v", other.tenant, p.tenant, id, s, err)
					}
				}
			}
		}
	}
	if denied < 50 || allowed < 50 {
		t.Fatalf("weak property run: %d denied, %d allowed", denied, allowed)
	}
	var zero authz.Decision
	for _, p := range []authz.Principal{alice, root, nil} {
		if s, err := tenancy.For(p, zero); !errors.Is(err, tenancy.ErrDenied) || !isZero(s) {
			t.Errorf("zero decision: %v %v", s, err)
		}
		if s, err := tenancy.Own(p, zero); !errors.Is(err, tenancy.ErrDenied) || !isZero(s) {
			t.Errorf("zero decision (Own): %v %v", s, err)
		}
	}
	a := fixture(t, authz.Config{Auth: authz.AuthEnforced})
	if s, err := tenancy.For(nil, decide(t, a, alice, "mine")); !errors.Is(err, tenancy.ErrPrincipal) || !isZero(s) {
		t.Errorf("nil principal: %v %v", s, err)
	}
}

// TestScopeHasNoOtherConstructor documents, by compilation, that Scope has
// no exported field: this composite literal is the only one that compiles.
func TestScopeHasNoOtherConstructor(t *testing.T) {
	typ := reflect.TypeOf(tenancy.Scope{})
	for i := 0; i < typ.NumField(); i++ {
		if typ.Field(i).IsExported() {
			t.Errorf("tenancy.Scope.%s is exported: a handler could fill it from a request", typ.Field(i).Name)
		}
	}
	dt := reflect.TypeOf(authz.Decision{})
	for i := 0; i < dt.NumField(); i++ {
		if dt.Field(i).IsExported() {
			t.Errorf("authz.Decision.%s is exported: a decision could be forged", dt.Field(i).Name)
		}
	}
}

// A scope is bound to the collection of its decision, end to end: the
// filters.Scoped made from the scope of collection A is accepted by A's
// store handles and refused by B's, in both store clients, although the
// caller may read both collections (with a different tenant set each).
func TestScopeOfOneCollectionIsRefusedByAnotherCollectionsStores(t *testing.T) {
	a := fixture(t, authz.Config{Auth: authz.AuthEnforced})
	dShared, dLegacy := decide(t, a, bob, "shared"), decide(t, a, bob, "legacy")
	sShared, err := tenancy.For(bob, dShared)
	if err != nil {
		t.Fatal(err)
	}
	sLegacy, err := tenancy.For(bob, dLegacy)
	if err != nil {
		t.Fatal(err)
	}
	// The premise: A's scope is wider than B's (it holds A's owner).
	if !reflect.DeepEqual(sShared.ReadableTenants(), []string{"bob", "public", "alice"}) ||
		!reflect.DeepEqual(sLegacy.ReadableTenants(), []string{"bob", "public"}) {
		t.Fatalf("premise: %q / %q", sShared.ReadableTenants(), sLegacy.ReadableTenants())
	}
	var readable filters.Readable = sShared // tenancy.Scope is a filters.Readable
	scopedShared, err := filters.Expr{}.Scope(readable)
	if err != nil {
		t.Fatal(err)
	}
	if id, err := scopedShared.CollectionID(); err != nil || id != "shared" {
		t.Fatalf("the Scoped is bound to %q (%v), want shared", id, err)
	}
	scopedLegacy, err := filters.Expr{}.Scope(sLegacy)
	if err != nil {
		t.Fatal(err)
	}
	textPool, err := text.NewPool(text.Options{Backend: "memory"})
	if err != nil {
		t.Fatal(err)
	}
	type handles struct {
		vec vector.Collection
		txt text.Store
	}
	open := func(d authz.Decision) handles {
		c, ok := d.Collection()
		if !ok {
			t.Fatal("no collection")
		}
		vec, err := vector.Empty{}.Collection(c.ID, c.Physical)
		if err != nil {
			t.Fatal(err)
		}
		txt, err := textPool.Store(c.ID, c.TextIndex)
		if err != nil {
			t.Fatal(err)
		}
		return handles{vec, txt}
	}
	hShared, hLegacy := open(dShared), open(dLegacy)
	q := vector.Query{Vector: []float64{1}, TopK: 1}
	use := func(h handles, s filters.Scoped) []error {
		_, e1 := h.vec.Search(ctx, s, q)
		_, e2 := h.vec.GetChunks(ctx, s, []string{"c"})
		_, e3 := h.vec.CountTenants(ctx, s)
		_, e4 := h.txt.Search(ctx, "q", 1, s)
		_, e5 := h.txt.CountTenants(ctx, s)
		_, e6 := h.txt.ListDocuments(ctx, s, 10, "")
		_, e7 := h.txt.SymbolGlossaries(ctx, []string{"c"}, s, 0)
		return []error{e1, e2, e3, e4, e5, e6, e7}
	}
	for i, err := range use(hShared, scopedShared) {
		if err != nil {
			t.Errorf("own collection, call %d: %v", i, err)
		}
	}
	for i, err := range use(hLegacy, scopedLegacy) {
		if err != nil {
			t.Errorf("own collection (legacy), call %d: %v", i, err)
		}
	}
	for name, errs := range map[string][]error{
		"scope of shared on legacy's stores": use(hLegacy, scopedShared),
		"scope of legacy on shared's stores": use(hShared, scopedLegacy),
	} {
		for i, err := range errs {
			if !errors.Is(err, filters.ErrWrongCollection) {
				t.Errorf("%s, call %d: err = %v, want ErrWrongCollection", name, i, err)
			}
		}
	}
	// Own (the unwidened scope) is bound the same way.
	own, err := tenancy.Own(bob, dShared)
	if err != nil {
		t.Fatal(err)
	}
	scopedOwn, _ := filters.Expr{}.Scope(own)
	if scopedOwn.For("shared") != nil || !errors.Is(scopedOwn.For("legacy"), filters.ErrWrongCollection) {
		t.Error("Own's scope is not bound to its collection")
	}
}
