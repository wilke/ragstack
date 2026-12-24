package text

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
)

// Regression tests for the PR #1096 review findings.

// --- 1. one Store, one concrete index ------------------------------------

func TestStoreRefusesMultiIndexNames(t *testing.T) {
	rec := newRecorder(t)
	p, err := NewPool(Options{Backend: BackendElasticsearch, URL: NewEndpoint(rec.URL)})
	if err != nil {
		t.Fatal(err)
	}
	mem, _ := NewPool(Options{Backend: "memory"})
	bad := []string{"", ".", "..", "*", "_all", "a,b", "ragstack*", "rag?", "-x", "_x", "+x",
		`a"b`, "a<b", "a>b", "a|b", `a\b`, "a/b", "a#b", "a%2Cb", "a b", "a\tb", "a\nb",
		"a\x00b", "a\x7fb", "a b", "Ragstack", "ragStack", "remote:ragstack",
		"ragstack\xff", strings.Repeat("a", 256), "<logs-{now/d}>"}
	for _, name := range bad {
		for _, pool := range []*Pool{p, mem} {
			st, err := pool.Store(testEntry, name)
			var ie *IndexNameError
			if st != nil || !errors.As(err, &ie) || !errors.Is(err, ErrIndexName) {
				t.Errorf("Store(%q) = %v, %v; want *IndexNameError", name, st, err)
			}
		}
	}
	if n := len(rec.take(t)); n != 0 {
		t.Fatalf("%d requests sent", n)
	}
	for _, name := range []string{"ragstack", "ragstack_sfr_semantic_full", "a.b-c_d+e", ".hidden",
		"café", strings.Repeat("a", 255), "x-2025.01"} {
		if _, err := p.Store(testEntry, name); err != nil {
			t.Errorf("Store(%q): %v", name, err)
		}
	}
}

func TestRouteKeysValidated(t *testing.T) {
	for _, key := range []string{"*", "_all", "a,b", "Upper", "a b"} {
		s := &settings.Settings{TextBackend: BackendElasticsearch, ElasticsearchURL: "http://h:9200",
			ESCollectionRoutes: map[string]string{key: "http://r:9200"}}
		if _, err := OptionsFrom(s); !errors.Is(err, ErrIndexName) {
			t.Errorf("OptionsFrom route %q: %v", key, err)
		}
		_, err := NewPool(Options{Backend: BackendElasticsearch, URL: NewEndpoint("http://h:9200"),
			Routes: map[string]Endpoint{key: NewEndpoint("http://r:9200")}})
		if !errors.Is(err, ErrIndexName) {
			t.Errorf("NewPool route %q: %v", key, err)
		}
	}
}

// --- 2. credentials never printed ----------------------------------------

func TestCredentialsRedactedEverywhere(t *testing.T) {
	const secret = "pa55word"
	rec := newRecorder(t)
	rec.respond = func(w http.ResponseWriter, _ *http.Request, _ []byte) { w.WriteHeader(500) }
	withUser := strings.Replace(rec.URL, "http://", "http://user:"+secret+"@", 1) + "/?token=" + secret + "#" + secret
	routed := "http://admin:" + secret + "@r.example:9200"
	o := Options{Backend: BackendElasticsearch, URL: NewEndpoint(withUser),
		Routes: map[string]Endpoint{"routed": NewEndpoint(routed)}, APIKey: settings.NewHidden(secret)}
	p, err := NewPool(o)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if got := p.URLFor("ragstack"); got != rec.URL {
		t.Fatalf("URLFor = %q, want %q", got, rec.URL)
	}
	if got := p.URLFor("routed"); got != "http://r.example:9200" {
		t.Fatalf("URLFor routed = %q", got)
	}
	st, _ := p.Store(testEntry, "ragstack")
	_, callErr := st.CountTenants(context.Background(), scoped(t, "{}", false, tset{"acme"}))
	if callErr == nil {
		t.Fatal("want an error")
	}
	cl := st.(*esIndex).cl
	values := []any{o, &o, o.URL, o.Routes, p, st, cl, callErr}
	j, _ := json.Marshal(o.URL)
	texts := []string{string(j), callErr.Error()}
	for _, v := range values {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
			texts = append(texts, fmt.Sprintf(verb, v))
		}
	}
	for _, s := range texts {
		if strings.Contains(s, secret) || strings.Contains(s, "user:") || strings.Contains(s, "admin:") {
			t.Errorf("credential printed: %s", s)
		}
	}
	if !strings.Contains(fmt.Sprintf("%+v", o), rec.URL) {
		t.Errorf("redacted URL should still show the host: %+v", o)
	}
	if NewEndpoint("http://u:p@[::1").String() != "<invalid URL>" {
		t.Error("an unparsable URL must not be echoed")
	}
}

