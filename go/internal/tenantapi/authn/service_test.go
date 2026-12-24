package authn

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/aclstore"
	"github.com/ragstack/ragstack/internal/tenantapi/identity"
)

func bearer(e *env, t testing.TB, name string) string { return "Bearer " + e.vec.token(t, name) }

// Both credentials is a 400, never a precedence rule — whatever each one is
// worth on its own, and only while the identity layer is on.
func TestBothCredentialsIs400(t *testing.T) {
	e := newEnv(t, nil)
	for _, c := range []struct{ key, auth string }{
		{keyA, bearer(e, t, "valid")},
		{keyA, e.vec.token(t, "valid")},
		{"unknown-key", bearer(e, t, "valid")},
		{keyA, bearer(e, t, "expired")},
		{keyA, "garbage"},
		{"k\xe9", "Bearer x"},
		{keyA, "Bearer"},
	} {
		if _, status, detail := e.auth(c.key, c.auth); status != 400 || detail != BothCredentials {
			t.Errorf("%d %q", status, detail)
		}
	}
	if d, r := e.store.counts(); d != 0 || r != 0 || e.ks.hits.Load() != 0 {
		t.Fatal("a 400 must be decided before any lookup or fetch")
	}
	// an empty X-API-Key is no key (FastAPI), so not a conflict
	r := request(context.Background(), "", bearer(e, t, "valid"))
	r.Header["X-Api-Key"] = []string{""}
	if p, err := e.svc.Authenticate(r); err != nil || p.Tenant != alice {
		t.Fatalf("%+v %v", p, err)
	}
	// identity layer off: Authorization is not an input at all
	off := newEnv(t, func(c *Config) { c.IdentityProvider = "none" })
	if p, status, _ := off.auth(keyA, bearer(off, t, "valid")); status != 200 || p.Tenant != "svc-a" || p.Credential != CredentialAPIKey {
		t.Fatalf("%d %+v", status, p)
	}
	if _, status, detail := off.auth("", bearer(off, t, "valid")); status != 401 || detail != MissingKey {
		t.Fatalf("%d %q", status, detail)
	}
}

func TestPrincipalShape(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.AdminSubjects = []string{alice} })
	p, status, _ := e.auth("", bearer(e, t, "valid"))
	if status != 200 || p.Tenant != alice || p.Role != RoleAdmin || p.Issuer != "bvbrc" || p.Subject != "alice@patricbrc.org" ||
		p.TokenID != "11111111-2222-3333-4444-555555555555" || p.TokenExp != 4102444800 ||
		p.Credential != CredentialBearer || p.Kind() != KindHuman || p.KeyFingerprint != "" ||
		p.Token.Reveal() != e.vec.token(t, "valid") {
		t.Fatalf("bearer principal %+v", p)
	}
	// every way of printing a principal redacts the token
	for _, text := range []string{fmt.Sprint(p), fmt.Sprintf("%v %+v %#v %s", p, p, p, p.Token)} {
		if strings.Contains(text, "sig=") || strings.Contains(text, "un=alice") || !strings.Contains(text, settings.Redacted) {
			t.Fatalf("a printed principal shows its token: %.80s", text)
		}
	}
	k, status, _ := e.auth(keyB, "")
	if status != 200 || k.Tenant != "svc-b" || k.Role != RoleUser || k.Credential != CredentialAPIKey || k.Kind() != KindService ||
		!strings.HasPrefix(k.KeyFingerprint, "sha256:") || len(k.KeyFingerprint) != 23 || !k.Token.IsEmpty() || k.TokenID != "" || k.TokenExp != 0 || k.Issuer != "" {
		t.Fatalf("key principal %+v", k)
	}
	keyless := newEnv(t, func(c *Config) { c.APIKeys = settings.NewHidden([]string(nil)) })
	n, status, _ := keyless.auth("whatever", "")
	if status != 200 || n.Tenant != DefaultTenant || n.Role != RoleUser || n.Credential != CredentialNone || n.Kind() != "" || n.KeyFingerprint != "" {
		t.Fatalf("keyless principal %+v", n)
	}
	// the context round trip the HTTP layer relies on
	got, ok := FromContext(WithPrincipal(context.Background(), p))
	if !ok || got.Tenant != p.Tenant || got.Token.Reveal() != p.Token.Reveal() {
		t.Fatal("context round trip")
	}
}

