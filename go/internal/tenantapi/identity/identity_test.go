package identity

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1" //nolint:gosec // the scheme under test
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The tenant-policy half of the shared BV-BRC replay table. The control
// plane replays the same file through its aliases (internal/ctl/auth), Python
// through python/tests/unit/test_identity_bvbrc_vectors.py.

const fixtureDir = "../../../../contracts/fixtures/identity/bvbrc"

type vectorFile struct {
	SigningSubjectURL string   `json:"signing_subject_url"`
	Allowlist         []string `json:"allowlist"`
	Now               int64    `json:"now"`
	Vectors           []struct {
		Name      string   `json:"name"`
		Token     string   `json:"token"`
		Allowlist []string `json:"allowlist"`
		Now       *int64   `json:"now"`
		Expect    struct {
			OK              bool   `json:"ok"`
			Subject         string `json:"subject"`
			TokenID         string `json:"token_id"`
			ExpiresAt       *int64 `json:"expires_at"`
			ErrorKind       string `json:"error_kind"`
			ReasonSubstring string `json:"reason_substring"`
		} `json:"expect"`
	} `json:"vectors"`
	KeyServerVariants []struct {
		Name          string `json:"name"`
		Body          string `json:"body"`
		ExpectParseOK bool   `json:"expect_parse_ok"`
	} `json:"key_server_variants"`
}

