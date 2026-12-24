package authz_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/aclstore"
	"github.com/ragstack/ragstack/internal/tenantapi/authn"
	"github.com/ragstack/ragstack/internal/tenantapi/authz"
	"github.com/ragstack/ragstack/internal/tenantapi/registry"
)

var ctx = context.Background()

func str(s string) *string { return &s }

// TestNotFoundIsIndistinguishable: a missing id, an id outside the
// allowlist and an unreadable collection give the same decision surface,
// the same error value (up to the id the caller itself sent) and the same
// ACL reads.
func TestNotFoundIsIndistinguishable(t *testing.T) {
	reg, mem := small(t)
	spy := &spyACL{inner: mem}
	a := mustNew(t, authz.Config{AuthConfigured: true,
		TenantCollections: map[string][]string{"bob": {"shared", "pub"}}}, spy, reg)

	type obs struct {
		via                authz.Via
		reason             string
		access             authz.Access
		read, write, owner bool
		open, widen        bool
		hasCol, hasOwner   bool
		status             [3]int
		detail             [3]string
		calls              []string
	}
	observe := func(p principal, id string) obs {
		spy.take()
		d, err := a.ResolveAccess(ctx, p, id)
		if err != nil {
			t.Fatal(err)
		}
		o := obs{via: d.Via(), reason: d.Reason(), access: d.Access(), read: d.Allows(authz.Read),
			write: d.Allows(authz.Write), owner: d.Allows(authz.Owner), open: d.Open(),
			widen: d.WideningEligible(), calls: spy.take()}
		_, o.hasCol = d.Collection()
		_, o.hasOwner = d.Owner()
		for i, act := range []authz.Action{authz.Read, authz.Write, authz.Owner} {
			err := authz.Enforce(d, act)
			var e *authz.Error
			if !errors.As(err, &e) || !errors.Is(err, authz.ErrNotFound) {
				t.Fatalf("%v %q %s: %v", p, id, act, err)
			}
			o.status[i] = e.Status
			// The detail names only the id the caller sent; replace it.
			want := "unknown collection " + authz.PyRepr(id) + "; see GET /v1/collections"
			if e.Detail != want {
				t.Fatalf("detail %q, want %q", e.Detail, want)
			}
			o.detail[i] = "unknown collection <id>; see GET /v1/collections"
		}
		return o
	}
	base := observe(eve, "secret") // exists, unreadable
	cases := []struct {
		name string
		p    principal
		id   string
	}{
		{"missing", eve, "nope"},
		{"ghost ACL rows", eve, "ghost"},
		{"pointer name", eve, "default"},
		{"empty id", eve, ""},
		{"private of another", eve, "mine"},
		{"outside the allowlist, readable otherwise", bob, "secret"},
		{"outside the allowlist, missing", bob, "nope"},
		{"owner of a ghost", bob, "ghost"},
	}
	for _, c := range cases {
		got := observe(c.p, c.id)
		// The subject differs between eve and bob; the call SHAPE must not.
		norm := func(calls []string) []string {
			out := append([]string(nil), calls...)
			for i := range out {
				if len(out[i]) > 17 && out[i][:17] == "GrantsForSubject(" {
					out[i] = "GrantsForSubject(subject)"
				}
			}
			return out
		}
		got.calls, base.calls = norm(got.calls), norm(base.calls)
		if !reflect.DeepEqual(got, base) {
			t.Errorf("%s: %+v\n differs from an unreadable collection: %+v", c.name, got, base)
		}
	}
	if want := []string{"OwnerOf(id)", "GrantsForSubject(subject)"}; !reflect.DeepEqual(base.calls, want) {
		t.Errorf("ACL reads %v, want %v", base.calls, want)
	}
	// ResolveRead: the same error for all of them.
	for _, c := range cases {
		_, err := a.ResolveRead(ctx, c.p, str(c.id))
		if c.id == "default" {
			continue // the pointer name is a different request: the caller's own default
		}
		var e *authz.Error
		if !errors.As(err, &e) || e.Status != 404 ||
			e.Detail != "unknown collection "+authz.PyRepr(c.id)+"; see GET /v1/collections" {
			t.Errorf("%s: ResolveRead: %v", c.name, err)
		}
	}
}

