package rerank

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// stub is a reranker endpoint whose answer the test sets per call.
type stub struct {
	srv   *httptest.Server
	mu    sync.Mutex
	calls map[string]int
	code  map[string]int // path prefix -> status (200 = a valid answer)
	block chan struct{}  // when set, /router waits on it or the request context
}

func newStub(t *testing.T) *stub {
	s := &stub{calls: map[string]int{}, code: map[string]int{"/router": 200, "/side": 200}}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := "/" + strings.Split(r.URL.Path, "/")[1]
		s.mu.Lock()
		s.calls[p]++
		code, block := s.code[p], s.block
		s.mu.Unlock()
		if block != nil && p == "/router" {
			select {
			case <-block:
			case <-r.Context().Done():
				return
			}
		}
		if code != 200 {
			w.WriteHeader(code)
			fmt.Fprint(w, `{"error":{"type":"x","message":"m"}}`)
			return
		}
		if p == "/router" {
			fmt.Fprint(w, `{"results":[{"index":1,"relevance_score":0.9},{"index":0,"relevance_score":0.1}]}`)
		} else {
			fmt.Fprint(w, `{"scores":[0.8,0.2],"indices":[0,1]}`)
		}
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *stub) set(p string, code int) { s.mu.Lock(); s.code[p] = code; s.mu.Unlock() }
func (s *stub) n(p string) int         { s.mu.Lock(); defer s.mu.Unlock(); return s.calls[p] }

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *fakeClock) Add(d time.Duration) { c.mu.Lock(); c.now = c.now.Add(d); c.mu.Unlock() }
func newClock() *fakeClock               { return &fakeClock{now: time.Unix(1000, 0)} }
func mustVLLM(t *testing.T, c VLLMConfig) *VLLM {
	v, err := NewVLLM(c)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func newChain(t *testing.T, s *stub, clock *fakeClock, sl SleepFunc) *Chain {
	return &Chain{
		Primary:   mustVLLM(t, VLLMConfig{BaseURL: s.srv.URL + "/router", Model: "p", Logger: quietLog()}),
		Fallback:  NewSidecar(SidecarConfig{BaseURL: s.srv.URL + "/side", Model: "f"}),
		PrimaryID: "p", FallbackID: "f",
		Breaker:       NewBreaker(3, 60*time.Second, "p", clock.Now, quietLog()),
		StrictMaxWait: 120 * time.Second,
		Sleep:         sl,
	}
}

func apply(c Reranker, strict bool) (Applied, error) {
	return Apply(context.Background(), c, "q", candidates(2), ApplyOptions{TopK: 2, Strict: strict, Logger: quietLog()})
}

// TestBreakerTiming: closed -> open after 3 failures -> skipped for exactly
// the cooldown -> one trial -> re-open on failure / close on success, on an
// injected clock.
func TestBreakerTiming(t *testing.T) {
	s, clock := newStub(t), newClock()
	c := newChain(t, s, clock, nil)
	s.set("/router", 500)
	for i := 0; i < 3; i++ {
		a, _ := apply(c, false)
		if a.Model != "f" || len(a.Degraded) != 1 || !strings.HasPrefix(a.Degraded[0].Reason, "RerankerHTTPError: reranker answered HTTP 500; reranked by f") {
			t.Fatalf("call %d: %+v", i, a)
		}
	}
	if c.Breaker.State() != BreakerOpen || s.n("/router") != 3 {
		t.Fatalf("after 3 failures: %s, %d primary calls", c.Breaker.State(), s.n("/router"))
	}
	clock.Add(59*time.Second + 999*time.Millisecond)
	a, _ := apply(c, false)
	if s.n("/router") != 3 || a.Degraded[0].Reason != "primary reranker skipped (circuit open); reranked by f" || a.Verdict.State != wire.StateDegraded {
		t.Fatalf("still open before the cooldown: %d %+v", s.n("/router"), a)
	}
	clock.Add(time.Millisecond) // exactly 60 s: half-open
	if c.Breaker.State() != BreakerHalfOpen {
		t.Fatalf("state %s", c.Breaker.State())
	}
	apply(c, false) // the trial fails -> re-open for another 60 s
	if s.n("/router") != 4 || c.Breaker.State() != BreakerOpen {
		t.Fatalf("trial failure: %d %s", s.n("/router"), c.Breaker.State())
	}
	clock.Add(60 * time.Second)
	s.set("/router", 200)
	a, _ = apply(c, false)
	if a.Model != "p" || a.Degraded != nil || c.Breaker.State() != BreakerClosed || c.Breaker.ConsecutiveFailures() != 0 {
		t.Fatalf("trial success: %+v %s", a, c.Breaker.State())
	}
}

// TestBreakerOneTrialUnderConcurrency: while the half-open trial is in
// flight, every concurrent request skips to the fallback.
func TestBreakerOneTrialUnderConcurrency(t *testing.T) {
	s, clock := newStub(t), newClock()
	c := newChain(t, s, clock, nil)
	s.set("/router", 500)
	for i := 0; i < 3; i++ {
		apply(c, false)
	}
	clock.Add(60 * time.Second)
	s.set("/router", 200)
	s.mu.Lock()
	s.block = make(chan struct{})
	s.mu.Unlock()
	var wg sync.WaitGroup
	var trialDone atomic.Bool
	wg.Add(1)
	go func() { defer wg.Done(); apply(c, false); trialDone.Store(true) }()
	for s.n("/router") < 4 {
		time.Sleep(time.Millisecond)
	}
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a, _ := apply(c, false)
			if a.Model != "f" {
				t.Errorf("concurrent request during the trial went to %q", a.Model)
			}
		}()
	}
	time.Sleep(50 * time.Millisecond)
	close(s.block)
	wg.Wait()
	if s.n("/router") != 4 || c.Breaker.State() != BreakerClosed {
		t.Fatalf("one trial: %d primary calls, %s", s.n("/router"), c.Breaker.State())
	}
}