// Role resolution on the bearer path: ADMIN_SUBJECTS first and without a
// store read; then the stored role, admin only when it is exactly "admin"
// and the read succeeded; DEFAULT_ROLE never.
func TestBearerRoleResolution(t *testing.T) {
	admin := aclstore.User{Subject: alice, Kind: aclstore.KindHuman, Role: "admin"}
	e := newEnv(t, func(c *Config) { c.DefaultRole = "admin"; c.AdminSubjects = []string{alice} })
	if p, _, _ := e.auth("", bearer(e, t, "valid")); p.Role != RoleAdmin {
		t.Fatal(p.Role)
	}
	if _, r := e.store.counts(); r != 0 {
		t.Fatal("ADMIN_SUBJECTS must not read the store")
	}
	e.store.fail(errDown) // break-glass survives a store outage
	if p, _, _ := e.auth("", bearer(e, t, "valid")); p.Role != RoleAdmin {
		t.Fatal(p.Role)
	}

	for role, want := range map[string]string{"admin": RoleAdmin, "Admin": RoleUser, "user": RoleUser, "": RoleUser, " admin": RoleUser, "researcher": RoleUser} {
		u := admin
		u.Role = role
		e := newEnv(t, func(c *Config) { c.DefaultRole = "admin" }, u)
		if p, status, _ := e.auth("", bearer(e, t, "valid")); status != 200 || p.Role != want {
			t.Errorf("stored role %q: %d %q", role, status, p.Role)
		}
	}
	// no row, DEFAULT_ROLE=admin: still a user
	e = newEnv(t, func(c *Config) { c.DefaultRole = "admin" })
	if p, _, _ := e.auth("", bearer(e, t, "valid")); p.Role != RoleUser {
		t.Fatal("a bearer identity inherited DEFAULT_ROLE")
	}
	// a near miss in ADMIN_SUBJECTS does not match
	e = newEnv(t, func(c *Config) { c.AdminSubjects = []string{"bvbrc:Alice@patricbrc.org", "oidc:alice@patricbrc.org"} })
	if p, _, _ := e.auth("", bearer(e, t, "valid")); p.Role != RoleUser {
		t.Fatal(p.Role)
	}
}

// The stored-role lookup fails CLOSED and is cached; the TTL is the
// demotion lag; a reset voids lookups in flight.
func TestRoleCacheExpiryFailClosedAndReset(t *testing.T) {
	e := newEnv(t, nil, aclstore.User{Subject: alice, Kind: aclstore.KindHuman, Role: "admin"})
	tok := bearer(e, t, "valid")
	role := func() string {
		p, status, d := e.auth("", tok)
		if status != 200 {
			t.Fatalf("%d %s", status, d)
		}
		return p.Role
	}
	for i := 0; i < 5; i++ {
		if role() != RoleAdmin {
			t.Fatal("stored admin")
		}
	}
	if _, n := e.store.counts(); n != 1 {
		t.Fatalf("%d role reads for 5 requests inside the TTL", n)
	}
	e.store.set(aclstore.User{Subject: alice, Kind: aclstore.KindHuman, Role: "user"}) // revoked elsewhere
	e.clock.add(29 * time.Second)
	if role() != RoleAdmin {
		t.Fatal("the cache should still answer inside the TTL")
	}
	e.clock.add(time.Second) // now == expiry: expired (Python: `now < expiry`)
	if role() != RoleUser {
		t.Fatal("a revoked admin outlived the TTL")
	}
	// ResetRoleCache: immediate
	e.store.set(aclstore.User{Subject: alice, Kind: aclstore.KindHuman, Role: "admin"})
	if role() != RoleUser {
		t.Fatal("cached verdict expected")
	}
	e.svc.ResetRoleCache()
	if role() != RoleAdmin {
		t.Fatal("reset did not drop the verdict")
	}

	// store outage: user, the request is served, and the verdict is cached
	e.svc.ResetRoleCache()
	e.store.fail(errDown)
	_, before := e.store.counts()
	for i := 0; i < 3; i++ {
		if role() != RoleUser {
			t.Fatal("a store outage handed out admin")
		}
	}
	if _, after := e.store.counts(); after != before+1 {
		t.Fatalf("%d reads during the outage; the fail-closed verdict is cached like any other", after-before)
	}
	e.store.fail(nil)
	e.clock.add(30 * time.Second)
	if role() != RoleAdmin {
		t.Fatal("recovery")
	}
	logs := e.logs.String()
	if strings.Count(logs, "stored admin-role lookup failed") != 1 || strings.Count(logs, "stored admin-role lookup recovered") != 1 {
		t.Fatalf("want one outage line and one recovery line:\n%s", logs)
	}

	// a lookup in flight across a reset must not re-install its verdict
	e.svc.ResetRoleCache()
	e.store.mu.Lock()
	e.store.block, e.store.entered = make(chan struct{}), make(chan struct{}, 1)
	block := e.store.block
	e.store.mu.Unlock()
	done := make(chan string)
	go func() { done <- role() }()
	<-e.store.entered
	e.store.set(aclstore.User{Subject: alice, Kind: aclstore.KindHuman, Role: "user"}) // the revoke...
	e.svc.ResetRoleCache()                                                             // ...and its flush
	e.store.mu.Lock()
	e.store.block, e.store.entered = nil, nil
	e.store.mu.Unlock()
	close(block)
	<-done
	if role() != RoleUser {
		t.Fatal("a lookup that started before the flush re-installed its stale verdict")
	}

	// TTL 0: no cache at all
	z := newEnv(t, func(c *Config) { c.RoleCacheTTL = 0 }, aclstore.User{Subject: alice, Role: "admin"})
	for i := 0; i < 3; i++ {
		_, _, _ = z.auth("", bearer(z, t, "valid"))
	}
	if _, n := z.store.counts(); n != 3 {
		t.Fatalf("%d reads with the cache off", n)
	}
}