func readFixture(t testing.TB, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(fixtureDir, name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func loadVectors(t testing.TB) vectorFile {
	t.Helper()
	var vf vectorFile
	if err := json.Unmarshal(readFixture(t, "vectors.json"), &vf); err != nil {
		t.Fatal(err)
	}
	if len(vf.Vectors) == 0 {
		t.Fatal("no vectors")
	}
	return vf
}

func (vf vectorFile) token(t testing.TB, name string) string {
	t.Helper()
	for _, v := range vf.Vectors {
		if v.Name == name {
			return v.Token
		}
	}
	t.Fatalf("no vector %q", name)
	return ""
}

func privateKey(t testing.TB, file string) *rsa.PrivateKey {
	t.Helper()
	block, _ := pem.Decode(readFixture(t, file))
	if block == nil {
		t.Fatal("no PEM in " + file)
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return k.(*rsa.PrivateKey)
}

func publicPEM(t testing.TB, k *rsa.PrivateKey) string {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

// sign builds a token for payload with the committed TEST-ONLY key.
func sign(t testing.TB, k *rsa.PrivateKey, payload string) string {
	t.Helper()
	sum := sha1.Sum([]byte(payload)) //nolint:gosec
	sig, err := rsa.SignPKCS1v15(rand.Reader, k, crypto.SHA1, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return payload + "|sig=" + hex.EncodeToString(sig)
}

func payload(un, subject string, expiry any) string {
	return fmt.Sprintf("un=%s|tokenid=tid-1|expiry=%v|client_id=%s|token_type=Bearer|realm=patricbrc.org|SigningSubject=%s", un, expiry, un, subject)
}

// keyServer is an httptest key server that counts its hits and can be told
// to fail, redirect or change its body.
type keyServer struct {
	*httptest.Server
	hits   atomic.Int64
	mu     sync.Mutex
	body   []byte
	status int
	redir  string
}

func newKeyServer(t testing.TB, body []byte) *keyServer {
	ks := &keyServer{body: body, status: 200}
	ks.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ks.hits.Add(1)
		ks.mu.Lock()
		body, status, redir := ks.body, ks.status, ks.redir
		ks.mu.Unlock()
		if redir != "" {
			http.Redirect(w, r, redir, http.StatusFound)
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(ks.Close)
	return ks
}

func (ks *keyServer) set(body []byte, status int, redir string) {
	ks.mu.Lock()
	ks.body, ks.status, ks.redir = body, status, redir
	ks.mu.Unlock()
}

// via routes every (allowlisted) URL to the test key server through the
// production HTTP fetch, so the replay exercises the real client.
func via(ks *keyServer) FetchFunc {
	f := httpFetch(5 * time.Second)
	return func(ctx context.Context, _ string) ([]byte, error) { return f(ctx, ks.URL+"/public_key") }
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func TestTenantPolicyVectorsReplay(t *testing.T) {
	vf := loadVectors(t)
	ks := newKeyServer(t, readFixture(t, "public_key.json"))
	for _, vec := range vf.Vectors {
		t.Run(vec.Name, func(t *testing.T) {
			allow, now := vf.Allowlist, vf.Now
			if vec.Allowlist != nil {
				allow = vec.Allowlist
			}
			if vec.Now != nil {
				now = *vec.Now
			}
			v, err := New(Options{Allowlist: allow, Now: func() time.Time { return time.Unix(now, 0) }, Fetch: via(ks)})
			if err != nil {
				t.Fatal(err)
			}
			id, err := v.Authenticate(context.Background(), vec.Token)
			if vec.Expect.OK {
				if err != nil {
					t.Fatalf("want success, got %v", err)
				}
				if id.Subject != vec.Expect.Subject || id.TokenID != vec.Expect.TokenID || id.Issuer != Issuer ||
					id.DisplayName != vec.Expect.Subject || id.ExpiresAt == nil || id.ExpiresAt.Unix() != *vec.Expect.ExpiresAt {
					t.Fatalf("identity %+v", id)
				}
				return
			}
			want := ErrInvalid
			if vec.Expect.ErrorKind == "unavailable" {
				want = ErrUnavailable
			}
			if !errors.Is(err, want) || !strings.Contains(err.Error(), vec.Expect.ReasonSubstring) {
				t.Fatalf("got %v, want %s containing %q", err, vec.Expect.ErrorKind, vec.Expect.ReasonSubstring)
			}
		})
	}
	for _, kv := range vf.KeyServerVariants {
		t.Run("keyserver/"+kv.Name, func(t *testing.T) {
			ks := newKeyServer(t, []byte(kv.Body))
			v, _ := New(Options{Allowlist: vf.Allowlist, Now: func() time.Time { return time.Unix(vf.Now, 0) }, Fetch: via(ks)})
			_, err := v.Authenticate(context.Background(), vf.token(t, "valid"))
			if kv.ExpectParseOK != (err == nil) {
				t.Fatalf("parse ok = %v, err = %v", kv.ExpectParseOK, err)
			}
			if err != nil && !errors.Is(err, ErrUnavailable) {
				t.Fatalf("an unusable key-server body must be unavailable, got %v", err)
			}
		})
	}
}

// own returns a verifier whose allowlist is the test key server itself, so
// the default client (no Fetch override) is what fetches.
func own(t *testing.T, ks *keyServer, c *clock, opts Options) *Verifier {
	t.Helper()
	opts.Allowlist = []string{ks.URL + "/public_key"}
	opts.Now = c.now
	v, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func pubBody(t testing.TB, k *rsa.PrivateKey) []byte {
	b, _ := json.Marshal(map[string]string{"pubkey": publicPEM(t, k)})
	return b
}

// Python's key cache: reused for KeyTTL, then refetched; a failed refetch is
// unavailable (NO stale key, unlike the control plane), and nothing negative
// is cached: the next request fetches again and succeeds once the server is
// back.
func TestTenantPolicyKeyCacheAndOutage(t *testing.T) {
	k := privateKey(t, "test-signing-key.pem")
	ks := newKeyServer(t, pubBody(t, k))
	c := &clock{t: time.Unix(1757548800, 0)}
	v := own(t, ks, c, Options{KeyTTL: time.Hour})
	tok := sign(t, k, payload("alice@patricbrc.org", ks.URL+"/public_key", 4102444800))
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if _, err := v.Authenticate(ctx, tok); err != nil {
			t.Fatal(err)
		}
	}
	if n := ks.hits.Load(); n != 1 {
		t.Fatalf("%d fetches for 3 verifications inside the TTL", n)
	}
	c.add(time.Hour) // now - fetched == TTL: no longer fresh (Python: `<`)
	ks.set(nil, 500, "")
	for i := 0; i < 2; i++ {
		if _, err := v.Authenticate(ctx, tok); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("past the TTL with the key server down: %v", err)
		}
	}
	if n := ks.hits.Load(); n != 3 {
		t.Fatalf("%d fetches: each attempt past the TTL must ask again (no negative cache)", n)
	}
	ks.set(pubBody(t, k), 200, "")
	if _, err := v.Authenticate(ctx, tok); err != nil {
		t.Fatalf("server back: %v", err)
	}
	// nothing cached at all and the server down: unavailable, never invalid
	ks2 := newKeyServer(t, nil)
	ks2.set(nil, 503, "")
	v2 := own(t, ks2, c, Options{})
	tok2 := sign(t, k, payload("alice@patricbrc.org", ks2.URL+"/public_key", 4102444800))
	if _, err := v2.Authenticate(ctx, tok2); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
}

// A bad signature triggers one rate-limited refetch (rotation). Inside the
// limit: 401 without a fetch. Outside it with the server down: unavailable,
// as bvbrc.py's _verify propagates _refresh_key's failure.
func TestTenantPolicyRotationAndRefetchLimit(t *testing.T) {
	old := privateKey(t, "test-signing-key.pem")
	rolled := privateKey(t, "test-wrong-key.pem")
	ks := newKeyServer(t, pubBody(t, old))
	c := &clock{t: time.Unix(1757548800, 0)}
	v := own(t, ks, c, Options{})
	url := ks.URL + "/public_key"
	good := sign(t, old, payload("a@x", url, 4102444800))
	next := sign(t, rolled, payload("a@x", url, 4102444800))
	ctx := context.Background()
	if _, err := v.Authenticate(ctx, good); err != nil {
		t.Fatal(err)
	}
	ks.set(pubBody(t, rolled), 200, "")
	if _, err := v.Authenticate(ctx, next); !errors.Is(err, ErrInvalid) {
		t.Fatalf("inside the refetch limit: %v", err)
	}
	if n := ks.hits.Load(); n != 1 {
		t.Fatalf("%d fetches: a bad signature inside the limit must not fetch", n)
	}
	c.add(61 * time.Second)
	ks.set(nil, 500, "")
	if _, err := v.Authenticate(ctx, next); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("refetch failed: want unavailable, got %v", err)
	}
	if _, err := v.Authenticate(ctx, good); err != nil {
		t.Fatalf("the cached key still verifies inside its TTL: %v", err)
	}
	ks.set(pubBody(t, rolled), 200, "")
	if _, err := v.Authenticate(ctx, next); err != nil {
		t.Fatalf("after rotation: %v", err)
	}
	if _, err := v.Authenticate(ctx, good); !errors.Is(err, ErrInvalid) {
		t.Fatalf("the old key's token after rotation: %v", err)
	}
}

// The default client: no redirects (a 302 out of the allowlist would undo
// the pinning), only 200, a bounded body.
func TestKeyFetchClientIsBounded(t *testing.T) {
	k := privateKey(t, "test-signing-key.pem")
	target := newKeyServer(t, pubBody(t, k))
	ks := newKeyServer(t, nil)
	c := &clock{t: time.Unix(1757548800, 0)}
	tok := sign(t, k, payload("a@x", ks.URL+"/public_key", 4102444800))
	ctx := context.Background()

	ks.set(nil, 200, target.URL+"/public_key")
	if _, err := own(t, ks, c, Options{}).Authenticate(ctx, tok); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("redirect: %v", err)
	}
	if target.hits.Load() != 0 {
		t.Fatal("the redirect was followed")
	}
	ks.set(pubBody(t, k), 201, "")
	if _, err := own(t, ks, c, Options{}).Authenticate(ctx, tok); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("non-200: %v", err)
	}
	big := append(pubBody(t, k)[:len(pubBody(t, k))-2], []byte(strings.Repeat(" ", 2<<20)+`"}`)...)
	ks.set(big, 200, "")
	if _, err := own(t, ks, c, Options{}).Authenticate(ctx, tok); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("oversized body: %v", err)
	}
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer slow.Close()
	v, _ := New(Options{Allowlist: []string{slow.URL}, Now: c.now, Timeout: 50 * time.Millisecond})
	start := time.Now()
	if _, err := v.Authenticate(ctx, sign(t, k, payload("a@x", slow.URL, 4102444800))); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("timeout: %v", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("the fetch was not bounded by Timeout")
	}
}

// A token whose SigningSubject is not pinned causes no outbound call.
func TestUnpinnedIssuerNeverFetches(t *testing.T) {
	k := privateKey(t, "test-signing-key.pem")
	evil := newKeyServer(t, pubBody(t, k))
	c := &clock{t: time.Unix(1757548800, 0)}
	v, _ := New(Options{Now: c.now}) // the four default subjects
	_, err := v.Authenticate(context.Background(), sign(t, k, payload("root@x", evil.URL+"/public_key", 4102444800)))
	if !errors.Is(err, ErrInvalid) || evil.hits.Load() != 0 {
		t.Fatalf("%v, %d hits", err, evil.hits.Load())
	}
}

// Expiry grammar under the tenant policy is never wider than Python's.
func TestTenantPolicyExpiryGrammar(t *testing.T) {
	for raw, ok := range map[string]bool{
		"4102444800": true, "4102444800.9": true, "4.1024448e9": true,
		"0x1p31": false, "0X1p40": false, "inf": false, "Infinity": false, "nan": false,
		"1e400": false, "1e300": false, "-1e300": false, "": false, " 4102444800": false, "4_102_444_800": false,
	} {
		_, err := expiry(map[string]string{"expiry": raw}, PolicyTenant)
		if ok != (err == nil) {
			t.Errorf("expiry=%q: ok=%v err=%v", raw, ok, err)
		}
		if err != nil && !errors.Is(err, ErrInvalid) {
			t.Errorf("expiry=%q: %v", raw, err)
		}
	}
	if _, err := expiry(map[string]string{"expiry": "0x1p4"}, PolicyControlPlane); err != nil {
		t.Errorf("the control plane's grammar is unchanged: %v", err)
	}
}

// Concurrent first uses share one outbound fetch; run under -race.
func TestTenantPolicyConcurrentFetchIsShared(t *testing.T) {
	k := privateKey(t, "test-signing-key.pem")
	release := make(chan struct{})
	var hits atomic.Int64
	body := pubBody(t, k)
	c := &clock{t: time.Unix(1757548800, 0)}
	v, _ := New(Options{Allowlist: []string{"https://ks.test/public_key"}, Now: c.now,
		Fetch: func(context.Context, string) ([]byte, error) { hits.Add(1); <-release; return body, nil }})
	tok := sign(t, k, payload("a@x", "https://ks.test/public_key", 4102444800))
	var wg sync.WaitGroup
	errs := make(chan error, 32)
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, err := v.Authenticate(context.Background(), tok); errs <- err }()
	}
	deadline := time.Now().Add(5 * time.Second)
	for hits.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("%d outbound fetches for 32 concurrent first uses", n)
	}
	// a waiter whose own request ends stops waiting, and is not an allow
	block := make(chan struct{})
	defer close(block)
	v2, _ := New(Options{Allowlist: []string{"https://ks.test/public_key"}, Now: c.now,
		Fetch: func(context.Context, string) ([]byte, error) { <-block; return body, nil }})
	go func() { _, _ = v2.Authenticate(context.Background(), tok) }()
	time.Sleep(20 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := v2.Authenticate(ctx, tok); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("cancelled waiter: %v", err)
	}
}