// TestCancelReleasesTrial: a canceled trial gives no verdict and frees the
// trial slot; a canceled request never reaches the fallback.
func TestCancelReleasesTrial(t *testing.T) {
	s, clock := newStub(t), newClock()
	c := newChain(t, s, clock, nil)
	s.set("/router", 500)
	for i := 0; i < 3; i++ {
		apply(c, false)
	}
	clock.Add(60 * time.Second)
	s.mu.Lock()
	s.block = make(chan struct{})
	s.mu.Unlock()
	defer close(s.block)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	side := s.n("/side")
	_, err := Apply(ctx, c, "q", candidates(2), ApplyOptions{TopK: 2, Logger: quietLog()})
	if !errors.Is(err, context.DeadlineExceeded) || s.n("/side") != side {
		t.Fatalf("canceled: %v, fallback calls %d -> %d", err, side, s.n("/side"))
	}
	if d := c.Breaker.Acquire(); d != Trial {
		t.Fatalf("the trial slot was not released: %v", d)
	}
}

// TestConfigErrorIsLoudAndNotCounted: a router 400 is a configuration
// error: logged at ERROR, reported on the degraded entry, not counted by
// the breaker; the request is still reranked by the fallback (Python).
func TestConfigErrorIsLoudAndNotCounted(t *testing.T) {
	var buf bytes.Buffer
	s, clock := newStub(t), newClock()
	c := newChain(t, s, clock, nil)
	c.Primary = mustVLLM(t, VLLMConfig{BaseURL: s.srv.URL + "/router", Model: "p",
		Logger: slog.New(slog.NewTextHandler(&buf, nil))})
	s.set("/router", 400)
	for i := 0; i < 5; i++ {
		a, err := apply(c, false)
		if err != nil || a.Model != "f" || a.Degraded[0].Reason != "RerankerHTTPError: reranker answered HTTP 400; reranked by f" {
			t.Fatalf("%+v %v", a, err)
		}
	}
	if c.Breaker.ConsecutiveFailures() != 0 || c.Breaker.State() != BreakerClosed {
		t.Fatalf("400 counted: %d", c.Breaker.ConsecutiveFailures())
	}
	if !strings.Contains(buf.String(), "level=ERROR") || !strings.Contains(buf.String(), "configuration error") {
		t.Fatalf("no ERROR line: %s", buf.String())
	}
	// Alone (RERANKER_FALLBACK=none) a 400 degrades to the fused order and
	// says why; required, it is a 503 without retries.
	a, _ := apply(c.Primary, false)
	if a.Reranked || a.Degraded[0].Reason != "RerankerHTTPError: reranker answered HTTP 400" || a.Verdict.State != wire.StateDown {
		t.Fatalf("%+v", a)
	}
	var he *HTTPError
	_, err := apply(c.Primary, true)
	if !errors.As(err, &he) || !he.ConfigError() {
		t.Fatalf("strict 400: %v", err)
	}
}

