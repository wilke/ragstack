package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/aclstore"
	"github.com/ragstack/ragstack/internal/tenantapi/authn"
	"github.com/ragstack/ragstack/internal/tenantapi/obs"
	"github.com/ragstack/ragstack/internal/tenantapi/quota"
	"github.com/ragstack/ragstack/internal/tenantapi/version"
	"github.com/ragstack/ragstack/internal/tenantapi/wire"
	"github.com/ragstack/ragstack/internal/tenantapi/wire/schematest"
)

const schemaDir = "../../../../contracts/schemas"

var schemas = schematest.NewLoader(schemaDir)

// syncBuf is a concurrency-safe log sink.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// fixedAuth admits every request as one principal.
type fixedAuth struct{ p authn.Principal }

func (f fixedAuth) Authenticate(*http.Request) (authn.Principal, error) { return f.p, nil }

// tenantFromHeader admits every request as the tenant named in X-Tenant.
type tenantFromHeader struct{}

func (tenantFromHeader) Authenticate(r *http.Request) (authn.Principal, error) {
	return authn.Principal{Tenant: r.Header.Get("X-Tenant"), Role: "user"}, nil
}

func newServer(t *testing.T, o Options) (http.Handler, *syncBuf) {
	t.Helper()
	logs := &syncBuf{}
	if o.Logger == nil {
		o.Logger = slog.New(obs.NewHandler(logs, "logfmt", slog.LevelDebug))
	}
	if o.Authenticator == nil {
		o.Authenticator = fixedAuth{authn.Principal{Tenant: "default", Role: "user"}}
	}
	if o.Version == (version.Info{}) {
		o.Version = version.Resolve(func(string) string { return "" }, time.Date(2026, 12, 23, 4, 12, 0, 0, time.UTC))
	}
	return New(o), logs
}

func do(h http.Handler, method, target string, body io.Reader, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, body)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func wantBody(t *testing.T, rec *httptest.ResponseRecorder, status int, body string) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status %d, want %d (body %s)", rec.Code, status, rec.Body.String())
	}
	if got := rec.Body.String(); got != body {
		t.Fatalf("body\n got %s\nwant %s", got, body)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type %q", ct)
	}
}

func validError(t *testing.T, b []byte) {
	t.Helper()
	if err := schemas.Validate("error.json", b); err != nil {
		t.Fatalf("body %s does not validate against error.json: %v", b, err)
	}
}

// --- middleware order ------------------------------------------------------

func TestMiddlewareOrderRecorded(t *testing.T) {
	var mu sync.Mutex
	var got []string
	trace := func(n string) { mu.Lock(); got = append(got, n); mu.Unlock() }
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	h, _ := newServer(t, Options{trace: trace, Limiter: quota.New(4, time.Second),
		Handlers: map[string]http.Handler{"POST /v1/retrieve": ok}})

	cases := []struct {
		method, path string
		want         []string
	}{
		{"GET", "/health", []string{"request", "recover", "rootpath", "cors", "bodylimit", "deadline", "handler"}},
		{"GET", "/v1/version", []string{"request", "recover", "rootpath", "cors", "bodylimit", "deadline", "authn", "handler"}},
		{"POST", "/v1/retrieve", []string{"request", "recover", "rootpath", "cors", "bodylimit", "deadline", "authn", "slot", "handler"}},
		// routing decides 404/405 before authentication, as FastAPI does
		{"GET", "/v1/nope", []string{"request", "recover", "rootpath", "cors", "bodylimit", "deadline"}},
		{"DELETE", "/v1/version", []string{"request", "recover", "rootpath", "cors", "bodylimit", "deadline"}},
		// unimplemented operations answer before authentication
		{"POST", "/v1/query", []string{"request", "recover", "rootpath", "cors", "bodylimit", "deadline"}},
	}
	for _, c := range cases {
		mu.Lock()
		got = nil
		mu.Unlock()
		do(h, c.method, c.path, nil, nil)
		mu.Lock()
		g := append([]string(nil), got...)
		mu.Unlock()
		if !reflect.DeepEqual(g, c.want) {
			t.Errorf("%s %s: chain %v, want %v", c.method, c.path, g, c.want)
		}
	}
	if !reflect.DeepEqual(chainOrder, []string{"request", "recover", "rootpath", "cors", "bodylimit", "deadline"}) {
		t.Fatalf("chainOrder changed: %v", chainOrder)
	}
}