func TestEnforceTable(t *testing.T) {
	reg, mem := small(t)
	for _, open := range []bool{false, true} {
		a := mustNew(t, authz.Config{AuthConfigured: !open}, mem, reg)
		cases := []struct {
			p      principal
			id     string
			via    authz.Via
			access authz.Access
			status [3]int // read, write, owner
		}{
			{alice, "mine", authz.ViaOwner, authz.AccessOwner, [3]int{200, 200, 200}},
			{root, "secret", authz.ViaAdmin, authz.AccessAdmin, [3]int{200, 200, 200}},
			{bob, "shared", authz.ViaGrant, authz.AccessSharedRead, [3]int{200, 403, 403}},
			{eve, "pub", authz.ViaPublic, authz.AccessPublic, [3]int{200, 403, 403}},
			{eve, "secret", authz.ViaNone, authz.AccessNone, [3]int{404, 404, 404}},
			{eve, "nope", authz.ViaNone, authz.AccessNone, [3]int{404, 404, 404}},
		}
		for _, c := range cases {
			d, err := a.ResolveAccess(ctx, c.p, c.id)
			if err != nil {
				t.Fatal(err)
			}
			if d.Via() != c.via || d.Access() != c.access {
				t.Errorf("open=%v %v %q: via %q access %v", open, c.p, c.id, d.Via(), d.Access())
			}
			want := c.status
			if open && c.id != "nope" {
				// access.py:138-140, 154-157: read and write are open; an
				// owner denial is the honest 403.
				want[0], want[1] = 200, 200
				if want[2] == 404 {
					want[2] = 403
				}
			}
			for i, act := range []authz.Action{authz.Read, authz.Write, authz.Owner} {
				got, detail := statusOf(authz.Enforce(d, act))
				if got != want[i] {
					t.Errorf("open=%v %v %q %s: %d %q, want %d", open, c.p, c.id, act, got, detail, want[i])
				}
				if got == 403 && detail != "you do not have "+string(act)+" access to collection '"+c.id+"'" {
					t.Errorf("403 detail %q", detail)
				}
			}
		}
	}
}

func TestEnforceRefusesTheZeroDecisionAndUnknownActions(t *testing.T) {
	for _, act := range []authz.Action{authz.Read, authz.Write, authz.Owner} {
		err := authz.Enforce(authz.Decision{}, act)
		if s, _ := statusOf(err); s != 500 || !errors.Is(err, authz.ErrInvalid) {
			t.Errorf("zero decision, %s: %v", act, err)
		}
	}
	allowsNothing(t, "zero", authz.Decision{})
	reg, mem := small(t)
	d, _ := mustNew(t, authz.Config{AuthConfigured: true}, mem, reg).ResolveAccess(ctx, alice, "mine")
	for _, act := range []authz.Action{"", "READ", "delete", "admin"} {
		if err := authz.Enforce(d, act); !errors.Is(err, authz.ErrInvalid) {
			t.Errorf("action %q on an owner decision: %v", act, err)
		}
		if d.Allows(act) {
			t.Errorf("Allows(%q) is true", act)
		}
	}
}

func TestPrincipalIsValidated(t *testing.T) {
	reg, mem := small(t)
	a := mustNew(t, authz.Config{AuthConfigured: true}, mem, reg)
	bad := []authz.Principal{nil, principal{"", "admin", ""}, principal{"  ", "user", ""},
		split{"alice", "bob"}, authz.FromAuthn(authn.Principal{})}
	for _, p := range bad {
		if d, err := a.ResolveAccess(ctx, p, "pub"); !errors.Is(err, authz.ErrInvalid) || d.Allows(authz.Read) {
			t.Errorf("ResolveAccess(%v): %v", p, err)
		}
		if _, err := a.ResolveRead(ctx, p, nil); !errors.Is(err, authz.ErrInvalid) {
			t.Errorf("ResolveRead(%v): %v", p, err)
		}
		if _, err := a.ResolveReadMany(ctx, p, []string{"pub"}); !errors.Is(err, authz.ErrInvalid) {
			t.Errorf("ResolveReadMany(%v): %v", p, err)
		}
		if l, err := a.Visible(ctx, p); !errors.Is(err, authz.ErrInvalid) || len(l.Decisions) != 0 {
			t.Errorf("Visible(%v): %v", p, err)
		}
		if _, err := a.FilterReadable(ctx, p, []authz.Collection{{ID: "pub"}}); !errors.Is(err, authz.ErrInvalid) {
			t.Errorf("FilterReadable(%v): %v", p, err)
		}
	}
}