// --- 4. timeout clamping and the overall bound ---------------------------

func TestTimeoutSettingRange(t *testing.T) {
	for _, v := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), -1, 0, math.Copysign(0, -1)} {
		s := &settings.Settings{TextBackend: BackendElasticsearch, ElasticsearchURL: "http://h:9200",
			ElasticsearchTimeout: &v}
		if _, err := OptionsFrom(s); err == nil {
			t.Errorf("OptionsFrom accepted ELASTICSEARCH_TIMEOUT=%v", v)
		}
		if _, err := NewPool(Options{Backend: BackendElasticsearch, URL: NewEndpoint("http://h:9200"), Timeout: &v}); err == nil {
			t.Errorf("NewPool accepted timeout %v", v)
		}
	}
	for v, want := range map[float64]time.Duration{1e10: MaxTimeout, 3600: MaxTimeout, 1e300: MaxTimeout,
		1e-12: MinTimeout, 1e-4: MinTimeout, 0.5: 500 * time.Millisecond, 12.5: 12500 * time.Millisecond} {
		c, err := newClient("http://h:9200", Options{Timeout: &v})
		if err != nil || c.timeout != want {
			t.Errorf("timeout %v → %v, %v; want %v", v, c.timeout, err, want)
		}
	}
}

func TestHugeTimeoutStillWorks(t *testing.T) {
	// 1e10 s overflowed time.Duration to a negative bound: every call timed out.
	rec := newRecorder(t)
	v := 1e10
	p, err := NewPool(Options{Backend: BackendElasticsearch, URL: NewEndpoint(rec.URL), Timeout: &v})
	if err != nil {
		t.Fatal(err)
	}
	st, _ := p.Store(testEntry, "ragstack")
	if _, err := st.CountTenants(context.Background(), scoped(t, "{}", false, tset{"acme"})); err != nil {
		t.Fatal(err)
	}
}

func TestOverallBoundCutsRetries(t *testing.T) {
	var calls atomic.Int32
	rec := newRecorder(t)
	rec.respond = func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		calls.Add(1)
		time.Sleep(40 * time.Millisecond)
		w.WriteHeader(503)
	}
	v := 0.06 // per attempt; overall = 2 × 0.06 s with no caller deadline
	p, _ := NewPool(Options{Backend: BackendElasticsearch, URL: NewEndpoint(rec.URL), Timeout: &v})
	st, _ := p.Store(testEntry, "ragstack")
	start := time.Now()
	_, err := st.CountTenants(context.Background(), scoped(t, "{}", false, tset{"acme"}))
	if err == nil {
		t.Fatal("want an error")
	}
	if n := calls.Load(); n >= 4 {
		t.Fatalf("%d attempts in a 120 ms overall bound", n)
	}
	if el := time.Since(start); el > 500*time.Millisecond {
		t.Fatalf("overall bound not applied: %v", el)
	}
	// An explicit TotalTimeout applies even under a caller deadline.
	calls.Store(0)
	p2, _ := NewPool(Options{Backend: BackendElasticsearch, URL: NewEndpoint(rec.URL), Timeout: &v,
		TotalTimeout: 50 * time.Millisecond})
	st2, _ := p2.Store(testEntry, "ragstack")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_, err = st2.CountTenants(ctx, scoped(t, "{}", false, tset{"acme"}))
	if err == nil || calls.Load() != 1 {
		t.Fatalf("%v after %d attempts", err, calls.Load())
	}
}