// Disabled service accounts on the key path: 401, cached, the TTL is the
// revocation lag, and only service rows count.
func TestDisabledAccountCacheExpiryAndReset(t *testing.T) {
	e := newEnv(t, nil, svc("svc-a", false), aclstore.User{Subject: "svc-b", Kind: aclstore.KindHuman, Disabled: true})
	status := func(key string) (int, string) { _, s, d := e.auth(key, ""); return s, d }
	for i := 0; i < 4; i++ {
		if s, _ := status(keyA); s != 200 {
			t.Fatal(s)
		}
	}
	if n, _ := e.store.counts(); n != 1 {
		t.Fatalf("%d disabled reads for 4 requests", n)
	}
	if s, _ := status(keyB); s != 200 {
		t.Fatal("a disabled HUMAN row must not refuse a key (only kind=service carries the flag)")
	}
	e.store.set(svc("svc-a", true))
	e.clock.add(29 * time.Second)
	if s, _ := status(keyA); s != 200 {
		t.Fatal("inside the TTL the cached verdict answers")
	}
	e.clock.add(time.Second)
	if s, d := status(keyA); s != 401 || d != AccountDisabled {
		t.Fatalf("after the TTL: %d %q", s, d)
	}
	// re-enabled: the 401 is cached for the TTL too, unless flushed
	e.store.set(svc("svc-a", false))
	if s, _ := status(keyA); s != 401 {
		t.Fatal("cached refusal expected")
	}
	e.svc.ResetDisabledCache()
	if s, _ := status(keyA); s != 200 {
		t.Fatal("reset")
	}
	// an unknown key never reaches the store, and says nothing about accounts
	n0, _ := e.store.counts()
	e.store.set(svc("svc-a", true))
	e.svc.ResetDisabledCache()
	if s, d := status(keyA + "x"); s != 401 || d != MissingKey {
		t.Fatalf("%d %q", s, d)
	}
	if n1, _ := e.store.counts(); n1 != n0 {
		t.Fatal("an unknown key caused a store read")
	}
	// the bearer path is not subject to the service-account flag
	e.store.set(aclstore.User{Subject: alice, Kind: aclstore.KindService, Disabled: true})
	if _, s, _ := e.auth("", bearer(e, t, "valid")); s != 200 {
		t.Fatal(s)
	}
	// TTL 0: every request reads
	z := newEnv(t, func(c *Config) { c.DisabledCacheTTL = 0 })
	for i := 0; i < 3; i++ {
		_, _, _ = z.auth(keyA, "")
	}
	if n, _ := z.store.counts(); n != 3 {
		t.Fatalf("%d reads with the cache off", n)
	}
	// the keyless "default" tenant is checked too
	k := newEnv(t, func(c *Config) { c.APIKeys = settings.NewHidden([]string(nil)) }, svc(DefaultTenant, true))
	if _, s, d := k.auth("", ""); s != 401 || d != AccountDisabled {
		t.Fatalf("%d %q", s, d)
	}
}

// Which store failures fail open and which fail closed on the key path.
func TestDisabledCheckFailurePolicy(t *testing.T) {
	// 1. Verified key, database unreachable: FAIL OPEN (plan 5.4), cached,
	//    one WARNING per outage, one recovery line.
	e := newEnv(t, nil, svc("svc-a", true))
	e.store.fail(errDown)
	for i := 0; i < 3; i++ {
		if p, s, _ := e.auth(keyA, ""); s != 200 || p.Tenant != "svc-a" {
			t.Fatalf("fail-open: %d", s)
		}
	}
	if n, _ := e.store.counts(); n != 1 {
		t.Fatalf("%d reads: the fail-open verdict is cached for the TTL", n)
	}
	e.store.fail(nil)
	if _, s, _ := e.auth(keyA, ""); s != 200 {
		t.Fatal("inside the TTL the fail-open verdict still answers (as in Python)")
	}
	e.clock.add(30 * time.Second)
	if _, s, d := e.auth(keyA, ""); s != 401 || d != AccountDisabled {
		t.Fatalf("after the TTL the revoke is enforced again: %d %q", s, d)
	}
	logs := e.logs.String()
	if strings.Count(logs, "failing open") != 1 || strings.Count(logs, "level=WARN") < 2 || strings.Count(logs, "disabled check recovered") != 1 {
		t.Fatalf("want one fail-open warning and one recovery:\n%s", logs)
	}

	// 2. Verified key, but the database ANSWERED something the reader
	//    refuses to interpret: FAIL CLOSED, 503, not cached.
	for name, err := range map[string]error{
		"decode":    &aclstore.DecodeError{Where: "fake", Table: "users", Key: "svc-a", Column: "disabled", Reason: "NULL"},
		"schema":    &aclstore.SchemaError{Where: "fake", Absent: []string{"users"}},
		"integrity": &aclstore.IntegrityError{Where: "fake", Detail: "two rows"},
		"foreign":   errors.New("an error that does not say the database is unavailable"),
	} {
		e := newEnv(t, nil, svc("svc-a", true))
		e.store.fail(err)
		for i := 0; i < 2; i++ {
			if _, s, d := e.auth(keyA, ""); s != 503 || d != StoreUnavailable {
				t.Fatalf("%s: %d %q", name, s, d)
			}
		}
		if n, _ := e.store.counts(); n != 2 {
			t.Fatalf("%s: a fail-closed answer was cached", name)
		}
		e.store.fail(nil)
		if _, s, d := e.auth(keyA, ""); s != 401 || d != AccountDisabled {
			t.Fatalf("%s: after recovery %d %q", name, s, d)
		}
	}

	// 3. Keyless: no credential was verified, so FAIL CLOSED.
	k := newEnv(t, func(c *Config) { c.APIKeys = settings.NewHidden([]string(nil)) })
	k.store.fail(errDown)
	if _, s, d := k.auth("", ""); s != 503 || d != StoreUnavailable {
		t.Fatalf("keyless: %d %q", s, d)
	}
	k.store.fail(nil)
	if _, s, _ := k.auth("", ""); s != 200 {
		t.Fatal("keyless after recovery")
	}

	// 4. The caller abandons the request during the read: 503 for that
	//    request and NOTHING cached — otherwise the holder of a revoked key
	//    could seed "not disabled" for a TTL by hanging up.
	c := newEnv(t, nil, svc("svc-a", true))
	c.store.mu.Lock()
	c.store.block, c.store.entered = make(chan struct{}), make(chan struct{}, 1)
	c.store.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	res := make(chan int)
	go func() { _, s, _ := c.authCtx(ctx, keyA, ""); res <- s }()
	<-c.store.entered
	cancel()
	if s := <-res; s != 503 {
		t.Fatalf("abandoned request: %d", s)
	}
	c.store.mu.Lock()
	c.store.block, c.store.entered = nil, nil
	c.store.mu.Unlock()
	if _, s, d := c.auth(keyA, ""); s != 401 || d != AccountDisabled {
		t.Fatalf("after an abandoned request the revoked key got %d %q", s, d)
	}
}