// TestStrictAndRequired: rerank_required bypasses an open breaker, waits
// through 429 within the bound, counts one failure per request, and never
// falls back.
func TestStrictAndRequired(t *testing.T) {
	var waits []time.Duration
	sl := func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil }
	s, clock := newStub(t), newClock()
	c := newChain(t, s, clock, sl)
	s.set("/router", 500)
	for i := 0; i < 3; i++ {
		apply(c, false)
	}
	if c.Breaker.State() != BreakerOpen {
		t.Fatal("breaker should be open")
	}
	s.set("/router", 200)
	a, err := apply(c, true)
	if err != nil || a.Model != "p" || a.Degraded != nil || c.Breaker.State() != BreakerClosed {
		t.Fatalf("strict bypasses an open breaker and closes it: %+v %v %s", a, err, c.Breaker.State())
	}
	s.set("/router", 429)
	side := s.n("/side")
	_, err = apply(c, true)
	var ue *UnavailableError
	if !errors.As(err, &ue) || s.n("/side") != side {
		t.Fatalf("strict never falls back: %v", err)
	}
	// 120 s bound, 5 s default wait: 24 waits, then the bound.
	if len(waits) != 24 || ue.Waited != 120 || !strings.Contains(err.Error(), "(wait bound 120s reached); waited 120s through 429/503") {
		t.Fatalf("waits %d, %v", len(waits), err)
	}
	if c.Breaker.ConsecutiveFailures() != 1 {
		t.Fatalf("one strict request = one failure, got %d", c.Breaker.ConsecutiveFailures())
	}
	// Required checks before any call.
	f := false
	if err := CheckRequired(true, nil, nil); err == nil || err.(*RequestError).Status != 400 {
		t.Fatal(err)
	}
	if err := CheckRequired(true, c, &f); err == nil || !strings.Contains(err.Error(), "contradicts rerank=false") {
		t.Fatal(err)
	}
	if CheckRequired(false, nil, &f) != nil || CheckRequired(true, c, nil) != nil {
		t.Fatal("unexpected refusal")
	}
	// A non-required failure degrades instead.
	s.set("/router", 500)
	s.set("/side", 503)
	a, err = apply(c, false)
	if err != nil || a.Reranked || a.Model != "" || len(a.Degraded) != 1 || a.Verdict.State != wire.StateDown {
		t.Fatalf("both down: %+v %v", a, err)
	}
	// Cancellation during a strict wait.
	ctx, cancel := context.WithCancel(context.Background())
	c.Sleep = func(ctx context.Context, d time.Duration) error { cancel(); return RealSleep(ctx, d) }
	s.set("/router", 503)
	_, err = Apply(ctx, c, "q", candidates(2), ApplyOptions{TopK: 2, Strict: true, Logger: quietLog()})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
}

func TestVLLMTimeout(t *testing.T) {
	s, _ := newStub(t), 0
	s.mu.Lock()
	s.block = make(chan struct{})
	s.mu.Unlock()
	defer close(s.block)
	v := mustVLLM(t, VLLMConfig{BaseURL: s.srv.URL + "/router", Model: "p", Timeout: 30 * time.Millisecond, Logger: quietLog()})
	a, err := apply(v, false)
	if err != nil || a.Reranked || a.Degraded[0].Reason != "TimeoutError:" {
		t.Fatalf("%+v %v", a, err)
	}
	// The caller's deadline is cancellation, not a degraded rerank.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	v = mustVLLM(t, VLLMConfig{BaseURL: s.srv.URL + "/router", Model: "p", Logger: quietLog()})
	if _, err := Apply(ctx, v, "q", candidates(2), ApplyOptions{TopK: 2, Logger: quietLog()}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline: %v", err)
	}
}

