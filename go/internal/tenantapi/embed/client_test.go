package embed

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
)

const secretQuery = "PATIENT-ID-4711 confidential query text"

func openaiPolicy(urls ...string) Policy {
	return Policy{API: APIOpenAI, Model: "m", Endpoints: urls, VectorDim: 2, ExtraBody: map[string]any{}, Overflow: OverflowWarn}
}

func okVec(w http.ResponseWriter, v string) {
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"data":[{"index":0,"embedding":%s}]}`, v)
}

func cfgWith(buf *bytes.Buffer) Config {
	h := slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})
	return Config{APIKey: settings.NewHidden(testKey), Logger: slog.New(h), MaxConcurrency: 4}
}

func TestDimensionMismatchIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { okVec(w, "[1,2,3]") }))
	defer srv.Close()
	e, err := New(openaiPolicy(srv.URL), Config{Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.EmbedQuery(context.Background(), "q")
	var de *DimensionError
	if !errors.As(err, &de) || de.Got != 3 || de.Want != 2 || de.OutputDim {
		t.Fatalf("want a 3-vs-2 DimensionError, got %v", err)
	}
	// Output dim set: a longer answer is cut by policy, then checked.
	p := openaiPolicy(srv.URL)
	p.OutputDim, p.VectorDim = 2, 2
	e, _ = New(p, Config{Logger: quietLog()})
	v, err := e.EmbedQuery(context.Background(), "q")
	if err != nil || len(v) != 2 {
		t.Fatalf("output dim 2: %v %v", v, err)
	}
	// Unknown collection size (a hand-authored row with dim 0): not checked.
	p = openaiPolicy(srv.URL)
	p.VectorDim = 0
	e, _ = New(p, Config{Logger: quietLog()})
	if v, err := e.EmbedQuery(context.Background(), "q"); err != nil || len(v) != 3 {
		t.Fatalf("dim 0: %v %v", v, err)
	}
}

func TestBadAnswers(t *testing.T) {
	for name, body := range map[string]string{
		"not json":      `<html>`,
		"no data":       `{"x":1}`,
		"no index":      `{"data":[{"embedding":[1,2]}]}`,
		"string floats": `{"data":[{"index":0,"embedding":["1","2"]}]}`,
		"two for one":   `{"data":[{"index":1,"embedding":[1,2]},{"index":0,"embedding":[1,2]}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(body)) }))
			defer srv.Close()
			e, _ := New(openaiPolicy(srv.URL), Config{Logger: quietLog()})
			_, err := e.EmbedQuery(context.Background(), "q")
			var ee *Error
			if !errors.As(err, &ee) || ee.Kind != KindBadResponse {
				t.Fatalf("want KindBadResponse, got %v", err)
			}
		})
	}
}

