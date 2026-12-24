package authz_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/ragstack/ragstack/internal/tenantapi/aclstore"
	"github.com/ragstack/ragstack/internal/tenantapi/authz"
	"github.com/ragstack/ragstack/internal/tenantapi/registry"
)

// jsonRegistry opens an inline JSON registry with one row per id.
func jsonRegistry(t testing.TB, ids ...string) *registry.Store {
	t.Helper()
	rows := make([]string, len(ids))
	for i, id := range ids {
		rows[i] = fmt.Sprintf(`{"id":%q,"collection":"phys_%s","embedding_model_dim":8}`, id, id)
	}
	s, err := registry.Open(context.Background(), registry.Config{Backend: registry.BackendJSON,
		CollectionsJSON: "[" + strings.Join(rows, ",") + "]", Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func share(id, cid, gtype, gid, perm string) aclstore.Share {
	return aclstore.Share{ID: id, CollectionID: cid, GranteeType: gtype, GranteeID: gid,
		Permission: perm, GrantedBy: "t", GrantedAt: "2026-01-01T00:00:00+00:00"}
}

// small is a registry of four collections and an ACL store:
//
//	mine     owner alice
//	shared   owner alice, read -> bob
//	pub      owner alice, read -> public
//	secret   owner carol
//	(ghost)  ACL rows only: owner bob, read -> public
func small(t testing.TB) (*registry.Store, *aclstore.Memory) {
	reg := jsonRegistry(t, "mine", "shared", "pub", "secret")
	acl := aclstore.NewMemory(aclstore.MemoryData{Shares: []aclstore.Share{
		share("1", "mine", "user", "alice", "owner"),
		share("2", "shared", "user", "alice", "owner"),
		share("3", "shared", "user", "bob", "read"),
		share("4", "pub", "user", "alice", "owner"),
		share("5", "pub", "group", "public", "read"),
		share("6", "secret", "user", "carol", "owner"),
		share("7", "ghost", "user", "bob", "owner"),
		share("8", "ghost", "group", "public", "read"),
	}})
	return reg, acl
}

// authMode is the test's bool -> AuthMode. Production code has no such
// function: ConfigFromSettings is the only place a mode is derived.
func authMode(configured bool) authz.AuthMode {
	if configured {
		return authz.AuthEnforced
	}
	return authz.AuthOpen
}

func mustNew(t testing.TB, cfg authz.Config, acl authz.ACL, reg authz.Registry) *authz.Authorizer {
	t.Helper()
	cfg.Logger = quietLog()
	a, err := authz.New(cfg, acl, reg)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

var (
	alice = principal{"alice", "user", "human"}
	bob   = principal{"bob", "user", "human"}
	eve   = principal{"eve", "user", "human"}
	root  = principal{"root", "admin", "human"}
)

// spyACL records every call and can fail chosen methods.
type spyACL struct {
	inner authz.ACL
	mu    sync.Mutex
	calls []string
	fail  map[string]bool
}

var errBoom = fmt.Errorf("boom: %w", aclstore.ErrUnavailable)

func (s *spyACL) note(method, arg string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, method+"("+arg+")")
	if s.fail[method] {
		return errBoom
	}
	return nil
}

func (s *spyACL) take() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.calls
	s.calls = nil
	return out
}

func (s *spyACL) OwnerRowOf(ctx context.Context, id string) (aclstore.OwnerRow, bool, error) {
	if err := s.note("OwnerRowOf", "id"); err != nil {
		// A broken store that ALSO returns a tempting value: it must be ignored.
		return aclstore.OwnerRow{GranteeType: "user", GranteeID: "alice"}, true, err
	}
	return s.inner.OwnerRowOf(ctx, id)
}

func (s *spyACL) OwnerRowsOf(ctx context.Context, ids []string) (map[string]aclstore.OwnerRow, error) {
	if err := s.note("OwnerRowsOf", fmt.Sprint(len(ids))); err != nil {
		out := map[string]aclstore.OwnerRow{}
		for _, id := range ids {
			out[id] = aclstore.OwnerRow{GranteeType: "user", GranteeID: "alice"}
		}
		return out, err
	}
	return s.inner.OwnerRowsOf(ctx, ids)
}

func (s *spyACL) GrantsForSubject(ctx context.Context, subject string) ([]aclstore.Share, error) {
	if err := s.note("GrantsForSubject", subject); err != nil {
		return []aclstore.Share{share("x", "secret", "user", subject, "read"),
			share("y", "mine", "group", "public", "read")}, err
	}
	return s.inner.GrantsForSubject(ctx, subject)
}

// staleRegistry answers like inner but reports the snapshot stale.
type staleRegistry struct{ inner authz.Registry }

var errStale = fmt.Errorf("test: %w", registry.ErrStale)

func (s staleRegistry) Snapshot() (*registry.Snapshot, error) {
	snap, _ := s.inner.Snapshot()
	return snap, errStale // the last good snapshot comes WITH the error
}

func (s staleRegistry) Lookup(ctx context.Context, id string) (*registry.Entry, bool, error) {
	return nil, false, errStale
}

func mustUnavailable(t testing.TB, what string, err error) {
	t.Helper()
	var e *authz.Error
	if !errors.As(err, &e) || !errors.Is(err, authz.ErrUnavailable) || e.Status != 503 {
		t.Fatalf("%s: got %v, want a 503 ErrUnavailable", what, err)
	}
	if e.Detail != authz.DetailUnavailable && e.Detail != authz.DetailRegistryUnavailable {
		t.Fatalf("%s: detail %q", what, e.Detail)
	}
	if strings.Contains(e.Detail, "boom") || strings.Contains(e.Detail, "stale") {
		t.Fatalf("%s: the cause leaked into the detail: %q", what, e.Detail)
	}
}

func allowsNothing(t testing.TB, what string, d authz.Decision) {
	t.Helper()
	if d.Allows(authz.Read) || d.Allows(authz.Write) || d.Allows(authz.Owner) || d.Open() ||
		d.WideningEligible() || d.Via() != authz.ViaNone || d.Access() != authz.AccessNone {
		t.Fatalf("%s: the decision allows something: %+v", what, d)
	}
	if _, ok := d.Collection(); ok {
		t.Fatalf("%s: a denied decision exposes the collection", what)
	}
	if _, ok := d.Owner(); ok {
		t.Fatalf("%s: a denied decision exposes the owner", what)
	}
}

type swapACL struct{ authz.ACL }

func emptyACL(t testing.TB) authz.ACL { return aclstore.NewMemory(aclstore.MemoryData{}) }