// --- 5. body bounds, back-off, Retry-After -------------------------------

type sleeps struct {
	mu sync.Mutex
	d  []time.Duration
}

func (s *sleeps) sleep(_ context.Context, d time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.d = append(s.d, d)
	return nil
}

func stubClock(t *testing.T, st Store) *sleeps {
	t.Helper()
	cl := st.(*esIndex).cl
	s := &sleeps{}
	cl.sleep = s.sleep
	cl.jitter = func() float64 { return 0.5 } // factor 1.0
	cl.now = func() time.Time { return time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC) }
	return s
}

func TestBackoffAndRetryAfter(t *testing.T) {
	cases := []struct {
		name, retryAfter string
		status           int
		want             []time.Duration
	}{
		{"503 backoff", "", 503, []time.Duration{50 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond}},
		{"429 retry-after 1", "1", 429, []time.Duration{time.Second, time.Second, time.Second}},
		{"429 retry-after capped", "30", 429, []time.Duration{maxRetryAfter, maxRetryAfter, maxRetryAfter}},
		{"429 retry-after date", "Wed, 23 Dec 2026 12:00:01 GMT", 429, []time.Duration{time.Second, time.Second, time.Second}},
		{"429 junk retry-after", "soon", 429, []time.Duration{50 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond}},
		{"503 ignores retry-after", "1", 503, []time.Duration{50 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond}},
	}
	for _, c := range cases {
		rec := newRecorder(t)
		rec.respond = func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			if c.retryAfter != "" {
				w.Header().Set("Retry-After", c.retryAfter)
			}
			w.WriteHeader(c.status)
		}
		st := storeAt(t, rec.URL, "ragstack", 0, true)
		sl := stubClock(t, st)
		_, err := st.Search(context.Background(), "q", 5, scoped(t, `{"year": 2025}`, false, tset{"acme"}))
		if err == nil {
			t.Fatalf("%s: want an error", c.name)
		}
		if fmt.Sprint(sl.d) != fmt.Sprint(c.want) {
			t.Errorf("%s: waits %v, want %v", c.name, sl.d, c.want)
		}
		got := rec.take(t)
		if len(got) != 4 {
			t.Fatalf("%s: %d attempts", c.name, len(got))
		}
		first, _ := json.Marshal(got[0])
		for _, r := range got[1:] {
			if b, _ := json.Marshal(r); !bytes.Equal(b, first) {
				t.Errorf("%s: retried request differs: %+v vs %+v", c.name, r, got[0])
			}
		}
	}
}

func TestJitterRange(t *testing.T) {
	cl, _ := newClient("http://h:9200", Options{})
	for _, j := range []float64{0, 0.999999} {
		cl.jitter = func() float64 { return j }
		var got time.Duration
		cl.sleep = func(_ context.Context, d time.Duration) error { got = d; return nil }
		_ = cl.wait(context.Background(), 1, reply{})
		if got < 25*time.Millisecond || got >= 75*time.Millisecond {
			t.Errorf("jitter %v → %v", j, got)
		}
	}
	// No time left before the caller's deadline: do not sleep at all.
	cl.sleep = func(context.Context, time.Duration) error { t.Fatal("slept"); return nil }
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	if err := cl.wait(ctx, 3, reply{}); !errors.Is(err, errNoTimeLeft) {
		t.Fatal(err)
	}
}

// countingBody counts the bytes the client reads.
type countingBody struct {
	r io.Reader
	n *atomic.Int64
}