// The verified-credential cache in front of the verifier: one signature
// check per credential per TTL, never past the token's own expiry, failures
// never cached, keyed by a digest.
func TestIdentityCacheThroughService(t *testing.T) {
	counter := &countingProvider{}
	e := newEnv(t, func(c *Config) { c.Provider = counter })
	exp := e.clock.now().Add(400 * time.Second)
	counter.set(identity.Identity{Subject: "alice@patricbrc.org", Issuer: "bvbrc", TokenID: "t", ExpiresAt: &exp}, nil)
	ok := func(cred string) int { _, s, _ := e.auth("", cred); return s }
	for i := 0; i < 5; i++ {
		if ok("Bearer cred-1") != 200 || ok("cred-1") != 200 {
			t.Fatal("verified credential refused")
		}
	}
	if counter.n() != 1 {
		t.Fatalf("%d verifications; `Bearer x` and `x` are one credential, verified once", counter.n())
	}
	e.clock.add(300 * time.Second)
	_ = ok("cred-1")
	if counter.n() != 2 {
		t.Fatal("served past IDENTITY_CACHE_TTL_SECONDS")
	}
	e.clock.add(100 * time.Second) // the token's expiry, inside the second TTL
	if s := ok("cred-1"); s != 401 {
		t.Fatalf("an expired token was served from the cache: %d", s)
	}
	counter.set(identity.Identity{}, identity.Invalid("nope"))
	for i := 0; i < 3; i++ {
		if _, s, d := e.auth("", "cred-2"); s != 401 || d != InvalidBearer {
			t.Fatalf("%d %q", s, d)
		}
	}
	counter.set(identity.Identity{}, fmt.Errorf("wrapped: %w", identity.ErrUnavailable))
	if _, s, d := e.auth("", "cred-2"); s != 503 || d != ProviderUnavailable {
		t.Fatalf("%d %q", s, d)
	}
	counter.set(identity.Identity{}, errors.New("a failure of an unknown kind"))
	if _, s, _ := e.auth("", "cred-2"); s != 503 {
		t.Fatalf("an undecidable verification must be 503, never an allow or a 401: %d", s)
	}
	exp2 := e.clock.now().Add(time.Hour)
	counter.set(identity.Identity{Subject: "bob", Issuer: "bvbrc", TokenID: "t2", ExpiresAt: &exp2}, nil)
	if p, s, _ := e.auth("", "cred-2"); s != 200 || p.Tenant != "bvbrc:bob" {
		t.Fatal("a failure was cached")
	}
	// a provider answering a blank issuer or subject is refused, not merged
	counter.set(identity.Identity{Subject: "", Issuer: "bvbrc", ExpiresAt: &exp2}, nil)
	if _, s, d := e.auth("", "cred-3"); s != 401 || d != InvalidBearer {
		t.Fatalf("%d %q", s, d)
	}
	// IDENTITY_CACHE_TTL_SECONDS=0 turns the cache off
	off := newEnv(t, func(c *Config) { c.Provider = counter; c.IdentityCacheTTL = 0 })
	counter.set(identity.Identity{Subject: "bob", Issuer: "bvbrc", TokenID: "t2", ExpiresAt: &exp2}, nil)
	before := counter.n()
	_, _, _ = off.auth("", "cred-9")
	_, _, _ = off.auth("", "cred-9")
	if counter.n() != before+2 {
		t.Fatal("ttl 0 cached")
	}
}

type countingProvider struct {
	mu    sync.Mutex
	calls int
	id    identity.Identity
	err   error
	creds []string
}

func (c *countingProvider) Authenticate(_ context.Context, cred string) (identity.Identity, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	c.creds = append(c.creds, cred)
	return c.id, c.err
}
func (c *countingProvider) n() int { c.mu.Lock(); defer c.mu.Unlock(); return c.calls }
func (c *countingProvider) set(id identity.Identity, err error) {
	c.mu.Lock()
	c.id, c.err = id, err
	c.mu.Unlock()
}

