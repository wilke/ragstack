package authz_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/ragstack/ragstack/internal/tenantapi/aclstore"
	"github.com/ragstack/ragstack/internal/tenantapi/authz"
	"github.com/ragstack/ragstack/internal/tenantapi/registry"
)

// A DEFAULT_COLLECTION_ID that names no registered collection is refused at
// construction (deps.py:1371-1377 refuses to start). These are the classes
// of that refusal in the review's randomised states: an id that was never
// registered, the settings-derived name after a row claimed its stores under
// another id, and an id that only matches a registered one after trimming.
func TestDefaultThatNamesNothingIsRefusedAtConstruction(t *testing.T) {
	_, mem := small(t)
	derived := &authz.Derived{Collection: "ragstack_shared"}
	claimed := func(t testing.TB) *registry.Store {
		t.Helper()
		s, err := registry.Open(ctx, registry.Config{Backend: registry.BackendJSON, Logger: quietLog(),
			CollectionsJSON: `[{"id":"claimer","collection":"ragstack_shared","embedding_model_dim":8},` +
				`{"id":"c1","collection":"phys_c1","embedding_model_dim":8}]`})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	}
	cases := []struct {
		name      string
		reg       authz.Registry
		derived   *authz.Derived
		defaultID string
		ok        bool
	}{
		{"never registered", idRegistry(t, "c1", "x"), derived, "missing", false},
		{"never registered, no derived collection", idRegistry(t, "c1", "x"), nil, "missing", false},
		{"empty registry", idRegistry(t), nil, "c1", false},
		{"derived name, claimed under another id", claimed(t), derived, "ragstack_shared", false},
		{"matches only untrimmed: trailing space", idRegistry(t, "c1 ", "x"), derived, "c1 ", false},
		{"matches only untrimmed: leading space", idRegistry(t, " c1", "x"), derived, " c1", false},
		{"case differs", idRegistry(t, "c1", "x"), derived, "C1", false},
		{"decomposed spelling of a composed id", idRegistry(t, "cé"), derived, "cé", false},
		// The controls.
		{"registered", idRegistry(t, "c1", "x"), derived, "x", true},
		{"registered, padded in the setting", idRegistry(t, "c1", "x"), derived, "  x ", true},
		{"the derived collection", idRegistry(t, "c1"), derived, "ragstack_shared", true},
		{"the claiming row", claimed(t), derived, "claimer", true},
		{"unset", idRegistry(t, "c1"), derived, "", true},
		{"unset, nothing registered", idRegistry(t), nil, " ", true},
	}
	for _, c := range cases {
		for _, mode := range []authz.AuthMode{authz.AuthEnforced, authz.AuthOpen} {
			a, err := authz.New(authz.Config{Auth: mode, DefaultCollectionID: c.defaultID, Derived: c.derived,
				Logger: quietLog()}, mem, c.reg)
			if c.ok {
				if err != nil {
					t.Errorf("%s (%s): refused: %v", c.name, mode, err)
				}
				continue
			}
			if err == nil || a != nil {
				t.Errorf("%s (%s): an Authorizer was built for DEFAULT_COLLECTION_ID=%q", c.name, mode, c.defaultID)
				continue
			}
			if !strings.Contains(err.Error(), "DEFAULT_COLLECTION_ID") || !strings.Contains(err.Error(), "names no registered collection") {
				t.Errorf("%s: the error does not say what is wrong: %v", c.name, err)
			}
		}
	}
}

type swapRegistry struct{ authz.Registry }

// The registry reloads while the process runs. When the configured default
// stops naming a collection, no caller has a default any more: the
// default-collection path is a 503 for everyone and is never answered with
// another collection. Explicit ids keep working, and the path recovers when
// the collection is back.
func TestDefaultThatDisappearsIsUnavailableNotReplaced(t *testing.T) {
	with := jsonRegistry(t, "mine", "shared", "pub", "secret")
	without := jsonRegistry(t, "mine", "shared", "secret", "other")
	acl := aclstore.NewMemory(aclstore.MemoryData{Shares: []aclstore.Share{
		share("1", "mine", "user", "alice", "owner"),
		share("2", "shared", "user", "alice", "owner"),
		share("3", "shared", "user", "bob", "read"),
		share("4", "pub", "user", "alice", "owner"),
		share("5", "pub", "group", "public", "read"),
		share("6", "other", "group", "public", "read"),
	}})
	for _, mode := range []authz.AuthMode{authz.AuthEnforced, authz.AuthOpen} {
		sw := &swapRegistry{Registry: with}
		a := mustNew(t, authz.Config{Auth: mode, DefaultCollectionID: "pub",
			TenantCollections: map[string][]string{"eve": {"default", "other"}}}, acl, sw)
		if d, err := a.ResolveRead(ctx, bob, nil); err != nil || d.ID() != "pub" {
			t.Fatalf("%s: before: %q %v", mode, d.ID(), err)
		}
		sw.Registry = without
		for _, p := range []principal{alice, bob, eve, root} {
			for _, target := range []*string{nil, str("default")} {
				d, err := a.ResolveRead(ctx, p, target)
				mustUnavailable(t, mode.String()+" default path as "+p.tenant, err)
				if d.Allows(authz.Read) || d.ID() != "" {
					t.Errorf("%s as %s: the default path answered with %q", mode, p.tenant, d.ID())
				}
			}
			l, err := a.Visible(ctx, p)
			mustUnavailable(t, mode.String()+" Visible as "+p.tenant, err)
			if len(l.Decisions) != 0 || l.Default != "" {
				t.Errorf("%s as %s: a listing came with the 503: %+v", mode, p.tenant, l)
			}
			ds, err := a.ResolveReadEach(ctx, p, []string{"other", "default"})
			mustUnavailable(t, mode.String()+" ResolveReadEach as "+p.tenant, err)
			if ds != nil {
				t.Errorf("%s as %s: decisions came with the 503", mode, p.tenant)
			}
		}
		var e *authz.Error
		_, err := a.ResolveRead(ctx, bob, nil)
		if !errors.As(err, &e) || e.Detail != authz.DetailRegistryUnavailable || e.Cause == nil ||
			!strings.Contains(e.Cause.Error(), "DEFAULT_COLLECTION_ID") {
			t.Errorf("%s: the 503 does not carry its cause for the log: %v", mode, err)
		}
		// Explicit ids are decided as always; the gone id is an unknown id.
		if d, err := a.ResolveRead(ctx, bob, str("other")); err != nil || d.ID() != "other" {
			t.Errorf("%s: explicit id: %q %v", mode, d.ID(), err)
		}
		if _, err := a.ResolveRead(ctx, bob, str("pub")); !errors.Is(err, authz.ErrNotFound) {
			t.Errorf("%s: the gone collection by id: %v", mode, err)
		}
		all, err := a.Collections()
		if err != nil {
			t.Fatal(err)
		}
		if fr, err := a.FilterReadable(ctx, bob, all); err != nil || len(fr) == 0 {
			t.Errorf("%s: FilterReadable: %v %v", mode, fr, err)
		}
		// An allowlist that names the pointer names nothing while it dangles.
		if d, err := a.ResolveAccess(ctx, eve, "mine"); err != nil || d.Allows(authz.Read) {
			t.Errorf("%s: the dangling pointer in an allowlist admitted another collection: %v", mode, err)
		}
		sw.Registry = with
		if d, err := a.ResolveRead(ctx, bob, nil); err != nil || d.ID() != "pub" {
			t.Errorf("%s: after the collection is back: %q %v", mode, d.ID(), err)
		}
	}
}