// The request-id middleware is outside recover: a panic's 500 carries the
// id and gets a summary line.
func TestPanicRecoveryBody(t *testing.T) {
	boom := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("secret-in-panic-value") })
	h, logs := newServer(t, Options{Handlers: map[string]http.Handler{"GET /v1/collections": boom}})
	rec := do(h, "GET", "/v1/collections", nil, nil)
	wantBody(t, rec, 500, `{"detail":"Internal Server Error"}`)
	validError(t, rec.Body.Bytes())
	rid := rec.Header().Get("X-Request-Id")
	if !regexp.MustCompile(`^[0-9a-f]{16}$`).MatchString(rid) {
		t.Fatalf("X-Request-Id %q", rid)
	}
	l := logs.String()
	if !strings.Contains(l, "WARNING "+obs.SummaryLogger+" rid="+rid) || !strings.Contains(l, "status=500 outcome=unhandled") {
		t.Fatalf("summary line missing or wrong:\n%s", l)
	}
	if strings.Contains(l, "secret-in-panic-value") {
		t.Fatalf("panic value reached the log:\n%s", l)
	}
	if !strings.Contains(l, `msg="unhandled string"`) {
		t.Fatalf("no unhandled line:\n%s", l)
	}
}

func TestPanicAfterWriteAborts(t *testing.T) {
	boom := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(200)
		_, _ = w.Write([]byte("partial"))
		panic("late")
	})
	h, _ := newServer(t, Options{Handlers: map[string]http.Handler{"GET /v1/collections": boom}})
	defer func() {
		if p := recover(); p != http.ErrAbortHandler {
			t.Fatalf("want ErrAbortHandler, got %v", p)
		}
	}()
	do(h, "GET", "/v1/collections", nil, nil)
}

// --- request id and summary line ------------------------------------------