// The signing key is fetched from the pinned URL once and reused; a key
// server outage with nothing cached is 503, and the next request asks again.
func TestSigningKeyFetchThroughService(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.IdentityCacheTTL = 0 })
	e.ks.down.Store(true)
	for i := 0; i < 2; i++ {
		if _, s, d := e.auth("", bearer(e, t, "valid")); s != 503 || d != ProviderUnavailable {
			t.Fatalf("%d %q", s, d)
		}
	}
	if e.ks.hits.Load() != 2 {
		t.Fatalf("%d fetches: an outage is not cached", e.ks.hits.Load())
	}
	e.ks.down.Store(false)
	for i := 0; i < 4; i++ {
		if _, s, _ := e.auth("", bearer(e, t, "valid")); s != 200 {
			t.Fatal(s)
		}
	}
	if e.ks.hits.Load() != 3 {
		t.Fatalf("%d fetches for 4 verifications", e.ks.hits.Load())
	}
	// a token naming an unpinned issuer, or a malformed one, fetches nothing
	for _, name := range []string{"signing_subject_not_in_allowlist", "no_signature_separator", "expired", "missing_signing_subject"} {
		if _, s, d := e.auth("", bearer(e, t, name)); s != 401 || d != InvalidBearer {
			t.Fatalf("%s: %d %q", name, s, d)
		}
	}
	if e.ks.hits.Load() != 3 {
		t.Fatal("a refusal that needs no key fetched one")
	}
}

// upsert_seen: debounced per subject, never able to fail the request, and —
// with writes not enabled, as in this build — asked exactly once per process
// and reported exactly once, at INFO.
func TestSeenWriteIsSkippedQuietly(t *testing.T) {
	e := newEnv(t, nil) // the fake answers aclstore.ErrWritesNotEnabled
	for i := 0; i < 50; i++ {
		for _, name := range []string{"valid", "valid_other_allowlisted_subject", "fields_after_sig_are_ignored"} {
			if _, s, d := e.auth("", bearer(e, t, name)); s != 200 {
				t.Fatalf("%d %s", s, d)
			}
		}
		e.clock.add(301 * time.Second) // past the debounce every time
	}
	e.svc.Drain()
	if calls := e.store.seenCalls(); len(calls) != 1 {
		t.Fatalf("%d UpsertSeen calls; a store without writes is asked once", len(calls))
	}
	logs := e.logs.String()
	if strings.Count(logs, "upsert") != 1 || !strings.Contains(logs, "level=INFO msg=\"user profile upsert is not enabled") {
		t.Fatalf("want exactly one line about the skipped write:\n%s", logs)
	}

	// the real stores of this build behave the same way
	mem := newEnv(t, func(c *Config) { m := aclstore.NewMemory(aclstore.MemoryData{}); c.Store, c.Writer = m, m })
	for i := 0; i < 3; i++ {
		if _, s, _ := mem.auth("", bearer(mem, t, "valid")); s != 200 {
			t.Fatal(s)
		}
		mem.clock.add(301 * time.Second)
	}
	mem.svc.Drain()
	if strings.Count(mem.logs.String(), "upsert") != 1 {
		t.Fatal(mem.logs.String())
	}

	// a store with writes: one write per subject per 300 s, with Python's
	// arguments (subject, issuer, no unverified email, cleaned display name)
	w := newEnv(t, nil)
	w.store.seenErr = nil
	for i := 0; i < 10; i++ {
		_, _, _ = w.auth("", bearer(w, t, "valid"))
	}
	w.clock.add(299 * time.Second)
	_, _, _ = w.auth("", bearer(w, t, "valid"))
	w.svc.Drain()
	if calls := w.store.seenCalls(); len(calls) != 1 || calls[0] != alice+"|bvbrc||alice@patricbrc.org" {
		t.Fatalf("%q", calls)
	}
	w.clock.add(time.Second)
	_, _, _ = w.auth("", bearer(w, t, "valid"))
	w.svc.Drain()
	if len(w.store.seenCalls()) != 2 {
		t.Fatal("no second write after the debounce window")
	}

	// a failing write: the request succeeds; WARNING once, then DEBUG
	f := newEnv(t, nil)
	f.store.seenErr = errDown
	for i := 0; i < 3; i++ {
		if _, s, _ := f.auth("", bearer(f, t, "valid")); s != 200 {
			t.Fatal("a failed profile write failed the request")
		}
		f.svc.Drain()
		f.clock.add(301 * time.Second)
	}
	fl := f.logs.String()
	if strings.Count(fl, "level=WARN msg=\"user profile upsert failed\"") != 1 || strings.Count(fl, "level=DEBUG msg=\"user profile upsert failed\"") != 2 {
		t.Fatalf("%s", fl)
	}
	// no writer at all
	n := newEnv(t, func(c *Config) { c.Writer = nil })
	if _, s, _ := n.auth("", bearer(n, t, "valid")); s != 200 {
		t.Fatal(s)
	}
	if got := cleanStoredText("a\x00b\x1b[31m\x7f" + strings.Repeat("é", 300)); len([]rune(got)) != 256 || strings.ContainsAny(got, "\x00\x1b\x7f") {
		t.Fatalf("cleanStoredText: %d runes", len([]rune(got)))
	}
}