// When the registry cannot be read at construction, New cannot check the
// default; the first readable snapshot is checked by every request.
func TestDefaultIsCheckedAtRequestTimeWhenUnknownAtConstruction(t *testing.T) {
	reg, mem := small(t)
	sw := &swapRegistry{Registry: staleRegistry{reg}}
	a := mustNew(t, authz.Config{Auth: authz.AuthEnforced, DefaultCollectionID: "missing"}, mem, sw)
	_, err := a.ResolveRead(ctx, bob, nil)
	mustUnavailable(t, "stale registry", err)
	sw.Registry = reg
	for _, p := range []principal{bob, root} {
		d, err := a.ResolveRead(ctx, p, nil)
		mustUnavailable(t, "readable registry, default names nothing", err)
		if d.Allows(authz.Read) {
			t.Error("a decision came with the 503")
		}
	}
	if d, err := a.ResolveRead(ctx, bob, str("shared")); err != nil || d.ID() != "shared" {
		t.Errorf("explicit id: %q %v", d.ID(), err)
	}
}

func TestViewRecordsADanglingDefault(t *testing.T) {
	e := func(id string) registry.Entry { return registry.Entry{ID: id, Collection: "p_" + id} }
	v, err := authz.BuildViewForTest([]registry.Entry{e("a"), e("b")}, nil, "gone")
	if err != nil || !v.DefaultMissing || v.DefaultID != "gone" {
		t.Fatalf("dangling: %+v %v", v, err)
	}
	for _, c := range v.Collections {
		if c.Pointer {
			t.Errorf("%q became the pointer target", c.ID)
		}
	}
	for _, ok := range []string{"a", " b ", ""} {
		if v, err := authz.BuildViewForTest([]registry.Entry{e("a"), e("b")}, nil, ok); err != nil || v.DefaultMissing {
			t.Errorf("default %q: %+v %v", ok, v, err)
		}
	}
}

// The zero Config says nothing about authentication and is refused; so is
// any value outside the two modes. Only an explicit AuthOpen opens read and
// write.
func TestConfigMustSayWhetherAuthIsConfigured(t *testing.T) {
	reg, mem := small(t)
	for _, cfg := range []authz.Config{
		{},
		{DefaultCollectionID: "pub"},
		{TenantCollections: map[string][]string{"eve": {"pub"}}},
		{Auth: authz.AuthUnset},
		{Auth: authz.AuthMode(3)},
		{Auth: authz.AuthMode(-1)},
	} {
		cfg.Logger = quietLog()
		if a, err := authz.New(cfg, mem, reg); err == nil || a != nil {
			t.Errorf("config with Auth=%d accepted", int(cfg.Auth))
		} else if !strings.Contains(err.Error(), "Config.Auth") {
			t.Errorf("the refusal does not name the field: %v", err)
		}
	}
	if authz.AuthUnset != 0 || (authz.Config{}).Auth != authz.AuthUnset {
		t.Fatal("the zero AuthMode must be AuthUnset")
	}
	// With the mode stated, the two behaviours.
	for mode, wantRead := range map[authz.AuthMode]bool{authz.AuthEnforced: false, authz.AuthOpen: true} {
		a := mustNew(t, authz.Config{Auth: mode}, mem, reg)
		d, err := a.ResolveAccess(ctx, eve, "secret")
		if err != nil {
			t.Fatal(err)
		}
		if d.Allows(authz.Read) != wantRead || d.Allows(authz.Write) != wantRead || d.Open() != wantRead || d.Allows(authz.Owner) {
			t.Errorf("%s: read %v write %v owner %v open %v", mode, d.Allows(authz.Read), d.Allows(authz.Write),
				d.Allows(authz.Owner), d.Open())
		}
	}
}