func (b countingBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.n.Add(int64(n))
	return n, err
}
func (countingBody) Close() error { return nil }

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestResponseBodyBounds(t *testing.T) {
	const limit = 4096
	big := bytes.Repeat([]byte("x"), 1<<20)
	for _, c := range []struct {
		name       string
		status     int
		knownLen   bool
		wantKind   Kind
		maxRead    int64
		wantCalls  int32
		bodyPrefix string
	}{
		{"2xx over cap, length known", 200, true, KindTooLarge, 0, 1, ""},
		{"2xx over cap, chunked", 200, false, KindTooLarge, limit + 1, 1, ""},
		{"5xx error body", 500, false, KindStore, maxErrorBodyBytes, 1, `{"error":{"type":"x_exception"}}`},
		{"503 retried error body", 503, false, KindStore, 4 * maxErrorBodyBytes, 4, ""},
	} {
		var read atomic.Int64
		var calls atomic.Int32
		rt := rtFunc(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			body := append([]byte(c.bodyPrefix), big...)
			resp := &http.Response{StatusCode: c.status, Header: http.Header{}, Request: r,
				Body: countingBody{bytes.NewReader(body), &read}, ContentLength: -1}
			if c.knownLen {
				resp.ContentLength = int64(len(body))
			}
			return resp, nil
		})
		v := 30.0
		p, err := NewPool(Options{Backend: BackendElasticsearch, URL: NewEndpoint("http://h:9200"),
			Timeout: &v, MaxResponseBytes: limit, Transport: rt})
		if err != nil {
			t.Fatal(err)
		}
		st, _ := p.Store(testEntry, "ragstack")
		stubClock(t, st)
		_, err = st.CountTenants(context.Background(), scoped(t, "{}", false, tset{"acme"}))
		var e *Error
		if !errors.As(err, &e) || e.Kind != c.wantKind {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if c.wantKind == KindTooLarge && (!errors.Is(err, ErrTooLarge) || e.Unavailable() || e.Status != 200) {
			t.Errorf("%s: %+v", c.name, e)
		}
		// A truncated error body no longer parses: it classifies by status.
		if n := read.Load(); n > c.maxRead {
			t.Errorf("%s: read %d bytes, want <= %d", c.name, n, c.maxRead)
		}
		if n := calls.Load(); n != c.wantCalls {
			t.Errorf("%s: %d attempts, want %d", c.name, n, c.wantCalls)
		}
	}
	// The default cap and the connection limits.
	cl, _ := newClient("http://h:9200", Options{})
	tr := cl.hc.Transport.(*http.Transport)
	if cl.maxBody != DefaultMaxResponseBytes || DefaultMaxResponseBytes != 64<<20 ||
		tr.MaxConnsPerHost != MaxConnsPerHost || tr.MaxIdleConnsPerHost != MaxIdleConnsPerHost ||
		MaxConnsPerHost == 0 || MaxIdleConnsPerHost == 0 || tr.Proxy != nil {
		t.Fatalf("transport bounds: %d %d %d", cl.maxBody, tr.MaxConnsPerHost, tr.MaxIdleConnsPerHost)
	}
}

// --- 6. glossary 404s -----------------------------------------------------

func TestGlossary404Kinds(t *testing.T) {
	for _, c := range []struct {
		name, body string
		empty      bool
	}{
		{"index missing", `{"error":{"root_cause":[{"type":"index_not_found_exception"}],"type":"index_not_found_exception"},"status":404}`, true},
		{"no ES error type", `{"_index":"ragstack","found":false}`, true},
		{"empty body", ``, true},
		{"other typed 404", `{"error":{"type":"resource_not_found_exception","reason":"x"},"status":404}`, false},
	} {
		st, _ := cannedStore(t, 404, c.body)
		got, err := st.SymbolGlossaries(context.Background(), []string{"c"}, scoped(t, "{}", false, tset{"acme"}), time.Second)
		if c.empty {
			if err != nil || got == nil || len(got) != 0 {
				t.Errorf("%s: %v %v", c.name, got, err)
			}
			continue
		}
		var e *Error
		if !errors.As(err, &e) || e.Kind != KindRejected || e.Status != 404 || e.ESType != "resource_not_found_exception" {
			t.Errorf("%s: %v %v", c.name, got, err)
		}
	}
}