// No key, token, signature or subject reaches a log line, at DEBUG, across
// every path: admitted, refused, outages, startup.
func TestNoSecretInLogs(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.AdminSubjects = []string{alice, "oidc:somebody"}; c.DefaultRole = "researcher" },
		svc("svc-b", true))
	tokens := []string{}
	for _, v := range e.vec.Vectors {
		tokens = append(tokens, v.Token)
	}
	run := func() {
		for _, key := range []string{"", keyA, keyB, keyC, keyA + "x", "unknown-key-zzzz", "k\xe9y"} {
			_, _, _ = e.auth(key, "")
		}
		for _, tok := range tokens {
			_, _, _ = e.auth("", tok)
			_, _, _ = e.auth("", "Bearer "+tok)
			_, _, _ = e.auth(keyA, tok)
		}
	}
	run()
	e.store.fail(errDown)
	e.ks.down.Store(true)
	e.svc.ResetDisabledCache()
	e.svc.ResetRoleCache()
	e.svc.ResetIdentityCache()
	e.clock.add(25 * time.Hour) // the signing key's TTL: the outage is visible
	run()
	e.store.fail(nil)
	e.ks.down.Store(false)
	e.clock.add(31 * time.Second)
	run()
	e.svc.Drain()

	logs := e.logs.String()
	if !strings.Contains(logs, "failing open") || !strings.Contains(logs, "authentication configured") || !strings.Contains(logs, "sha256:") {
		t.Fatalf("the scenario did not produce the lines it should:\n%s", logs)
	}
	secrets := []string{keyA, keyB, keyC, "unknown-key-zzzz", "alice@patricbrc.org", "11111111-2222-3333-4444-555555555555", "somebody"}
	for _, tok := range tokens {
		secrets = append(secrets, tok)
		if i := strings.Index(tok, "|sig="); i >= 0 && len(tok) > i+5+32 {
			secrets = append(secrets, tok[i+5:i+5+32]) // a run of the signature
		}
		if len(tok) > 40 {
			secrets = append(secrets, tok[:40])
		}
	}
	for _, s := range secrets {
		if s != "" && strings.Contains(logs, s) {
			t.Fatalf("a log line contains a key, token, signature or subject (%d bytes of it)", len(s))
		}
	}
	// Refusals are not logged at all. Above DEBUG the lines are startup,
	// outage and recovery lines: a fixed number however many requests ran.
	// (During an outage each affected request repeats the outage line at
	// DEBUG, as Python does.)
	loud := 0
	for _, line := range strings.Split(logs, "\n") {
		if line != "" && !strings.Contains(line, "level=DEBUG") {
			loud++
		}
	}
	if loud > 12 || !strings.Contains(logs, "identity provider unavailable") || !strings.Contains(logs, "identity provider recovered") {
		t.Fatalf("%d lines above DEBUG for a fixed set of events:\n%s", loud, logs)
	}
}

// Everything at once, under -race: keys, tokens, refusals, outages, resets
// and clock steps from many goroutines.
func TestConcurrentAuthentication(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.AdminSubjects = []string{alice} }, svc("svc-b", true))
	valid, expired := bearer(e, t, "valid"), bearer(e, t, "expired")
	var wg sync.WaitGroup
	for g := 0; g < 24; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 150; i++ {
				switch (g + i) % 8 {
				case 0:
					if p, s, _ := e.auth(keyA, ""); s != 200 || p.Tenant != "svc-a" || p.Role != RoleAdmin {
						t.Errorf("key A: %d %+v", s, p)
					}
				case 1:
					if _, s, d := e.auth(keyB, ""); !(s == 401 && d == AccountDisabled) && s != 200 {
						t.Errorf("key B (disabled; open only during the outage): %d %q", s, d)
					}
				case 2:
					if _, s, _ := e.auth(keyA+"x", ""); s != 401 {
						t.Errorf("unknown key: %d", s)
					}
				case 3:
					if p, s, _ := e.auth("", valid); s != 200 || p.Tenant != alice || p.Role != RoleAdmin {
						t.Errorf("bearer: %d %+v", s, p)
					}
				case 4:
					if _, s, _ := e.auth("", expired); s != 401 {
						t.Errorf("expired: %d", s)
					}
				case 5:
					if _, s, _ := e.auth(keyA, valid); s != 400 {
						t.Errorf("both: %d", s)
					}
				case 6:
					if p, s, _ := e.auth(keyC, ""); s != 200 || p.Tenant != DefaultTenant {
						t.Errorf("key C: %d", s)
					}
				case 7:
					switch i % 5 {
					case 0:
						e.svc.ResetDisabledCache()
					case 1:
						e.svc.ResetRoleCache()
					case 2:
						e.svc.ResetIdentityCache()
					case 3:
						e.clock.add(7 * time.Second)
					case 4:
						e.store.fail(errDown)
						e.store.fail(nil)
					}
				}
			}
		}(g)
	}
	wg.Wait()
	e.svc.Drain()
	if e.svc.disabled.len() > 3 || e.svc.roles.len() > 1 {
		t.Fatalf("caches hold %d and %d entries for 3 and 1 subjects", e.svc.disabled.len(), e.svc.roles.len())
	}
}