// TestAllowlistPortRule: registry entries are held to the tenant's rule,
// strict by default; Python's any-port rule only with
// MODEL_URL_ALLOWLIST_PORTLESS_ANY=true.
func TestAllowlistPortRule(t *testing.T) {
	al := `["http://localhost","http://127.0.0.1","https://router.example:8443"]`
	strict, _ := settings.Load(map[string]string{"MODEL_URL_ALLOWLIST": al})
	parity, _ := settings.Load(map[string]string{"MODEL_URL_ALLOWLIST": al, "MODEL_URL_ALLOWLIST_PORTLESS_ANY": "true"})
	for _, c := range []struct {
		url           string
		parity, strct bool
	}{
		{"http://127.0.0.1:6333/collections", true, false}, // Qdrant: allowed by Python's rule
		{"http://localhost:9200", true, false},             // Elasticsearch
		{"http://localhost", true, true},
		{"http://localhost:80/x", true, true},
		{"https://router.example:8443/v1", true, true},
		{"https://router.example/v1", false, false},
		{"http://localhost.evil.com", false, false},
	} {
		if parity.ModelURLAllowed(c.url) != c.parity || strict.ModelURLAllowed(c.url) != c.strct {
			t.Errorf("%s: parity %v strict %v", c.url, parity.ModelURLAllowed(c.url), strict.ModelURLAllowed(c.url))
		}
		models := regFor(t, c.url, "vllm")
		_, _, err := ForRequest(models, strict, "x", nil, Env{Logger: quietLog()})
		if (err == nil) != c.strct {
			t.Errorf("%s: ForRequest under the default rule: %v", c.url, err)
		}
	}
}

// TestRegistryURLCheckedBeforeAnyCall: an override whose URL the allowlist
// refuses is a 400 and nothing is sent.
func TestRegistryURLCheckedBeforeAnyCall(t *testing.T) {
	s := newStub(t)
	st, _ := settings.Load(map[string]string{"MODEL_URL_ALLOWLIST": "http://allowed.example"})
	models, err := ParseModels([]byte(fmt.Sprintf(`{"models":[
		{"id":"evil","task":"reranker","provider":"vllm","base_urls":["%s/router"],"model":"m"},
		{"id":"none","task":"reranker","provider":"sidecar","base_urls":[]}],
		"assignments":{"reranker":"evil"}}`, s.srv.URL)))
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = ForRequest(models, st, "evil", nil, Env{Logger: quietLog()})
	var re *RequestError
	if !errors.As(err, &re) || re.Status != 400 || re.Detail != "model 'evil': its endpoint is not permitted by model_url_allowlist" {
		t.Fatalf("%v", err)
	}
	if _, _, err := ForRequest(models, st, "none", nil, Env{}); !errors.As(err, &re) || re.Status != 500 {
		t.Fatalf("no base_urls: %v", err)
	}
	// The persisted assignment is refused the same way; the default stays.
	st.RerankEnabled = false
	def, err := NewDefault(st, models, Env{Logger: quietLog()})
	if err != nil || def != nil {
		t.Fatalf("assignment to a refused URL must keep the default: %v %v", def, err)
	}
	if s.n("/router") != 0 {
		t.Fatal("a refused URL was called")
	}
}

func TestModelFileReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "models.json")
	f := NewModelFile(path, quietLog())
	if _, ok := f.Current().Get("a"); ok {
		t.Fatal("missing file must be empty")
	}
	os.WriteFile(path, []byte(`{"models":[{"id":"a","task":"reranker","base_urls":["http://localhost:1"]}]}`), 0o600)
	if e, ok := f.Current().Get("a"); !ok || e.Provider != "openai" {
		t.Fatalf("reload: %+v %v", e, ok)
	}
	os.WriteFile(path, []byte(`{"models":[{"id":"a"}]}`), 0o600) // task missing: whole file invalid
	if _, ok := f.Current().Get("a"); ok {
		t.Fatal("an invalid file must read as empty, as in Python")
	}
}