func TestSortsByIndex(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"data":[{"index":1,"embedding":[0,1]},{"index":0,"embedding":[1,0]}]}`))
	}))
	defer srv.Close()
	e, _ := New(openaiPolicy(srv.URL), Config{Logger: quietLog()})
	vs, err := e.Embed(context.Background(), []string{"a", "b"}, RolePassage)
	if err != nil || vs[0][0] != 1 || vs[1][1] != 1 {
		t.Fatalf("%v %v", vs, err)
	}
}

func TestEmptyInputIsNoCall(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { n.Add(1) }))
	defer srv.Close()
	e, _ := New(openaiPolicy(srv.URL), Config{Logger: quietLog()})
	if vs, err := e.Embed(context.Background(), nil, RoleQuery); vs != nil || err != nil || n.Load() != 0 {
		t.Fatalf("%v %v %d", vs, err, n.Load())
	}
	if _, err := e.Embed(context.Background(), []string{"x"}, Role("other")); !IsConfig(err) {
		t.Fatalf("bad role: %v", err)
	}
}

func TestTimeoutsAndCancellation(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	// The per-call bound.
	e, _ := New(openaiPolicy(srv.URL), Config{Logger: quietLog(), Timeout: 50 * time.Millisecond})
	_, err := e.EmbedQuery(context.Background(), "q")
	var ee *Error
	if !errors.As(err, &ee) || ee.Kind != KindTimeout {
		t.Fatalf("per-call timeout: %v", err)
	}
	// The caller's deadline.
	e, _ = New(openaiPolicy(srv.URL), Config{Logger: quietLog()})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err = e.EmbedQuery(ctx, "q")
	if !errors.As(err, &ee) || ee.Kind != KindTimeout || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline: %v", err)
	}
	// Cancellation of a pool call: no failover, no demotion.
	p := openaiPolicy(srv.URL+"/a", srv.URL+"/b")
	e, _ = New(p, Config{Logger: quietLog()})
	ctx, cancel2 := context.WithCancel(context.Background())
	go func() { time.Sleep(30 * time.Millisecond); cancel2() }()
	_, err = e.EmbedQuery(ctx, "q")
	if !errors.As(err, &ee) || ee.Kind != KindCanceled || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	for _, ep := range e.eps {
		if !ep.healthy || ep.active != 0 {
			t.Fatalf("cancel changed endpoint state: %+v", *ep)
		}
	}
}

func TestTransportErrorAndStatusMapping(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close() // nothing listens any more
	e, _ := New(openaiPolicy(url), Config{Logger: quietLog()})
	_, err := e.EmbedQuery(context.Background(), "q")
	var ee *Error
	if !errors.As(err, &ee) || ee.Kind != KindTransport {
		t.Fatalf("closed port: %v", err)
	}
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1:1/elsewhere", http.StatusFound)
	}))
	defer redirect.Close()
	e, _ = New(openaiPolicy(redirect.URL), Config{Logger: quietLog()})
	_, err = e.EmbedQuery(context.Background(), "q")
	if !errors.As(err, &ee) || ee.Kind != KindStatus || ee.Status != 302 {
		t.Fatalf("redirect must not be followed: %v", err)
	}
}

// TestPoolSelectionFailoverAndHealth pins PooledEmbedder's rules:
// least-loaded healthy first; 5xx/network demote, 429 fails over without
// demoting, another 4xx returns at once; health re-probed lazily after the
// interval on an injected clock.
func TestPoolSelectionFailoverAndHealth(t *testing.T) {
	var mu sync.Mutex
	status := map[string]int{"/a": 200, "/b": 200}
	health := map[string]int{"/a": 200, "/b": 200}
	var hits []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		ep := "/" + strings.Split(r.URL.Path, "/")[1]
		if strings.HasSuffix(r.URL.Path, "/healthz") {
			hits = append(hits, "health"+ep)
			w.WriteHeader(health[ep])
			return
		}
		hits = append(hits, ep)
		if status[ep] != 200 {
			w.WriteHeader(status[ep])
			return
		}
		okVec(w, "[1,0]")
	}))
	defer srv.Close()
	now := time.Unix(1000, 0)
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	p := openaiPolicy(srv.URL+"/a/", srv.URL+"/b")
	e, err := New(p, Config{Logger: quietLog(), Now: clock, HealthPath: "healthz", MaxConcurrency: 2})
	if err != nil {
		t.Fatal(err)
	}
	call := func() error { _, err := e.EmbedQuery(context.Background(), "q"); return err }
	take := func() []string { mu.Lock(); defer mu.Unlock(); h := hits; hits = nil; return h }
	set := func(m map[string]int, ep string, v int) { mu.Lock(); m[ep] = v; mu.Unlock() }

	if err := call(); err != nil {
		t.Fatal(err)
	}
	if h := take(); fmt.Sprint(h) != "[/a]" {
		t.Fatalf("tie goes to the first endpoint: %v", h)
	}
	// 429: fail over, a stays healthy (next call goes to a again).
	set(status, "/a", 429)
	if err := call(); err != nil {
		t.Fatal(err)
	}
	if h := take(); fmt.Sprint(h) != "[/a /b]" || !e.eps[0].healthy {
		t.Fatalf("429 failover: %v healthy=%v", h, e.eps[0].healthy)
	}
	// 503: fail over and demote a; the next call skips it.
	set(status, "/a", 503)
	if err := call(); err != nil {
		t.Fatal(err)
	}
	if h := take(); fmt.Sprint(h) != "[/a /b]" || e.eps[0].healthy {
		t.Fatalf("503 failover: %v healthy=%v", h, e.eps[0].healthy)
	}
	set(status, "/a", 200)
	if err := call(); err != nil {
		t.Fatal(err)
	}
	if h := take(); fmt.Sprint(h) != "[/b]" {
		t.Fatalf("demoted endpoint must be skipped: %v", h)
	}
	// 400 on b: returned at once, no failover to the unhealthy a.
	set(status, "/b", 400)
	err = call()
	var ee *Error
	if !errors.As(err, &ee) || ee.Kind != KindStatus || ee.Status != 400 {
		t.Fatalf("400: %v", err)
	}
	if h := take(); fmt.Sprint(h) != "[/b]" {
		t.Fatalf("400 must not fail over: %v", h)
	}
	set(status, "/b", 200)
	// Health: not re-probed before the interval; probed after it.
	mu.Lock()
	now = now.Add(29 * time.Second)
	mu.Unlock()
	call()
	if h := take(); fmt.Sprint(h) != "[/b]" {
		t.Fatalf("no probe before 30 s: %v", h)
	}
	mu.Lock()
	now = now.Add(time.Second)
	mu.Unlock()
	call()
	h := take()
	if len(h) != 3 || !e.eps[0].healthy {
		t.Fatalf("probe after 30 s then least-loaded a: %v healthy=%v", h, e.eps[0].healthy)
	}
	// Every endpoint down: all fail, the error says so.
	set(status, "/a", 500)
	set(status, "/b", 502)
	err = call()
	if !errors.As(err, &ee) || ee.Kind != KindAllFailed || err.Error() != "all embedding endpoints failed" {
		t.Fatalf("all failed: %v", err)
	}
}

// TestPoolConcurrencyBound: no more than MaxConcurrency requests in flight.
func TestPoolConcurrencyBound(t *testing.T) {
	var in, peak atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := in.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		in.Add(-1)
		okVec(w, "[1,0]")
	}))
	defer srv.Close()
	e, _ := New(openaiPolicy(srv.URL+"/a", srv.URL+"/b"), Config{Logger: quietLog(), MaxConcurrency: 2})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); e.EmbedQuery(context.Background(), "q") }()
	}
	wg.Wait()
	if peak.Load() > 2 {
		t.Fatalf("peak in flight %d > 2", peak.Load())
	}
}

// TestNoSecretsInErrorsOrLogs: neither the key nor the embedded text nor a
// response body appears in any error string or log line, on any path.
func TestNoSecretsInErrorsOrLogs(t *testing.T) {
	var buf bytes.Buffer
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// An answer that echoes the request, as some servers do.
		w.WriteHeader(map[string]int{"/a": 503, "/b": 400, "/c": 200}["/"+strings.Split(r.URL.Path, "/")[1]])
		fmt.Fprintf(w, `{"error":"bad input %s %s"}`, secretQuery, r.Header.Get("Authorization"))
	}))
	defer srv.Close()
	u := strings.Replace(srv.URL, "http://", "http://user:"+testKey+"@", 1)
	var errs []string
	for _, eps := range [][]string{{u + "/a", u + "/b"}, {u + "/c"}, {u + "/a"}} {
		p := openaiPolicy(eps...)
		p.QueryPrefix = "Instruct: " + secretQuery + "\n"
		e, err := New(p, cfgWith(&buf))
		if err != nil {
			t.Fatal(err)
		}
		_, err = e.EmbedQuery(context.Background(), secretQuery)
		if err == nil {
			t.Fatal("want an error")
		}
		errs = append(errs, err.Error(), fmt.Sprintf("%v %+v %#v", err, err, err))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	e, _ := New(openaiPolicy(u), cfgWith(&buf))
	_, err := e.EmbedQuery(ctx, secretQuery)
	errs = append(errs, err.Error())
	all := strings.Join(errs, "\n") + "\n" + buf.String()
	for _, s := range []string{testKey, "PATIENT-ID-4711", "confidential", "Bearer"} {
		if strings.Contains(all, s) {
			t.Fatalf("%q leaked:\n%s", s, all)
		}
	}
	if !strings.Contains(buf.String(), "failing over") {
		t.Fatalf("expected the failover log line, got %q", buf.String())
	}
	// The Hidden key never prints.
	cfg := cfgWith(&buf)
	if s := fmt.Sprintf("%v %+v %#v", cfg, cfg, cfg.APIKey); strings.Contains(s, testKey) {
		t.Fatalf("config prints the key: %s", s)
	}
}

func TestInputTooLong(t *testing.T) {
	p := &Policy{MaxChars: 3, Overflow: OverflowRefuse, QueryPrefix: "q: "}
	q := &Policy{MaxChars: 3, Overflow: OverflowWarn}
	if d, err := CheckQueryInput([]Target{{"a", p}}, "abcd", "bm25"); d != nil || err != nil {
		t.Fatal("bm25 is not checked")
	}
	_, err := CheckQueryInput([]Target{{"a", p}}, "ab", "hybrid")
	var te *InputTooLongError
	if !errors.As(err, &te) || te.Chars != 4 || te.Collection != "" ||
		err.Error() != "embedding_input_too_long: the query has 4 non-whitespace characters; the embedding input limit is 3 (EMBEDDING_MAX_INPUT_CHARS, overflow=refuse). Shorten the query." {
		t.Fatalf("%v", err)
	}
	d, err := CheckQueryInput([]Target{{"a", q}, {"b", q}}, "abcd", "vector")
	if err != nil || len(d) != 2 || d[1].Reason != "embedding_input_too_long: chars=4 limit=3 collection=b; the query was embedded unchanged and the embedder will have cut it" || d[0].Component != "embedding" {
		t.Fatalf("%v %v", d, err)
	}
	_, err = CheckQueryInput([]Target{{"a", q}, {"b", p}}, "abcd", "hybrid")
	if !errors.As(err, &te) || te.Collection != "b" || !strings.Contains(err.Error(), "(collection 'b')") {
		t.Fatalf("%v", err)
	}
}

func TestPyFloatRepr(t *testing.T) {
	for in, want := range map[float64]string{
		1: "1.0", 0.1: "0.1", 1e16: "1e+16", 1e15: "1000000000000000.0", 1e-4: "0.0001",
		1e-5: "1e-05", -2.5e-300: "-2.5e-300", 123.456: "123.456", 1.5e300: "1.5e+300",
	} {
		if got := pyFloatRepr(in); got != want {
			t.Errorf("repr(%v) = %s, want %s", in, got, want)
		}
	}
}