// The verdict caches and the debounce stay bounded.
func TestCachesAreBounded(t *testing.T) {
	c := newVerdictCache(100)
	for i := 0; i < 1000; i++ {
		_, _, gen := c.get(fmt.Sprint("s", i), time.Duration(i))
		c.put(fmt.Sprint("s", i), true, time.Duration(i), 50, gen)
		if c.len() > 100 {
			t.Fatalf("verdict cache grew to %d", c.len())
		}
	}
	if v, hit, _ := c.get("s999", 1000); !hit || !v {
		t.Fatal("the newest verdict was lost")
	}
	if _, hit, _ := c.get("s999", 999+50); hit {
		t.Fatal("served at its expiry")
	}
	// nothing expired and full: everything is dropped (Python's prune)
	full := newVerdictCache(10)
	for i := 0; i < 11; i++ {
		_, _, gen := full.get(fmt.Sprint(i), 0)
		full.put(fmt.Sprint(i), true, 0, time.Hour, gen)
	}
	if full.len() != 1 {
		t.Fatalf("%d", full.len())
	}
	d := newDebounce(300, 100)
	for i := 0; i < 1000; i++ {
		if !d.should(fmt.Sprint("s", i), time.Duration(i)) {
			t.Fatal("first sight refused")
		}
		if len(d.last) > 100 {
			t.Fatalf("debounce grew to %d", len(d.last))
		}
	}
	if d.should("s999", 1000) || !d.should("s999", 999+300) {
		t.Fatal("debounce window")
	}
}

// Header parsing with Python's exact rules.
func TestBearerCredentialParsing(t *testing.T) {
	for in, want := range map[string]string{
		"":                  "",
		"   ":               "",
		"tok":               "tok",
		"Bearer tok":        "tok",
		"bearer tok":        "tok",
		"BEARER   tok  ":    "tok",
		"Bearer":            "Bearer",
		"Bearer ":           "Bearer",
		"Bearertok":         "Bearertok",
		"Bearer\ttok":       "Bearer\ttok",
		"Bearer Bearer tok": "Bearer tok",
		"Basic abc":         "Basic abc",
		"tok\xa0":           "tok",
		"\x85Bearer tok":    "tok",
		"Bearer\xa0tok":     "Bearer\xa0tok",
		"Bearer \xa0tok":    "tok",
		"\xe9 tok":          "\xe9 tok",
	} {
		if got := bearerCredential(in); got != want {
			t.Errorf("bearerCredential(%q) = %q, want %q", in, got, want)
		}
	}
	if got := latin1ToUTF8("a\xe9\xff"); got != "aéÿ" {
		t.Errorf("latin1ToUTF8: %q", got)
	}
	if pyStrip(" \x1f a  \x1c") != "a" {
		t.Error("pyStrip")
	}
	if NormalizeRole("researcher") != "user" || NormalizeRole("admin") != "admin" || NormalizeRole("Researcher") != "Researcher" {
		t.Error("NormalizeRole")
	}
}

