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
	"github.com/ragstack/ragstack/internal/tenantapi/tenancy"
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
	a := mustNew(t, authz.Config{Auth: authz.AuthEnforced,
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
	if want := []string{"OwnerRowOf(id)", "GrantsForSubject(subject)"}; !reflect.DeepEqual(base.calls, want) {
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
		a := mustNew(t, authz.Config{Auth: authMode(!open)}, mem, reg)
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
	d, _ := mustNew(t, authz.Config{Auth: authz.AuthEnforced}, mem, reg).ResolveAccess(ctx, alice, "mine")
	for _, act := range []authz.Action{"", "READ", "delete", "admin"} {
		if err := authz.Enforce(d, act); !errors.Is(err, authz.ErrInvalid) {
			t.Errorf("action %q on an owner decision: %v", act, err)
		}
		if d.Allows(act) {
			t.Errorf("Allows(%q) is true", act)
		}
	}
}

// A missing or blank principal is "no authenticated caller": a 401 with
// authentication's own detail from every entry point, never a decision and
// never a panic. A principal whose subject and tenant differ is a
// programming error (500). Neither class reads the ACL store.
func TestPrincipalIsValidated(t *testing.T) {
	reg, mem := small(t)
	spy := &spyACL{inner: mem}
	var nilPtr *ptrPrincipal
	type bad struct {
		name string
		p    authz.Principal
		kind error
		code int
	}
	cases := []bad{
		{"nil", nil, authz.ErrUnauthenticated, 401},
		{"nil pointer behind the interface", nilPtr, authz.ErrUnauthenticated, 401},
		{"empty subject, admin role", principal{"", "admin", ""}, authz.ErrUnauthenticated, 401},
		{"whitespace subject", principal{"  ", "user", ""}, authz.ErrUnauthenticated, 401},
		{"tab and newline subject", principal{"\t\n", "admin", "human"}, authz.ErrUnauthenticated, 401},
		{"the zero authn principal", authz.FromAuthn(authn.Principal{}), authz.ErrUnauthenticated, 401},
		{"authn principal with a bare subject only", authz.FromAuthn(authn.Principal{Subject: "alice", Issuer: "bvbrc", Role: "admin"}),
			authz.ErrUnauthenticated, 401},
		{"panicking accessors", panicky{}, authz.ErrUnauthenticated, 401},
		{"subject and tenant differ", split{"alice", "bob"}, authz.ErrInvalid, 500},
		{"blank tenant, real subject", split{"alice", ""}, authz.ErrInvalid, 500},
	}
	for _, open := range []bool{false, true} {
		a := mustNew(t, authz.Config{Auth: authMode(!open), DefaultCollectionID: "pub"}, spy, reg)
		for _, c := range cases {
			check := func(what string, allowed bool, err error) {
				t.Helper()
				var e *authz.Error
				if !errors.As(err, &e) || !errors.Is(err, c.kind) || e.Status != c.code || allowed {
					t.Errorf("open=%v %s: %s: err = %v, allowed = %v; want %d", open, c.name, what, err, allowed, c.code)
					return
				}
				if c.code == 401 && e.Detail != authn.MissingKey {
					t.Errorf("%s: %s: 401 detail %q", c.name, what, e.Detail)
				}
				if errors.Is(err, authz.ErrNotFound) || errors.Is(err, authz.ErrForbidden) {
					t.Errorf("%s: %s: the refusal also matches an access class", c.name, what)
				}
			}
			d, err := a.ResolveAccess(ctx, c.p, "pub")
			check("ResolveAccess", d.Allows(authz.Read) || d.Allows(authz.Write) || d.Allows(authz.Owner), err)
			if _, serr := tenancy.For(c.p, d); serr == nil {
				t.Errorf("%s: a scope was built", c.name)
			}
			d, err = a.ResolveRead(ctx, c.p, nil)
			check("ResolveRead(omitted)", d.Allows(authz.Read), err)
			d, err = a.ResolveRead(ctx, c.p, str("pub"))
			check("ResolveRead(pub)", d.Allows(authz.Read), err)
			ds, err := a.ResolveReadEach(ctx, c.p, []string{"pub"})
			check("ResolveReadEach", len(ds) != 0, err)
			m, err := a.ResolveReadMany(ctx, c.p, []string{"pub"})
			check("ResolveReadMany", len(m) != 0, err)
			l, err := a.Visible(ctx, c.p)
			check("Visible", len(l.Decisions) != 0 || l.Default != "", err)
			fr, err := a.FilterReadable(ctx, c.p, []authz.Collection{{ID: "pub"}})
			check("FilterReadable", len(fr) != 0, err)
		}
	}
	if calls := spy.take(); len(calls) != 0 {
		t.Errorf("the ACL store was read for an unusable principal: %v", calls)
	}
}

// ptrPrincipal dereferences its receiver, as a pointer implementation would.
type ptrPrincipal struct{ tenant string }

func (p *ptrPrincipal) Subject() string  { return p.tenant }
func (p *ptrPrincipal) Tenant() string   { return p.tenant }
func (p *ptrPrincipal) Role() string     { return "admin" }
func (p *ptrPrincipal) Kind() string     { return "" }
func (p *ptrPrincipal) Groups() []string { return nil }

type panicky struct{}

func (panicky) Subject() string  { panic("no subject") }
func (panicky) Tenant() string   { return "alice" }
func (panicky) Role() string     { return "admin" }
func (panicky) Kind() string     { return "" }
func (panicky) Groups() []string { return nil }

type split struct{ subject, tenant string }

func (s split) Subject() string  { return s.subject }
func (s split) Tenant() string   { return s.tenant }
func (s split) Role() string     { return "user" }
func (s split) Kind() string     { return "" }
func (s split) Groups() []string { return nil }

// TestFromAuthn: authn.Principal.Tenant is the ACL subject and the data
// tenant (access.py:109, scope.py:75); its Subject field, the bare subject
// of a bearer identity, is never read. A bearer principal's Subject and
// Tenant always differ, and it is authorized exactly as its Tenant.
func TestFromAuthn(t *testing.T) {
	reg := jsonRegistry(t, "full", "bare", "shared", "other")
	mem := aclstore.NewMemory(aclstore.MemoryData{Shares: []aclstore.Share{
		share("1", "full", "user", "bvbrc:alice", "owner"), // owned by the tenant string
		share("2", "bare", "user", "alice", "owner"),       // owned by the bare subject
		share("3", "shared", "user", "carol", "owner"),
		share("4", "shared", "user", "bvbrc:alice", "read"), // granted to the tenant string
		share("5", "other", "user", "carol", "owner"),
		share("6", "other", "user", "alice", "read"),  // granted to the bare subject
		share("7", "other", "user", "bvbrc", "write"), // granted to the issuer label
	}})
	a := mustNew(t, authz.Config{Auth: authz.AuthEnforced}, mem, reg)
	bearer := authn.Principal{Tenant: "bvbrc:alice", Role: "user", Issuer: "bvbrc", Subject: "alice",
		Credential: authn.CredentialBearer}
	p := authz.FromAuthn(bearer)
	if p.Subject() != "bvbrc:alice" || p.Tenant() != "bvbrc:alice" || p.Role() != "user" ||
		p.Kind() != authn.KindHuman || p.Groups() != nil {
		t.Fatalf("adapter: subject %q tenant %q role %q kind %q groups %v", p.Subject(), p.Tenant(), p.Role(), p.Kind(), p.Groups())
	}
	for id, want := range map[string]authz.Via{"full": authz.ViaOwner, "shared": authz.ViaGrant,
		"bare": authz.ViaNone, "other": authz.ViaNone} {
		d, err := a.ResolveAccess(ctx, p, id)
		if err != nil || d.Via() != want || d.Subject() != "bvbrc:alice" {
			t.Errorf("%s: via %q (err %v), want %q", id, d.Via(), err, want)
		}
		if want == authz.ViaNone {
			allowsNothing(t, "a row naming the bare subject or the issuer: "+id, d)
			continue
		}
		s, err := tenancy.For(p, d)
		wantTenants := []string{"bvbrc:alice", "public"}
		if id == "shared" {
			wantTenants = append(wantTenants, "carol")
		}
		if err != nil || !reflect.DeepEqual(s.ReadableTenants(), wantTenants) || s.CollectionID() != id {
			t.Errorf("%s: scope %q for %q (err %v), want %q", id, s.ReadableTenants(), s.CollectionID(), err, wantTenants)
		}
	}
	l, err := a.Visible(ctx, p)
	if err != nil || len(l.Decisions) != 2 || l.Decisions[0].ID() != "full" || l.Decisions[1].ID() != "shared" {
		t.Errorf("listing: %v %v", l.Decisions, err)
	}
	// The kinds authn reports, and that they decide nothing.
	key := authn.Principal{Tenant: "bvbrc:alice", Role: "user", Credential: authn.CredentialAPIKey}
	if k := authz.FromAuthn(key).Kind(); k != authn.KindService {
		t.Errorf("api key kind %q", k)
	}
	if k := authz.FromAuthn(authn.Principal{Tenant: "default", Role: "user"}).Kind(); k != "" {
		t.Errorf("keyless kind %q", k)
	}
	if d, _ := a.ResolveAccess(ctx, authz.FromAuthn(key), "full"); d.Via() != authz.ViaOwner {
		t.Errorf("the same tenant through an API key: via %q", d.Via())
	}
	// A bare subject equal to another tenant's name gains nothing.
	imp := authz.FromAuthn(authn.Principal{Tenant: "oidc:x", Role: "user", Issuer: "oidc", Subject: "carol",
		Credential: authn.CredentialBearer})
	for _, id := range []string{"full", "bare", "shared", "other"} {
		d, err := a.ResolveAccess(ctx, imp, id)
		if err != nil {
			t.Fatal(err)
		}
		allowsNothing(t, "bare subject carol on "+id, d)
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
	a := mustNew(t, authz.Config{Auth: authz.AuthEnforced}, mem, reg)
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
		{"pointer visible", authz.Config{Auth: authz.AuthEnforced, DefaultCollectionID: "pub"}, eve, "pub", 200},
		{"pointer not visible: first visible", authz.Config{Auth: authz.AuthEnforced, DefaultCollectionID: "secret"}, bob, "shared", 200},
		{"no pointer: first visible", authz.Config{Auth: authz.AuthEnforced}, alice, "mine", 200},
		{"allowlist hides the pointer", authz.Config{Auth: authz.AuthEnforced, DefaultCollectionID: "pub",
			TenantCollections: map[string][]string{"bob": {"shared"}}}, bob, "shared", 200},
		{"allowlist names the pointer", authz.Config{Auth: authz.AuthEnforced, DefaultCollectionID: "pub",
			TenantCollections: map[string][]string{"bob": {"default"}}}, bob, "pub", 200},
		{"confined to nothing", authz.Config{Auth: authz.AuthEnforced,
			TenantCollections: map[string][]string{"alice": {}}}, alice, "", 404},
		{"nothing readable", authz.Config{Auth: authz.AuthEnforced,
			TenantCollections: map[string][]string{"eve": {"secret", "mine"}}}, eve, "", 404},
		{"admin sees the pointer", authz.Config{Auth: authz.AuthEnforced, DefaultCollectionID: "secret"}, root, "secret", 200},
		{"derived surface is the pointer", authz.Config{Auth: authz.AuthOpen,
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
	a := mustNew(t, authz.Config{Auth: authz.AuthEnforced, DefaultCollectionID: "pub"}, mem, reg)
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
	a := mustNew(t, authz.Config{Auth: authz.AuthEnforced}, mem, reg)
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
	on := authz.AuthEnforced
	for _, cfg := range []authz.Config{{Auth: on, DefaultCollectionID: "default"}, {Auth: on, DefaultCollectionID: " default "},
		{Auth: on, Derived: &authz.Derived{}}} {
		if _, err := authz.New(cfg, mem, reg); err == nil {
			t.Errorf("config %+v accepted", cfg)
		}
	}
	if _, err := authz.New(authz.Config{Auth: on}, nil, reg); err == nil {
		t.Error("nil ACL accepted")
	}
	if _, err := authz.New(authz.Config{Auth: on}, mem, nil); err == nil {
		t.Error("nil registry accepted")
	}
	if _, err := authz.New(authz.Config{Auth: on}, mem, reg); err != nil {
		t.Errorf("the control config was refused: %v", err)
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
		if cfg.Auth != authMode(c.want) || cfg.DefaultCollectionID != "x" || len(cfg.TenantCollections) != 1 || cfg.Derived != nil {
			t.Errorf("keys %v idp %q: %+v", c.keys, c.idp, cfg)
		}
	}
	// Keys configured by digest only (plan 5.4 stage B) enforce too.
	st := &settings.Settings{APIKeyDigests: settings.NewHidden([]string{"sha256:0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a"}), IdentityProvider: "none"}
	if cfg := authz.ConfigFromSettings(st); cfg.Auth != authMode(true) {
		t.Errorf("digest-only keys: %+v", cfg)
	}
}