type split struct{ subject, tenant string }

func (s split) Subject() string  { return s.subject }
func (s split) Tenant() string   { return s.tenant }
func (s split) Role() string     { return "user" }
func (s split) Kind() string     { return "" }
func (s split) Groups() []string { return nil }

// TestFromAuthn: the ACL subject is authn.Principal.Tenant, never its bare
// Subject field (access.py:109).
func TestFromAuthn(t *testing.T) {
	reg, mem := small(t)
	a := mustNew(t, authz.Config{AuthConfigured: true}, mem, reg)
	p := authz.FromAuthn(authn.Principal{Tenant: "alice", Role: "user", Issuer: "bvbrc", Subject: "carol"})
	if p.Subject() != "alice" || p.Tenant() != "alice" || p.Role() != "user" || p.Groups() != nil {
		t.Fatalf("adapter: %+v", p)
	}
	if d, err := a.ResolveAccess(ctx, p, "mine"); err != nil || d.Via() != authz.ViaOwner {
		t.Errorf("alice on mine: %v %v", d.Via(), err)
	}
	if d, err := a.ResolveAccess(ctx, p, "secret"); err != nil || d.Allows(authz.Read) {
		t.Errorf("the bare subject 'carol' granted access to carol's collection: %v", err)
	}
}

// groupClaimer says it is in every group. It must gain nothing.
type groupClaimer struct{ principal }

func (groupClaimer) Groups() []string { return []string{"g1", "public", "alice", "admin"} }
func (groupClaimer) Kind() string     { return "admin" }

func TestClaimedGroupsAndKindGrantNothing(t *testing.T) {
	reg := jsonRegistry(t, "team")
	mem := aclstore.NewMemory(aclstore.MemoryData{
		Shares: []aclstore.Share{share("1", "team", "user", "alice", "owner"), share("2", "team", "group", "g1", "read")},
		Groups: []aclstore.Group{{ID: "g1", Name: "team", OwnerSubject: "alice"}},
		Members: []aclstore.Member{{ID: "m1", GroupID: "g1", Subject: "bob"},
			{ID: "m2", GroupID: "g1", Subject: "gone", RemovedAt: "2026-01-02T00:00:00+00:00"}},
	})
	a := mustNew(t, authz.Config{AuthConfigured: true}, mem, reg)
	if d, _ := a.ResolveAccess(ctx, bob, "team"); d.Via() != authz.ViaGrant {
		t.Errorf("a real member: via %q", d.Via())
	}
	for _, p := range []authz.Principal{groupClaimer{eve}, groupClaimer{principal{"gone", "user", ""}},
		principal{"g1", "user", ""}} {
		d, err := a.ResolveAccess(ctx, p, "team")
		if err != nil {
			t.Fatal(err)
		}
		allowsNothing(t, p.Subject(), d)
	}
}