// Startup validation: Python's refusals, plus the Go-only ones.
func TestNewRefusesBadSettings(t *testing.T) {
	base := func() Config {
		return Config{
			APIKeys:          settings.NewHidden([]string{keyA}),
			APIKeyTenants:    settings.NewHidden(map[string]string{keyA: "svc-a"}),
			APIKeyRoles:      settings.NewHidden(map[string]string{keyA: "admin"}),
			DefaultRole:      "user",
			IdentityProvider: "none",
			IssuerAllowlist:  identity.DefaultSigningSubjects,
			Store:            newFakeStore(),
		}
	}
	if _, err := New(base()); err != nil {
		t.Fatal(err)
	}
	bad := map[string]func(*Config){
		"no store":              func(c *Config) { c.Store = nil },
		"provider blank":        func(c *Config) { c.IdentityProvider = "" },
		"provider unknown":      func(c *Config) { c.IdentityProvider = "saml" },
		"provider oidc":         func(c *Config) { c.IdentityProvider = "OIDC" },
		"identity ttl over cap": func(c *Config) { c.IdentityProvider = "bvbrc"; c.IdentityCacheTTL = 301 * time.Second },
		"empty allowlist":       func(c *Config) { c.IdentityProvider = "bvbrc"; c.IssuerAllowlist = nil },
		"allowlist not a url": func(c *Config) {
			c.IdentityProvider = "bvbrc"
			c.IssuerAllowlist = []string{"user.patricbrc.org/public_key"}
		},
		"allowlist userinfo": func(c *Config) {
			c.IdentityProvider = "bvbrc"
			c.IssuerAllowlist = []string{"https://u:pw@user.patricbrc.org/k"}
		},
		"allowlist plain http": func(c *Config) {
			c.IdentityProvider = "bvbrc"
			c.IssuerAllowlist = []string{"http://user.patricbrc.org/public_key"}
		},
		"allowlist file":       func(c *Config) { c.IdentityProvider = "bvbrc"; c.IssuerAllowlist = []string{"file:///etc/key.pem"} },
		"default role removed": func(c *Config) { c.DefaultRole = "engineer" },
		"default role unknown": func(c *Config) { c.DefaultRole = "Admin" },
		"default role blank":   func(c *Config) { c.DefaultRole = "" },
		"key role removed":     func(c *Config) { c.APIKeyRoles = settings.NewHidden(map[string]string{keyA: "manager"}) },
		"key role unknown":     func(c *Config) { c.APIKeyRoles = settings.NewHidden(map[string]string{"not-even-a-key": "root"}) },
		"tenant blank":         func(c *Config) { c.APIKeyTenants = settings.NewHidden(map[string]string{keyA: ""}) },
		"tenant padded":        func(c *Config) { c.APIKeyTenants = settings.NewHidden(map[string]string{keyA: "svc-a "}) },
		"tenant colon, provider on": func(c *Config) {
			c.IdentityProvider = "bvbrc"
			c.APIKeyTenants = settings.NewHidden(map[string]string{keyA: "bvbrc:alice"})
		},
		"tenant colon, provider NONE": func(c *Config) {
			c.IdentityProvider = "NONE"
			c.APIKeyTenants = settings.NewHidden(map[string]string{keyA: "a:b"})
		}, // Python compares the raw value
		"admin subject colon-free":    func(c *Config) { c.AdminSubjects = []string{"svc-a"} },
		"admin subject blank half":    func(c *Config) { c.AdminSubjects = []string{"bvbrc:"} },
		"admin subject padded":        func(c *Config) { c.AdminSubjects = []string{" bvbrc:alice"} },
		"admin subject control char":  func(c *Config) { c.AdminSubjects = []string{"bvbrc:al\x1bice"} },
		"admin subject too long":      func(c *Config) { c.AdminSubjects = []string{"bvbrc:" + strings.Repeat("a", 123)} },
		"role cache ttl over cap":     func(c *Config) { c.RoleCacheTTL = 301 * time.Second },
		"disabled cache ttl over cap": func(c *Config) { c.DisabledCacheTTL = 301 * time.Second },
		"non-ASCII configured key":    func(c *Config) { c.APIKeys = settings.NewHidden([]string{keyA, "clé"}) },
	}
	for name, edit := range bad {
		c := base()
		edit(&c)
		_, err := New(c)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if strings.Contains(err.Error(), keyA) || strings.Contains(err.Error(), "pw@") || strings.Contains(err.Error(), "clé") {
			t.Errorf("%s: the refusal prints a secret: %v", name, err)
		}
	}
	good := map[string]func(*Config){
		"tenant colon, provider none": func(c *Config) { c.APIKeyTenants = settings.NewHidden(map[string]string{keyA: "a:b"}) },
		"provider spelled":            func(c *Config) { c.IdentityProvider = " BvBrC\n" },
		"loopback http issuer": func(c *Config) {
			c.IdentityProvider = "bvbrc"
			c.IssuerAllowlist = []string{"http://127.0.0.1:8080/public_key"}
		},
		"ttls at the cap": func(c *Config) {
			c.IdentityProvider = "bvbrc"
			c.IdentityCacheTTL, c.RoleCacheTTL, c.DisabledCacheTTL = ttlCap, ttlCap, ttlCap
		},
		"negative ttls":                 func(c *Config) { c.RoleCacheTTL, c.DisabledCacheTTL = -time.Second, -time.Second },
		"researcher":                    func(c *Config) { c.DefaultRole = "researcher" },
		"admin subject 128, inert":      func(c *Config) { c.AdminSubjects = []string{"oidc:" + strings.Repeat("a", 123)} },
		"identity ttl ignored when off": func(c *Config) { c.IdentityCacheTTL = time.Hour; c.IssuerAllowlist = nil },
	}
	for name, edit := range good {
		c := base()
		edit(&c)
		if _, err := New(c); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestConfigFromSettings(t *testing.T) {
	s, probs := settings.Load(map[string]string{
		"API_KEYS": `["` + keyA + `"]`, "API_KEY_TENANTS": `{"` + keyA + `":"svc-a"}`, "API_KEY_ROLES": `{"` + keyA + `":"admin"}`,
		"DEFAULT_ROLE": "researcher", "ADMIN_SUBJECTS": "bvbrc:alice@patricbrc.org, bvbrc:bob", "IDENTITY_PROVIDER": "bvbrc",
		"IDENTITY_CACHE_TTL_SECONDS": "120", "IDENTITY_KEY_CACHE_TTL_SECONDS": "3600", "IDENTITY_HTTP_TIMEOUT_SECONDS": "2.5",
		"SERVICE_ACCOUNT_DISABLED_CACHE_TTL_SECONDS": "10", "ADMIN_ROLE_CACHE_TTL_SECONDS": "0",
	})
	if len(probs) > 0 {
		t.Fatal(probs)
	}
	c := ConfigFromSettings(s)
	if c.DefaultRole != "researcher" || len(c.AdminSubjects) != 2 || c.IdentityProvider != "bvbrc" || len(c.IssuerAllowlist) != 4 ||
		c.IdentityCacheTTL != 120*time.Second || c.KeyCacheTTL != time.Hour || c.HTTPTimeout != 2500*time.Millisecond ||
		c.DisabledCacheTTL != 10*time.Second || c.RoleCacheTTL != 0 || len(c.APIKeys.Reveal()) != 1 {
		t.Fatalf("%+v", c)
	}
	if text := fmt.Sprintf("%+v %#v", c, c); strings.Contains(text, keyA) {
		t.Fatal("a printed Config shows a key")
	}
	c.Store = newFakeStore()
	svc, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	if p, err := svc.Authenticate(request(context.Background(), keyA, "")); err != nil || p.Tenant != "svc-a" || p.Role != RoleAdmin {
		t.Fatalf("%+v %v", p, err)
	}
	// the defaults build too (keyless, provider none)
	d, _ := settings.Load(map[string]string{})
	dc := ConfigFromSettings(d)
	dc.Store = newFakeStore()
	if _, err := New(dc); err != nil {
		t.Fatal(err)
	}
}