// --- Cache -----------------------------------------------------------------

type countingAuth struct {
	mu    sync.Mutex
	calls int
	id    Identity
	err   error
}

func (a *countingAuth) Authenticate(context.Context, string) (Identity, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls++
	return a.id, a.err
}
func (a *countingAuth) n() int { a.mu.Lock(); defer a.mu.Unlock(); return a.calls }
func (a *countingAuth) set(id Identity, err error) {
	a.mu.Lock()
	a.id, a.err = id, err
	a.mu.Unlock()
}

func at(c *clock, d time.Duration) *time.Time { t := c.now().Add(d); return &t }

func TestCacheExpiryWithInjectedClock(t *testing.T) {
	c := &clock{t: time.Unix(1757548800, 0)}
	inner := &countingAuth{id: Identity{Subject: "a", Issuer: Issuer, TokenID: "t", ExpiresAt: at(c, time.Hour)}}
	cache := NewCache(inner, DefaultCacheTTL, DefaultCacheMax, c.now)
	ctx := context.Background()
	get := func(cred string) error { _, err := cache.Authenticate(ctx, cred); return err }
	for i := 0; i < 5; i++ {
		if err := get("cred-1"); err != nil {
			t.Fatal(err)
		}
	}
	if inner.n() != 1 {
		t.Fatalf("%d verifications for 5 hits", inner.n())
	}
	c.add(299 * time.Second)
	_ = get("cred-1")
	if inner.n() != 1 {
		t.Fatal("expired before the TTL")
	}
	c.add(time.Second) // good_until == now: not `>` any more
	_ = get("cred-1")
	if inner.n() != 2 {
		t.Fatal("served past the TTL")
	}

	// the token's own expiry caps the entry, and an expired identity is
	// never returned from the cache or from a verification
	inner.set(Identity{Subject: "a", ExpiresAt: at(c, 10*time.Second)}, nil)
	_ = get("cred-2")
	c.add(9 * time.Second)
	_ = get("cred-2")
	if inner.n() != 3 {
		t.Fatal("entry dropped before the token expired")
	}
	c.add(time.Second)
	if err := get("cred-2"); !errors.Is(err, ErrInvalid) || inner.n() != 4 {
		t.Fatalf("at the token's expiry: %v after %d verifications", err, inner.n())
	}

	// failures are never cached: not a refusal, not an outage
	inner.set(Identity{}, invalid("no"))
	_, _ = get("cred-3"), get("cred-3")
	inner.set(Identity{}, unavailable("down"))
	_, _ = get("cred-3"), get("cred-3")
	if inner.n() != 8 || cache.Len() != 1 {
		t.Fatalf("%d verifications, %d entries", inner.n(), cache.Len())
	}
	inner.set(Identity{Subject: "a", ExpiresAt: at(c, time.Hour)}, nil)
	if err := get("cred-3"); err != nil {
		t.Fatalf("a failure was remembered: %v", err)
	}

	// ttl <= 0: no caching at all
	off := NewCache(inner, 0, 10, c.now)
	before := inner.n()
	_, _ = off.Authenticate(ctx, "x")
	_, _ = off.Authenticate(ctx, "x")
	if inner.n() != before+2 || off.Len() != 0 {
		t.Fatal("ttl 0 cached")
	}
	cache.Clear()
	if cache.Len() != 0 {
		t.Fatal("Clear")
	}
}