func TestDefaultCollection(t *testing.T) {
	reg, mem := small(t) // listing order: mine, shared, pub, secret
	cases := []struct {
		name       string
		cfg        authz.Config
		p          principal
		want       string
		wantStatus int
	}{
		{"pointer visible", authz.Config{AuthConfigured: true, DefaultCollectionID: "pub"}, eve, "pub", 200},
		{"pointer not visible: first visible", authz.Config{AuthConfigured: true, DefaultCollectionID: "secret"}, bob, "shared", 200},
		{"no pointer: first visible", authz.Config{AuthConfigured: true}, alice, "mine", 200},
		{"pointer names nothing", authz.Config{AuthConfigured: true, DefaultCollectionID: "deleted"}, eve, "pub", 200},
		{"allowlist hides the pointer", authz.Config{AuthConfigured: true, DefaultCollectionID: "pub",
			TenantCollections: map[string][]string{"bob": {"shared"}}}, bob, "shared", 200},
		{"allowlist names the pointer", authz.Config{AuthConfigured: true, DefaultCollectionID: "pub",
			TenantCollections: map[string][]string{"bob": {"default"}}}, bob, "pub", 200},
		{"confined to nothing", authz.Config{AuthConfigured: true,
			TenantCollections: map[string][]string{"alice": {}}}, alice, "", 404},
		{"nothing readable", authz.Config{AuthConfigured: true,
			TenantCollections: map[string][]string{"eve": {"secret", "mine"}}}, eve, "", 404},
		{"admin sees the pointer", authz.Config{AuthConfigured: true, DefaultCollectionID: "secret"}, root, "secret", 200},
		{"derived surface is the pointer", authz.Config{AuthConfigured: false,
			Derived: &authz.Derived{Collection: "legacy"}}, eve, "legacy", 200},
	}
	for _, c := range cases {
		a := mustNew(t, c.cfg, mem, reg)
		for _, target := range []*string{nil, str("default")} {
			d, err := a.ResolveRead(ctx, c.p, target)
			status, detail := statusOf(err)
			if status != c.wantStatus || d.ID() != c.want {
				t.Errorf("%s: %d %q id %q, want %d id %q", c.name, status, detail, d.ID(), c.wantStatus, c.want)
			}
			if status == 404 && detail != authz.DetailNoAccessible {
				t.Errorf("%s: a default-path 404 must name no id: %q", c.name, detail)
			}
		}
		l, err := a.Visible(ctx, c.p)
		if err != nil || l.Default != c.want {
			t.Errorf("%s: listing default %q err %v", c.name, l.Default, err)
		}
	}
}

func TestResolveReadEach(t *testing.T) {
	reg, mem := small(t)
	a := mustNew(t, authz.Config{AuthConfigured: true, DefaultCollectionID: "pub"}, mem, reg)
	ds, err := a.ResolveReadEach(ctx, bob, []string{"shared", "pub"})
	if err != nil || len(ds) != 2 || ds[0].ID() != "shared" || ds[1].ID() != "pub" {
		t.Fatalf("two readable: %v %v", ds, err)
	}
	for _, c := range []struct {
		ids    []string
		status int
		detail string
	}{
		{[]string{"shared", "secret"}, 404, "unknown collection 'secret'; see GET /v1/collections"},
		{[]string{"nope", "secret"}, 404, "unknown collection 'nope'; see GET /v1/collections"},
		{[]string{"default", "pub"}, 422, authz.DetailDuplicate},
		{[]string{"pub", "pub"}, 422, authz.DetailDuplicate},
		// A refusal wins over the duplicate check (query.py:1058-1066).
		{[]string{"pub", "pub", "secret"}, 404, "unknown collection 'secret'; see GET /v1/collections"},
	} {
		ds, err := a.ResolveReadEach(ctx, bob, c.ids)
		if s, d := statusOf(err); s != c.status || d != c.detail || ds != nil {
			t.Errorf("%q: %d %q", c.ids, s, d)
		}
	}
}

func TestFilterReadableReadsOnlyIDs(t *testing.T) {
	reg, mem := small(t)
	a := mustNew(t, authz.Config{AuthConfigured: true}, mem, reg)
	// A forged entry claiming to be the shared surface, a ghost and an
	// unknown id: only real, readable collections come back, with the
	// registry's own facts.
	in := []authz.Collection{{ID: "secret", SharedSurface: true}, {ID: "ghost"}, {ID: "pub", SharedSurface: true},
		{ID: "nope"}, {ID: "shared"}, {ID: "pub"}}
	ds, err := a.FilterReadable(ctx, bob, in)
	if err != nil || len(ds) != 2 || ds[0].ID() != "pub" || ds[1].ID() != "shared" {
		t.Fatalf("got %v, %v", ds, err)
	}
	if c, _ := ds[0].Collection(); c.SharedSurface || c.Physical != "phys_pub" {
		t.Errorf("the caller's struct was believed: %+v", c)
	}
}

func TestNewRefusesBadConfig(t *testing.T) {
	reg, mem := small(t)
	for _, cfg := range []authz.Config{{DefaultCollectionID: "default"}, {DefaultCollectionID: " default "},
		{Derived: &authz.Derived{}}} {
		if _, err := authz.New(cfg, mem, reg); err == nil {
			t.Errorf("config %+v accepted", cfg)
		}
	}
	if _, err := authz.New(authz.Config{}, nil, reg); err == nil {
		t.Error("nil ACL accepted")
	}
	if _, err := authz.New(authz.Config{}, mem, nil); err == nil {
		t.Error("nil registry accepted")
	}
}