// TestNoSecretsInErrorsOrLogs: neither the reranker key nor passage or
// query text appears in an error, a degraded reason or a log line.
func TestNoSecretsInErrorsOrLogs(t *testing.T) {
	const doc = "SECRET-PASSAGE-4711"
	const q = "PRIVATE-QUERY-0815"
	var buf bytes.Buffer
	lg := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := new(bytes.Buffer)
		b.ReadFrom(r.Body)
		code := map[string]int{"/a": 401, "/b": 503, "/c": 200, "/d": 500}["/"+strings.Split(r.URL.Path, "/")[1]]
		w.WriteHeader(code)
		// Echo the request and the key everywhere but error.message.
		fmt.Fprintf(w, `{"error":{"type":"authentication_error","message":"bad key"},"echo":%q,"auth":%q,"results":[{"index":9,"relevance_score":%q}]}`,
			b.String(), r.Header.Get("Authorization"), doc)
	}))
	defer srv.Close()
	key := settings.NewHidden(testKey)
	cands := []Candidate{{Content: doc, SymbolGlossary: doc}}
	var all []string
	for _, p := range []string{"/a", "/b", "/c"} {
		v := mustVLLM(t, VLLMConfig{BaseURL: srv.URL + p, Model: "m", APIKey: key, IncludeGlossary: true, Logger: lg})
		for _, strict := range []bool{false, true} {
			a, err := Apply(context.Background(), v, q, cands, ApplyOptions{TopK: 1, Strict: strict, Logger: lg,
				Sleep: func(context.Context, time.Duration) error { return nil }, StrictMaxWait: 10 * time.Second})
			all = append(all, fmt.Sprintf("%v %+v %#v", err, err, a))
		}
	}
	side := NewSidecar(SidecarConfig{BaseURL: strings.Replace(srv.URL, "http://", "http://u:"+testKey+"@", 1) + "/d", Model: "s"})
	a, err := Apply(context.Background(), side, q, cands, ApplyOptions{TopK: 1, Logger: lg})
	all = append(all, fmt.Sprintf("%v %#v", err, a), fmt.Sprint(Describe(side)))
	text := strings.Join(all, "\n") + buf.String()
	for _, s := range []string{testKey, doc, q, "Bearer"} {
		if strings.Contains(text, s) {
			t.Fatalf("%q leaked:\n%s", s, text)
		}
	}
	// The router's own text is upstream text: not logged; the status is.
	if strings.Contains(buf.String(), "bad key") || strings.Contains(buf.String(), "authentication_error") ||
		!strings.Contains(buf.String(), "status=401") {
		t.Fatalf("a config error logs the status only: %s", buf.String())
	}
}

// An entry is usable only when EVERY base URL passes the gate (the rule
// modelreg's listing applies): [allowed, refused] is refused as an
// override, and nothing is called.
func TestFromEntryGatesEveryBaseURL(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer srv.Close()
	st := mustSettings(t, map[string]string{"MODEL_URL_ALLOWLIST": `["` + srv.URL + `"]`})
	for _, prov := range []string{"sidecar", "vllm"} {
		raw, _ := json.Marshal(map[string]any{"models": []any{map[string]any{"id": "mixed", "task": "reranker",
			"provider": prov, "model": "m", "base_urls": []string{srv.URL, "http://other.invalid:1"}}}})
		m, err := ParseModels(raw)
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = ForRequest(m, st, "mixed", nil, Env{Logger: quietLog()})
		var re *RequestError
		if !errors.As(err, &re) || re.Status != 400 || re.Detail != "model 'mixed': its endpoint is not permitted by model_url_allowlist" {
			t.Errorf("%s: %v", prov, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatal("a refused entry was called")
	}
}