func TestCacheIsBoundedLRU(t *testing.T) {
	c := &clock{t: time.Unix(1757548800, 0)}
	inner := &countingAuth{id: Identity{Subject: "a", ExpiresAt: at(c, time.Hour)}}
	cache := NewCache(inner, time.Minute, 3, c.now)
	ctx := context.Background()
	for _, cred := range []string{"a", "b", "c", "a", "d"} { // "b" is the least recently used
		_, _ = cache.Authenticate(ctx, cred)
	}
	if cache.Len() != 3 || inner.n() != 4 {
		t.Fatalf("%d entries, %d verifications", cache.Len(), inner.n())
	}
	_, _ = cache.Authenticate(ctx, "a")
	_, _ = cache.Authenticate(ctx, "c")
	if inner.n() != 4 {
		t.Fatal("a recently used entry was evicted")
	}
	_, _ = cache.Authenticate(ctx, "b")
	if inner.n() != 5 {
		t.Fatal("the least recently used entry was kept")
	}
}

// The cache key is a digest: no field of the cache can hold a credential.
func TestCacheKeyIsADigest(t *testing.T) {
	kt := reflect.TypeOf(Cache{}.entries).Key()
	if kt.Kind() != reflect.Array || kt.Len() != 32 || kt.Elem().Kind() != reflect.Uint8 {
		t.Fatalf("cache key type %v", kt)
	}
	et := reflect.TypeOf(cacheEntry{})
	for i := 0; i < et.NumField(); i++ {
		if f := et.Field(i); f.Type.Kind() == reflect.String {
			t.Fatalf("cacheEntry.%s is a string: an entry must not be able to hold the credential", f.Name)
		}
	}
}

func TestCacheConcurrent(t *testing.T) {
	c := &clock{t: time.Unix(1757548800, 0)}
	inner := &countingAuth{id: Identity{Subject: "a", ExpiresAt: at(c, time.Hour)}}
	cache := NewCache(inner, time.Minute, 8, c.now)
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				if _, err := cache.Authenticate(context.Background(), fmt.Sprint("cred-", (g+i)%20)); err != nil {
					t.Error(err)
					return
				}
				if i%50 == 0 {
					c.add(time.Second)
				}
				if i == 100 && g == 0 {
					cache.Clear()
				}
			}
		}(g)
	}
	wg.Wait()
	if cache.Len() > 8 {
		t.Fatalf("%d entries over a bound of 8", cache.Len())
	}
}