func TestView(t *testing.T) {
	e := func(id, phys, tix string) registry.Entry {
		return registry.Entry{ID: id, Collection: phys, TextIndex: tix}
	}
	d := &authz.Derived{Collection: "legacy"}

	v, err := authz.BuildViewForTest([]registry.Entry{e("a", "pa", ""), e("b", "pb", "tb")}, d, "")
	if err != nil || len(v.Collections) != 3 || v.Collections[0].ID != "legacy" || !v.Collections[0].SharedSurface ||
		v.DefaultID != "legacy" || !v.Collections[0].Pointer || v.Collections[1].SharedSurface {
		t.Fatalf("derived first: %+v %v", v, err)
	}
	// A row that claims BOTH legs replaces the derived entry and is the pointer.
	v, err = authz.BuildViewForTest([]registry.Entry{e("a", "pa", ""), e("claim", "legacy", "")}, d, "")
	if err != nil || len(v.Collections) != 2 || v.DefaultID != "claim" || v.Collections[1].SharedSurface {
		t.Fatalf("claimed: %+v %v", v, err)
	}
	// One leg only, or the derived id over other stores: unusable registry.
	for _, rows := range [][]registry.Entry{
		{e("half", "legacy", "other")}, {e("half", "other", "legacy")},
		{e("x", "legacy", "tx"), e("y", "py", "legacy")}, {e("legacy", "elsewhere", "")},
	} {
		if _, err := authz.BuildViewForTest(rows, d, ""); err == nil {
			t.Errorf("rows %+v accepted", rows)
		}
	}
	// DEFAULT_COLLECTION_ID wins; no derived entry and no setting: no pointer.
	v, _ = authz.BuildViewForTest([]registry.Entry{e("a", "pa", "")}, d, " a ")
	if v.DefaultID != "a" || !v.Collections[1].Pointer || v.Collections[0].Pointer {
		t.Errorf("configured default: %+v", v)
	}
	v, _ = authz.BuildViewForTest([]registry.Entry{e("a", "pa", "")}, nil, "")
	if v.DefaultID != "" || v.Collections[0].Pointer {
		t.Errorf("no pointer: %+v", v)
	}
	// Co-residency (scope.py:33-37): same Qdrant collection OR same ES index.
	v, err = authz.BuildViewForTest([]registry.Entry{e("a", "p", "ta"), e("b", "p", "tb"), e("c", "pc", "t"),
		e("d", "pd", "t"), e("solo", "ps", "")}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"a": true, "b": true, "c": true, "d": true, "solo": false}
	if !reflect.DeepEqual(v.CoResident, want) {
		t.Errorf("co-resident %v, want %v", v.CoResident, want)
	}
	// The pointer name is never an entry; a duplicate id is refused.
	v, _ = authz.BuildViewForTest([]registry.Entry{e("default", "pd", ""), e("a", "pa", "")}, nil, "")
	if len(v.Collections) != 1 {
		t.Errorf("the pointer name became an entry: %+v", v)
	}
	if _, err := authz.BuildViewForTest([]registry.Entry{e("a", "p1", ""), e("a", "p2", "")}, nil, ""); err == nil {
		t.Error("duplicate id accepted")
	}
}

func TestConfigFromSettings(t *testing.T) {
	for _, c := range []struct {
		keys []string
		idp  string
		want bool
	}{
		{nil, "", false}, {nil, "none", false}, {nil, " None ", false},
		{[]string{"k"}, "none", true}, {nil, "bvbrc", true}, {nil, "oidc", true},
	} {
		st := &settings.Settings{APIKeys: settings.NewHidden(c.keys), IdentityProvider: c.idp,
			TenantCollections: map[string][]string{"a": {"b"}}, DefaultCollectionID: "x"}
		cfg := authz.ConfigFromSettings(st)
		if cfg.AuthConfigured != c.want || cfg.DefaultCollectionID != "x" || len(cfg.TenantCollections) != 1 || cfg.Derived != nil {
			t.Errorf("keys %v idp %q: %+v", c.keys, c.idp, cfg)
		}
	}
}