func TestRequestIDAndSummaryLine(t *testing.T) {
	h, logs := newServer(t, Options{})
	rec := do(h, "GET", "/v1/version?q=secretquerytext", nil, map[string]string{"X-Request-ID": "gw-123"})
	if rec.Code != 200 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	rid := rec.Header().Get("X-Request-Id")
	if !regexp.MustCompile(`^[0-9a-f]{16}$`).MatchString(rid) || rid == "gw-123" {
		t.Fatalf("X-Request-Id %q", rid)
	}
	line := strings.TrimSpace(logs.String())
	re := regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z INFO ragstack\.observability\.middleware rid=` + rid +
		` upstream_rid=gw-123 tenant=default role=user route="GET /v1/version" status=200 outcome=ok wall_ms=\d+\.\d inflight=1 self_ms=\d+\.\d msg="request complete"$`)
	if !re.MatchString(line) {
		t.Fatalf("summary line\n%s\ndoes not match\n%s", line, re)
	}
	if strings.Contains(line, "secretquerytext") {
		t.Fatal("query string reached the log")
	}
	// an unsafe inbound id is not recorded at all
	logs2 := &syncBuf{}
	h2, _ := newServer(t, Options{Logger: slog.New(obs.NewHandler(logs2, "", slog.LevelInfo))})
	do(h2, "GET", "/health", nil, map[string]string{"X-Request-ID": "a b\nc"})
	if strings.Contains(logs2.String(), "upstream_rid") {
		t.Fatalf("unsafe upstream id recorded: %s", logs2.String())
	}
}

func TestEveryResponseHasRequestID(t *testing.T) {
	h, _ := newServer(t, Options{})
	for _, c := range [][2]string{{"GET", "/health"}, {"GET", "/nope"}, {"POST", "/health"}, {"POST", "/v1/query"}} {
		rec := do(h, c[0], c[1], nil, nil)
		if rec.Header().Get("X-Request-Id") == "" {
			t.Errorf("%v: no X-Request-Id", c)
		}
	}
}

// --- error bodies ----------------------------------------------------------

func TestNotFoundAndMethodNotAllowed(t *testing.T) {
	h, _ := newServer(t, Options{})
	rec := do(h, "GET", "/v1/does-not-exist", nil, nil)
	wantBody(t, rec, 404, `{"detail":"Not Found"}`)
	validError(t, rec.Body.Bytes())

	rec = do(h, "POST", "/health", nil, nil)
	wantBody(t, rec, 405, `{"detail":"Method Not Allowed"}`)
	validError(t, rec.Body.Bytes())
	if a := rec.Header().Get("Allow"); a != "GET, HEAD" {
		t.Fatalf("Allow %q", a)
	}
	rec = do(h, "GET", "/v1/retrieve", nil, nil)
	wantBody(t, rec, 405, `{"detail":"Method Not Allowed"}`)
	if a := rec.Header().Get("Allow"); a != "POST" {
		t.Fatalf("Allow %q", a)
	}
	// HEAD is served for GET routes, as Starlette does
	if rec := do(h, "HEAD", "/health", nil, nil); rec.Code != 200 {
		t.Fatalf("HEAD /health: %d", rec.Code)
	}
}

// The same bytes the wire golden files hold for each shape.
func TestErrorBodiesMatchWireGolden(t *testing.T) {
	golden := func(name string) string {
		b, err := os.ReadFile(filepath.Join("../wire/testdata/golden", name))
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(b))
	}
	decode := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := ReadBody(r)
		if FailDecode(w, err) {
			return
		}
		if _, err := wire.DecodeRetrieveRequest(b, wire.DecodeOptions{AllowUnknown: true}); err != nil {
			FailDecode(w, err)
			return
		}
		w.WriteHeader(204)
	})
	h, _ := newServer(t, Options{Handlers: map[string]http.Handler{"POST /v1/retrieve": decode}})

	// missing field: exactly the golden 422
	rec := do(h, "POST", "/v1/retrieve", strings.NewReader(`{"not_a_query":1}`), nil)
	wantBody(t, rec, 422, golden("error_422.json"))
	validError(t, rec.Body.Bytes())

	// malformed JSON: FastAPI's json_invalid item
	rec = do(h, "POST", "/v1/retrieve", strings.NewReader(`{"query":`), nil)
	wantBody(t, rec, 422, `{"detail":[{"type":"json_invalid","loc":["body"],"msg":"JSON decode error"}]}`)
	validError(t, rec.Body.Bytes())

	// a plain detail body has the golden shape (no request_id)
	rr := httptest.NewRecorder()
	Fail(rr, 404, "collection not found")
	wantBody(t, rr, 404, golden("error_detail.json"))

	// the three-field store 503
	rr = httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/", nil)
	req = req.WithContext(obs.WithRequest(req.Context(), &obs.Request{ID: "0123456789abcdef"}))
	FailStore(rr, req, wire.ReasonTimeout, "qdrant unavailable: ReadTimeout")
	wantBody(t, rr, 503, golden("error_503_store.json"))
	if rr.Header().Get("Retry-After") != "5" {
		t.Fatal("Retry-After")
	}
}

func TestBodyLimit(t *testing.T) {
	decode := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := ReadBody(r)
		if FailDecode(w, err) {
			return
		}
		w.WriteHeader(204)
	})
	h, _ := newServer(t, Options{MaxBodyBytes: 16, Handlers: map[string]http.Handler{"POST /v1/retrieve": decode}})
	// declared too large: refused before the handler
	rec := do(h, "POST", "/v1/retrieve", strings.NewReader(strings.Repeat("x", 17)), nil)
	wantBody(t, rec, 413, `{"detail":"request body too large"}`)
	// undeclared (chunked) and too large: refused while reading
	req := httptest.NewRequest("POST", "/v1/retrieve", io.MultiReader(strings.NewReader(strings.Repeat("x", 40))))
	req.ContentLength = -1
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	wantBody(t, rr, 413, `{"detail":"request body too large"}`)
	if rec := do(h, "POST", "/v1/retrieve", strings.NewReader("small"), nil); rec.Code != 204 {
		t.Fatal(rec.Code)
	}
}

// --- not implemented, health, version, auth seam --------------------------

func TestUnimplementedOperationsAre501(t *testing.T) {
	h, _ := newServer(t, Options{Authenticator: keyed(t)})
	implemented := map[string]bool{"GET /health": true, "GET /v1/version": true}
	n := 0
	for _, op := range Operations {
		if implemented[op.Key()] {
			continue
		}
		path := strings.ReplaceAll(op.Pattern, "{job_id}", "abc123")
		rec := do(h, op.Method, path, strings.NewReader(`{}`), nil)
		wantBody(t, rec, 501, `{"detail":"`+DetailNotImplemented+`"}`)
		validError(t, rec.Body.Bytes())
		n++
	}
	if n != 14 || len(Operations) != 16 {
		t.Fatalf("%d unimplemented of %d operations; the plan has 16 with 2 implemented in P4", n, len(Operations))
	}
}

func TestHealth(t *testing.T) {
	h, _ := newServer(t, Options{Authenticator: refuseAll{}})
	rec := do(h, "GET", "/health", nil, nil)
	wantBody(t, rec, 200, `{"status":"ok"}`)
}

func TestVersion(t *testing.T) {
	h, _ := newServer(t, Options{Authenticator: keyless(t)})
	rec := do(h, "GET", "/v1/version", nil, nil)
	if rec.Code != 200 {
		t.Fatal(rec.Code)
	}
	if err := schemas.Validate("version_response.json", rec.Body.Bytes()); err != nil {
		t.Fatalf("%s: %v", rec.Body.String(), err)
	}
	var v map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &v)
	if v["impl"] != "go" || v["started_at"] != "2026-12-23T04:12:00Z" || v["python"] != "" {
		t.Fatalf("%v", v)
	}
}

// The seam with the real authenticator: Python's 401 without a usable key,
// the route's answer with one, and /health open either way.
func TestAuthSeam(t *testing.T) {
	h, _ := newServer(t, Options{Authenticator: keyed(t)})
	for _, hdr := range []map[string]string{nil, {"X-API-Key": "nope"}, {"X-API-Key": "k\xe9"}, {"Authorization": "Bearer " + testKey}} {
		rec := do(h, "GET", "/v1/version", nil, hdr)
		wantBody(t, rec, 401, `{"detail":"missing or invalid API key"}`)
		validError(t, rec.Body.Bytes())
	}
	if rec := do(h, "GET", "/v1/version", nil, map[string]string{"X-API-Key": testKey}); rec.Code != 200 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	if rec := do(h, "GET", "/health", nil, nil); rec.Code != 200 {
		t.Fatal(rec.Code)
	}
}

const testKey = "rk-httpapi-test-key"

func newAuth(t *testing.T, keys []string) *authn.Service {
	t.Helper()
	a, err := authn.New(authn.Config{
		APIKeys: settings.NewHidden(keys), DefaultRole: "user", IdentityProvider: "none",
		Store: aclstore.NewMemory(aclstore.MemoryData{}),
	})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func keyless(t *testing.T) *authn.Service { return newAuth(t, nil) }
func keyed(t *testing.T) *authn.Service   { return newAuth(t, []string{testKey}) }

func TestRootPath(t *testing.T) {
	h, _ := newServer(t, Options{RootPath: "/ragstack/t/api/"})
	for _, p := range []string{"/ragstack/t/api/health", "/health"} {
		if rec := do(h, "GET", p, nil, nil); rec.Code != 200 {
			t.Errorf("%s: %d", p, rec.Code)
		}
	}
	if rec := do(h, "GET", "/ragstack/t/apihealth", nil, nil); rec.Code != 404 {
		t.Errorf("prefix matched mid-segment: %d", rec.Code)
	}
}

// --- CORS ------------------------------------------------------------------

func TestCORSWildcard(t *testing.T) {
	h, _ := newServer(t, Options{AllowedOrigins: []string{"*"}})
	rec := do(h, "OPTIONS", "/v1/query", nil, map[string]string{
		"Origin": "https://ui.example", "Access-Control-Request-Method": "POST", "Access-Control-Request-Headers": "x-api-key,content-type"})
	if rec.Code != 200 || rec.Body.String() != "OK" {
		t.Fatal(rec.Code, rec.Body.String())
	}
	hd := rec.Header()
	if hd.Get("Access-Control-Allow-Origin") != "*" || hd.Get("Access-Control-Allow-Credentials") != "" ||
		hd.Get("Access-Control-Allow-Headers") != "x-api-key,content-type" || hd.Get("Access-Control-Max-Age") != "600" {
		t.Fatalf("%v", hd)
	}
	rec = do(h, "GET", "/health", nil, map[string]string{"Origin": "https://ui.example"})
	if rec.Header().Get("Access-Control-Allow-Origin") != "*" || rec.Header().Get("Access-Control-Expose-Headers") != "X-Request-Id, Retry-After" {
		t.Fatalf("%v", rec.Header())
	}
}

func TestCORSExplicit(t *testing.T) {
	h, _ := newServer(t, Options{AllowedOrigins: []string{"https://ui.example"}})
	rec := do(h, "GET", "/health", nil, map[string]string{"Origin": "https://ui.example"})
	hd := rec.Header()
	if hd.Get("Access-Control-Allow-Origin") != "https://ui.example" || hd.Get("Vary") != "Origin" || hd.Get("Access-Control-Allow-Credentials") != "true" {
		t.Fatalf("%v", hd)
	}
	rec = do(h, "OPTIONS", "/health", nil, map[string]string{"Origin": "https://evil.example", "Access-Control-Request-Method": "GET"})
	if rec.Code != 400 || rec.Body.String() != "Disallowed CORS origin" || rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatal(rec.Code, rec.Body.String(), rec.Header())
	}
	rec = do(h, "GET", "/health", nil, map[string]string{"Origin": "https://evil.example"})
	if rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("disallowed origin echoed")
	}
}

// --- deadline ----------------------------------------------------------------

func TestDeadlineEnforced(t *testing.T) {
	var sawDeadline time.Duration
	slow := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if dl, ok := r.Context().Deadline(); ok {
			sawDeadline = time.Until(dl)
		}
		<-r.Context().Done() // an outbound call honouring the request context
	})
	fast := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	h, _ := newServer(t, Options{Deadline: 80 * time.Millisecond,
		Handlers: map[string]http.Handler{"GET /v1/collections": slow, "GET /v1/jobs": fast}})
	start := time.Now()
	rec := do(h, "GET", "/v1/collections", nil, nil)
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("deadline not enforced: %v", el)
	}
	if sawDeadline <= 0 || sawDeadline > 80*time.Millisecond {
		t.Fatalf("handler deadline %v", sawDeadline)
	}
	if rec.Code != 503 || rec.Header().Get("Retry-After") != "5" {
		t.Fatal(rec.Code, rec.Header())
	}
	var e wire.Error
	_ = json.Unmarshal(rec.Body.Bytes(), &e)
	if e.Reason != "timeout" || e.RequestID != rec.Header().Get("X-Request-Id") || e.Detail != DetailDeadline {
		t.Fatalf("%s", rec.Body.String())
	}
	validError(t, rec.Body.Bytes())
	if rec := do(h, "GET", "/v1/jobs", nil, nil); rec.Code != 204 {
		t.Fatal(rec.Code)
	}
}

// --- tenant limiter ------------------------------------------------------------

func TestTenantLimiter(t *testing.T) {
	const max = 3
	var mu sync.Mutex
	inflight, peak := 0, 0
	gate := make(chan struct{})
	block := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		inflight++
		if inflight > peak {
			peak = inflight
		}
		mu.Unlock()
		<-gate
		mu.Lock()
		inflight--
		mu.Unlock()
		w.WriteHeader(204)
	})
	lim := quota.New(max, 150*time.Millisecond)
	h, _ := newServer(t, Options{Authenticator: tenantFromHeader{}, Limiter: lim,
		Handlers: map[string]http.Handler{"POST /v1/retrieve": block}})
	tenantA := map[string]string{"X-Tenant": "a"}

	// fill tenant a's slots
	var wg sync.WaitGroup
	codes := make(chan int, 16)
	for i := 0; i < max; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); codes <- do(h, "POST", "/v1/retrieve", nil, tenantA).Code }()
	}
	waitFor(t, func() bool { return lim.InFlight("a") == max })

	// a fourth request of tenant a waits the queue wait, then is refused
	start := time.Now()
	rec := do(h, "POST", "/v1/retrieve", nil, tenantA)
	waited := time.Since(start)
	wantBody(t, rec, 503, `{"detail":"tenant concurrency limit reached; retry later"}`)
	validError(t, rec.Body.Bytes())
	if rec.Header().Get("Retry-After") != "1" || rec.Header().Get("X-Request-Id") == "" {
		t.Fatalf("%v", rec.Header())
	}
	if waited < 140*time.Millisecond {
		t.Fatalf("refused after %v, before the queue wait", waited)
	}

	// another tenant is not affected
	done := make(chan int, 1)
	go func() { done <- do(h, "POST", "/v1/retrieve", nil, map[string]string{"X-Tenant": "b"}).Code }()
	waitFor(t, func() bool { return lim.InFlight("b") == 1 })

	// a queued request gets the slot when one frees within the wait
	queued := make(chan int, 1)
	go func() { queued <- do(h, "POST", "/v1/retrieve", nil, tenantA).Code }()
	time.Sleep(30 * time.Millisecond)
	close(gate) // everything finishes
	if c := <-queued; c != 204 {
		t.Fatalf("queued request: %d", c)
	}
	wg.Wait()
	close(codes)
	for c := range codes {
		if c != 204 {
			t.Fatalf("holder got %d", c)
		}
	}
	if c := <-done; c != 204 {
		t.Fatal(c)
	}
	mu.Lock()
	defer mu.Unlock()
	if peak > max+1 { // max for a, plus one for b
		t.Fatalf("peak in-flight %d > %d", peak, max+1)
	}
	if lim.InFlight("a") != 0 {
		t.Fatal("slots leaked")
	}
}

// The request deadline bounds the queue wait.
func TestLimiterWaitBoundedByDeadline(t *testing.T) {
	gate := make(chan struct{})
	defer close(gate)
	// the holder ignores its own deadline, so only the waiter's can end the wait
	block := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-gate
		w.WriteHeader(204)
	})
	lim := quota.New(1, 10*time.Second)
	h, _ := newServer(t, Options{Authenticator: tenantFromHeader{}, Limiter: lim, Deadline: 300 * time.Millisecond,
		Handlers: map[string]http.Handler{"GET /v1/chunks": block}})
	go do(h, "GET", "/v1/chunks", nil, map[string]string{"X-Tenant": "a"})
	waitFor(t, func() bool { return lim.InFlight("a") == 1 })
	start := time.Now()
	rec := do(h, "GET", "/v1/chunks", nil, map[string]string{"X-Tenant": "a"})
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("waited %v despite the deadline", el)
	}
	wantBody(t, rec, 503, `{"detail":"tenant concurrency limit reached; retry later"}`)
}

func TestLimiterDisabledAtZero(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	h, _ := newServer(t, Options{Limiter: quota.New(0, 0), Handlers: map[string]http.Handler{"POST /v1/query": ok}})
	if rec := do(h, "POST", "/v1/query", nil, nil); rec.Code != 204 {
		t.Fatal(rec.Code)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for !cond() {
		select {
		case <-ctx.Done():
			t.Fatal("condition not reached")
		case <-time.After(2 * time.Millisecond):
		}
	}
}
