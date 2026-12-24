package authn

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1" //nolint:gosec // the BV-BRC scheme
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/aclstore"
)

const fixtureDir = "../../../../contracts/fixtures/identity/bvbrc"

func readFixture(t testing.TB, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(fixtureDir, name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type vectors struct {
	SigningSubjectURL string   `json:"signing_subject_url"`
	Allowlist         []string `json:"allowlist"`
	Now               int64    `json:"now"`
	Vectors           []struct {
		Name  string `json:"name"`
		Token string `json:"token"`
	} `json:"vectors"`
}

func loadVectors(t testing.TB) vectors {
	t.Helper()
	var v vectors
	if err := json.Unmarshal(readFixture(t, "vectors.json"), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func (v vectors) token(t testing.TB, name string) string {
	t.Helper()
	for _, x := range v.Vectors {
		if x.Name == name {
			return x.Token
		}
	}
	t.Fatalf("no vector %q", name)
	return ""
}

func signingKey(t testing.TB) *rsa.PrivateKey {
	t.Helper()
	block, _ := pem.Decode(readFixture(t, "test-signing-key.pem"))
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return k.(*rsa.PrivateKey)
}

// signToken signs payload with the committed TEST-ONLY key.
func signToken(t testing.TB, k *rsa.PrivateKey, payload string) string {
	t.Helper()
	sum := sha1.Sum([]byte(payload)) //nolint:gosec
	sig, err := rsa.SignPKCS1v15(rand.Reader, k, crypto.SHA1, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return payload + "|sig=" + hex.EncodeToString(sig)
}

// keyServer is an httptest BV-BRC key server serving the committed test
// public key; every allowlisted URL is routed to it.
type keyServer struct {
	srv  *httptest.Server
	hits atomic.Int64
	down atomic.Bool
}

func newKeyServer(t testing.TB) *keyServer {
	body := readFixture(t, "public_key.json")
	ks := &keyServer{}
	ks.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		ks.hits.Add(1)
		if ks.down.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(ks.srv.Close)
	return ks
}

func (ks *keyServer) fetch(ctx context.Context, _ string) ([]byte, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ks.srv.URL+"/public_key", nil)
	resp, err := ks.srv.Client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("key server answered " + resp.Status)
	}
	var b bytes.Buffer
	_, err = b.ReadFrom(resp.Body)
	return b.Bytes(), err
}

// testClock is a wall clock and a monotonic clock that move together.
type testClock struct {
	mu    sync.Mutex
	start time.Time
	t     time.Time
}

func newClock(unix int64) *testClock {
	t := time.Unix(unix, 0)
	return &testClock{start: t, t: t}
}
func (c *testClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *testClock) mono() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t.Sub(c.start)
}
func (c *testClock) add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

// fakeStore is an ACL store whose users can change and that can fail, block
// or count. Only the two lookups authentication makes are implemented.
type fakeStore struct {
	aclstore.Reader // nil: any other lookup panics, as it should here
	mu              sync.Mutex
	users           map[string]aclstore.User
	err             error
	block           chan struct{} // when set, a lookup waits for it (or ctx)
	entered         chan struct{} // when set, receives once per lookup started
	disabledCalls   int
	roleCalls       int
	seen            []string
	seenErr         error
}

func newFakeStore(users ...aclstore.User) *fakeStore {
	s := &fakeStore{users: map[string]aclstore.User{}, seenErr: aclstore.ErrWritesNotEnabled}
	for _, u := range users {
		s.users[u.Subject] = u
	}
	return s
}

func (s *fakeStore) set(u aclstore.User) { s.mu.Lock(); s.users[u.Subject] = u; s.mu.Unlock() }
func (s *fakeStore) fail(err error)      { s.mu.Lock(); s.err = err; s.mu.Unlock() }
func (s *fakeStore) counts() (disabled, role int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.disabledCalls, s.roleCalls
}

func (s *fakeStore) lookup(ctx context.Context, subject string, count *int) (aclstore.User, bool, error) {
	s.mu.Lock()
	*count++
	block, entered, err := s.block, s.entered, s.err
	u, ok := s.users[subject]
	s.mu.Unlock()
	if entered != nil {
		entered <- struct{}{}
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return aclstore.User{}, false, &aclstore.UnavailableError{Source: "fake", Op: "query", Err: ctx.Err()}
		}
	}
	if err != nil {
		return aclstore.User{}, false, err
	}
	return u, ok, nil
}

func (s *fakeStore) ServiceAccountDisabled(ctx context.Context, subject string) (bool, error) {
	u, ok, err := s.lookup(ctx, subject, &s.disabledCalls)
	if err != nil {
		return true, err // the real stores answer (true, err)
	}
	return ok && u.IsService() && !u.Enabled(), nil
}

func (s *fakeStore) StoredRoleIsAdmin(ctx context.Context, subject string) (bool, error) {
	u, ok, err := s.lookup(ctx, subject, &s.roleCalls)
	if err != nil {
		return false, err
	}
	return ok && u.IsAdmin(), nil
}

func (s *fakeStore) UpsertSeen(_ context.Context, subject, issuer, email, displayName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen = append(s.seen, subject+"|"+issuer+"|"+email+"|"+displayName)
	return s.seenErr
}

func (s *fakeStore) seenCalls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.seen...)
}

