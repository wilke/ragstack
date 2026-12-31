package authz_test

import (
	"strings"
	"testing"

	"github.com/ragstack/ragstack/internal/tenantapi/authz"
	"github.com/ragstack/ragstack/internal/tenantapi/tenancy"
)

// Fail closed: every ACL or registry failure is a 503 from every exported
// entry point, for every kind of caller, and comes with no decision, no
// listing and no scope. The failing store here also returns tempting values
// next to its error (an owner, a grant); they must be ignored.
//
// These are the rows where Go is STRICTER than Python under a failing
// store. Each is a named exception with its reason:
var failClosedExceptions = map[string]string{
	"outage-missing-id": "Python answers 404 for an unregistered or out-of-allowlist id without reading the ACL " +
		"store (query.py:927-978); Go reads it on every path so that a missing id costs what an unreadable " +
		"one costs, and an outage is a 503 on all of them",
	"outage-owner": "Python allows the owner after owner_of alone (authz.py:96-97); Go also reads the " +
		"subject's grants, and their failure is a 503",
	"outage-auth-unconfigured": "with auth unconfigured Python reads no ACL row for read and write " +
		"(access.py:138-140, 182-183); Go still resolves the decision (the owner action needs it)",
	"outage-widening": "Python's scope widening fails soft to own+public when owner_of fails (scope.py:69-74); " +
		"Go has no second lookup: the decision carries the owner, so the failure is the decision's 503",
	"outage-admin": "Python's admin bypass returns before any ACL read (authz.py:77-88, 145-156), so an " +
		"administrator keeps reading during an ACL outage; Go's admin decision reads the owner row (the " +
		"scope of an admin read is widened by the collection's owner, and a scope is never built from a " +
		"lookup that failed), so an administrator gets the same 503 as everyone else. Decided and kept: " +
		"TestAdminIsUnavailableDuringAnACLOutage",
	"outage-default-path": "Python's default pick calls filter_readable and then enforce_access; Go decides " +
		"once from the batch, and a failed OwnerRowsOf (which Python's pick does not need) is a 503",
}

func TestFailClosed(t *testing.T) {
	reg, mem := small(t)
	callers := []principal{alice, bob, eve, root}
	type call struct {
		name string
		run  func(a *authz.Authorizer, p principal) (allowed bool, err error)
	}
	one := func(id string) func(a *authz.Authorizer, p principal) (bool, error) {
		return func(a *authz.Authorizer, p principal) (bool, error) {
			d, err := a.ResolveAccess(ctx, p, id)
			if _, serr := tenancy.For(p, d); err != nil && serr == nil {
				t.Errorf("a scope was built for a failed decision on %q", id)
			}
			return d.Allows(authz.Read) || d.Allows(authz.Write) || d.Allows(authz.Owner), err
		}
	}
	calls := []call{
		{"ResolveAccess(mine)", one("mine")},
		{"ResolveAccess(pub)", one("pub")},
		{"ResolveAccess(secret)", one("secret")},
		{"ResolveAccess(nope)", one("nope")},
		{"ResolveRead(pub)", func(a *authz.Authorizer, p principal) (bool, error) {
			d, err := a.ResolveRead(ctx, p, str("pub"))
			return d.Allows(authz.Read), err
		}},
		{"ResolveRead(omitted)", func(a *authz.Authorizer, p principal) (bool, error) {
			d, err := a.ResolveRead(ctx, p, nil)
			return d.Allows(authz.Read), err
		}},
		{"ResolveReadEach", func(a *authz.Authorizer, p principal) (bool, error) {
			ds, err := a.ResolveReadEach(ctx, p, []string{"pub", "default"})
			return len(ds) != 0, err
		}},
		{"ResolveReadMany", func(a *authz.Authorizer, p principal) (bool, error) {
			ds, err := a.ResolveReadMany(ctx, p, []string{"mine", "pub", "secret", "nope"})
			return len(ds) != 0, err
		}},
		{"Visible", func(a *authz.Authorizer, p principal) (bool, error) {
			l, err := a.Visible(ctx, p)
			return len(l.Decisions) != 0 || l.Default != "", err
		}},
		{"FilterReadable", func(a *authz.Authorizer, p principal) (bool, error) {
			ds, err := a.FilterReadable(ctx, p, []authz.Collection{{ID: "pub"}, {ID: "mine"}})
			return len(ds) != 0, err
		}},
	}
	// Which ACL reads each entry point performs: a single decision reads
	// OwnerRowOf, a batch reads OwnerRowsOf, and a non-admin always reads
	// GrantsForSubject as well.
	needs := func(name string, admin bool, method string) bool {
		single := strings.HasPrefix(name, "ResolveAccess") || name == "ResolveRead(pub)" || name == "ResolveReadEach"
		batch := !single || name == "ResolveReadEach"
		switch method {
		case "OwnerRowOf":
			return single
		case "OwnerRowsOf":
			// ResolveReadEach stops at its first member (the single read).
			return batch
		case "GrantsForSubject":
			return !admin
		}
		return false
	}
	for _, open := range []bool{false, true} {
		for _, method := range []string{"OwnerRowOf", "OwnerRowsOf", "GrantsForSubject"} {
			spy := &spyACL{inner: mem, fail: map[string]bool{method: true}}
			a := mustNew(t, authz.Config{Auth: authMode(!open), DefaultCollectionID: "pub"}, spy, reg)
			for _, c := range calls {
				for _, p := range callers {
					allowed, err := c.run(a, p)
					what := c.name + " as " + p.tenant + " with failing " + method
					if open {
						what += " (auth unconfigured)"
					}
					if needs(c.name, p.role == "admin", method) {
						mustUnavailable(t, what, err)
						if allowed {
							t.Errorf("%s: something was allowed next to the 503", what)
						}
					} else if err != nil && statusOfInt(err) == 503 {
						t.Errorf("%s: unexpected 503: %v", what, err)
					}
				}
			}
		}
		// A stale registry: 503 for everything, never 404, even though the
		// last good snapshot is still handed out next to the error.
		a := mustNew(t, authz.Config{Auth: authMode(!open), DefaultCollectionID: "pub"}, mem, staleRegistry{reg})
		for _, c := range calls {
			for _, p := range callers {
				allowed, err := c.run(a, p)
				mustUnavailable(t, c.name+" as "+p.tenant+" with a stale registry", err)
				if allowed {
					t.Errorf("%s: allowed on a stale registry", c.name)
				}
			}
		}
		if _, err := a.Collections(); err == nil {
			t.Error("Collections on a stale registry")
		}
	}
	if len(failClosedExceptions) != 6 {
		t.Fatal("update the exception list")
	}
	for name, reason := range failClosedExceptions {
		t.Logf("named exception %-26s %s", name, reason)
	}
}

// The named exception "outage-admin": while the ACL store cannot answer, an
// administrator is refused with the 503 on every decision path, with auth
// enforced and open, and gets no decision, listing or scope. The admin path
// never reads the subject's grants, so a failure of that read alone does
// not touch it.
func TestAdminIsUnavailableDuringAnACLOutage(t *testing.T) {
	reg, mem := small(t)
	for _, open := range []bool{false, true} {
		spy := &spyACL{inner: mem, fail: map[string]bool{"OwnerRowOf": true, "OwnerRowsOf": true}}
		a := mustNew(t, authz.Config{Auth: authMode(!open), DefaultCollectionID: "pub"}, spy, reg)
		d, err := a.ResolveAccess(ctx, root, "secret")
		mustUnavailable(t, "admin ResolveAccess", err)
		allowsNothing(t, "admin decision during the outage", d)
		if _, serr := tenancy.For(root, d); serr == nil {
			t.Error("a scope was built for the administrator during the outage")
		}
		_, err = a.ResolveRead(ctx, root, str("secret"))
		mustUnavailable(t, "admin ResolveRead", err)
		_, err = a.ResolveRead(ctx, root, nil)
		mustUnavailable(t, "admin default path", err)
		l, err := a.Visible(ctx, root)
		mustUnavailable(t, "admin listing", err)
		if len(l.Decisions) != 0 {
			t.Error("a listing came with the 503")
		}
		m, err := a.ResolveReadMany(ctx, root, []string{"mine", "secret"})
		mustUnavailable(t, "admin batch", err)
		if m != nil {
			t.Error("decisions came with the 503")
		}
		for _, c := range spy.take() {
			if strings.HasPrefix(c, "GrantsForSubject") {
				t.Errorf("the admin path read the subject's grants: %s", c)
			}
		}
		// A failing grants read alone: the admin path does not perform it.
		spy = &spyACL{inner: mem, fail: map[string]bool{"GrantsForSubject": true}}
		a = mustNew(t, authz.Config{Auth: authMode(!open), DefaultCollectionID: "pub"}, spy, reg)
		if d, err := a.ResolveAccess(ctx, root, "secret"); err != nil || d.Via() != authz.ViaAdmin {
			t.Errorf("admin with only the grants read failing: via %q err %v", d.Via(), err)
		}
	}
	if failClosedExceptions["outage-admin"] == "" {
		t.Fatal("the admin outage behaviour must stay a named exception")
	}
}

func statusOfInt(err error) int { s, _ := statusOf(err); return s }

func TestUnusableRegistryViewIs503(t *testing.T) {
	// A row that claims one leg of the settings-derived collection is a
	// startup failure in Python; here the registry is unusable: 503.
	reg := jsonRegistry(t, "half")
	_, mem := small(t)
	a := mustNew(t, authz.Config{Auth: authz.AuthEnforced, Derived: &authz.Derived{Collection: "phys_half", TextIndex: "other"}}, mem, reg)
	_, err := a.ResolveAccess(ctx, alice, "half")
	mustUnavailable(t, "half-claimed default", err)
	_, err = a.Visible(ctx, alice)
	mustUnavailable(t, "half-claimed default listing", err)
}

// TestNothingIsCached: a decision follows the ACL store on the very next
// call.
func TestNothingIsCached(t *testing.T) {
	reg, mem := small(t)
	sw := &swapACL{ACL: mem}
	a := mustNew(t, authz.Config{Auth: authz.AuthEnforced}, sw, reg)
	if d, _ := a.ResolveAccess(ctx, bob, "shared"); !d.Allows(authz.Read) {
		t.Fatal("bob should read shared")
	}
	sw.ACL = emptyACL(t)
	d, err := a.ResolveAccess(ctx, bob, "shared")
	if err != nil || d.Allows(authz.Read) {
		t.Fatalf("the grant is gone but the decision still allows: %v", err)
	}
	if l, _ := a.Visible(ctx, bob); len(l.Decisions) != 0 {
		t.Fatalf("listing still shows %d entries", len(l.Decisions))
	}
}