var errDown = &aclstore.UnavailableError{Source: "fake", Op: "open", Err: errors.New("unable to open database file")}

// syncBuf collects log output.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func debugLogger(w *syncBuf) *slog.Logger {
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// Placeholder keys of the hand-written tests.
const (
	keyA = "unit-key-alpha-0000000001"
	keyB = "unit-key-bravo-0000000002"
	keyC = "unit-key-charlie-00000003"
)

const alice = "bvbrc:alice@patricbrc.org"

// env is a wired Service with its fakes.
type env struct {
	svc   *Service
	store *fakeStore
	ks    *keyServer
	clock *testClock
	logs  *syncBuf
	vec   vectors
}

// newEnv builds a keyed Service (A: svc-a/admin, B: svc-b/researcher, C
// unmapped) with the BV-BRC provider on, and lets edit change the Config.
func newEnv(t testing.TB, edit func(*Config), users ...aclstore.User) *env {
	t.Helper()
	e := &env{store: newFakeStore(users...), ks: newKeyServer(t), logs: &syncBuf{}, vec: loadVectors(t)}
	e.clock = newClock(e.vec.Now)
	cfg := Config{
		APIKeys:          settings.NewHidden([]string{keyA, keyB, keyC}),
		APIKeyTenants:    settings.NewHidden(map[string]string{keyA: "svc-a", keyB: "svc-b"}),
		APIKeyRoles:      settings.NewHidden(map[string]string{keyA: "admin", keyB: "researcher"}),
		DefaultRole:      "user",
		IdentityProvider: "bvbrc",
		IssuerAllowlist:  e.vec.Allowlist,
		IdentityCacheTTL: 300 * time.Second,
		KeyCacheTTL:      24 * time.Hour,
		DisabledCacheTTL: 30 * time.Second,
		RoleCacheTTL:     30 * time.Second,
		Store:            e.store,
		Writer:           e.store,
		Logger:           debugLogger(e.logs),
		Now:              e.clock.now,
		Mono:             e.clock.mono,
		Fetch:            e.ks.fetch,
	}
	if edit != nil {
		edit(&cfg)
	}
	svc, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	e.svc = svc
	return e
}

func request(ctx context.Context, apiKey, authorization string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/v1/version", nil).WithContext(ctx)
	if apiKey != "" {
		r.Header["X-Api-Key"] = []string{apiKey}
	}
	if authorization != "" {
		r.Header["Authorization"] = []string{authorization}
	}
	return r
}

// auth runs one authentication and returns the principal, the status (200
// when admitted) and the refusal detail.
func (e *env) auth(apiKey, authorization string) (Principal, int, string) {
	return e.authCtx(context.Background(), apiKey, authorization)
}

func (e *env) authCtx(ctx context.Context, apiKey, authorization string) (Principal, int, string) {
	p, err := e.svc.Authenticate(request(ctx, apiKey, authorization))
	if err == nil {
		return p, http.StatusOK, ""
	}
	var ae *Error
	if !errors.As(err, &ae) {
		return Principal{}, -1, err.Error()
	}
	return Principal{}, ae.Status, ae.Detail
}

func svc(subject string, disabled bool) aclstore.User {
	return aclstore.User{Subject: subject, Kind: aclstore.KindService, Disabled: disabled}
}
