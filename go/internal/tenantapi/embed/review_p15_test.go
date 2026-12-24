package embed

// Regression tests for the P15 review findings (PR #1098).

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ragstack/ragstack/internal/settings"
)

func mustSettings(t *testing.T, env map[string]string) *settings.Settings {
	t.Helper()
	st, probs := settings.Load(env)
	if len(probs) > 0 {
		t.Fatal(probs)
	}
	return st
}

// Finding 1: Embedders built without a Transport share one bounded
// transport; building 300 of them leaves a bounded number of connections
// and no goroutine growth.
func TestEmbeddersShareOneTransport(t *testing.T) {
	var open atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		okVec(w, "[1,2]")
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		switch s {
		case http.StateNew:
			open.Add(1)
		case http.StateClosed, http.StateHijacked:
			open.Add(-1)
		}
	}
	srv.Start()
	defer srv.Close()
	runtime.GC()
	g0 := runtime.NumGoroutine()
	for i := 0; i < 300; i++ {
		e, err := New(openaiPolicy(srv.URL), Config{Logger: quietLog(), APIKey: settings.NewHidden(testKey)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.EmbedQuery(context.Background(), "q"); err != nil {
			t.Fatal(err)
		}
	}
	if n := open.Load(); n > 2 {
		t.Errorf("300 embedders left %d connections open, want <= 2", n)
	}
	if d := runtime.NumGoroutine() - g0; d > 6 {
		t.Errorf("goroutines grew by %d", d)
	}
	if sharedTransport.MaxConnsPerHost == 0 || sharedTransport.IdleConnTimeout == 0 {
		t.Error("the shared transport must be bounded")
	}
}

// Finding 2: a collection's own embedding endpoints go through the one
// allowlist gate (strict by default) before any client is built; the
// tenant's own endpoints are trusted.
func TestRegistryEmbeddingEndpointsGated(t *testing.T) {
	var hits atomic.Int32
	var auth atomic.Value
	auth.Store("")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		auth.Store(r.Header.Get("Authorization"))
		okVec(w, "[1,2,3,4]")
	}))
	defer srv.Close()
	spec := func(eps ...string) map[string]any {
		return map[string]any{"id": "c1", "collection": "phys_c1", "embedding_api": "openai", "embedding_model": "m1",
			"embedding_model_dim": 4, "embedding_endpoints": eps}
	}
	env := map[string]string{"EMBEDDING_API": "openai", "EMBEDDING_MODEL": "m1", "EMBEDDING_MODEL_DIM": "4",
		"OPENAI_API_KEY": testKey, "EMBEDDING_SIDECAR_URL": "http://127.0.0.1:1"}

	// Default allowlist ["http://localhost","http://127.0.0.1"], strict:
	// another port on 127.0.0.1 is refused, nothing is sent.
	st := mustSettings(t, env)
	_, err := ResolvePolicy(st, loadEntry(t, spec(srv.URL+"/v"), ""))
	var ee *Error
	if !errors.As(err, &ee) || ee.Kind != KindConfig || err.Error() != "collection 'c1': its embedding endpoint is not permitted by model_url_allowlist" {
		t.Fatalf("strict default: %v", err)
	}
	if !strings.Contains(ee.Endpoint, strings.TrimPrefix(srv.URL, "http://")) {
		t.Errorf("Endpoint for the log: %q", ee.Endpoint)
	}
	for _, u := range []string{"http://[127.0.0.1]:1", "http://u:pw@127.0.0.1/", "http://evil.com[::1]:80"} {
		if _, err := ResolvePolicy(st, loadEntry(t, spec(u), "")); err == nil {
			t.Errorf("%s: allowed", u)
		}
	}
	// One endpoint of a pool that is not permitted refuses the policy.
	stHP := mustSettings(t, merge(env, map[string]string{"MODEL_URL_ALLOWLIST": fmt.Sprintf("[%q]", srv.URL)}))
	if _, err := ResolvePolicy(stHP, loadEntry(t, spec(srv.URL, "http://localhost:6333"), "")); err == nil {
		t.Error("a pool with one refused endpoint must be refused")
	}
	// host:port entry: allowed, and the call goes out with the key.
	p, err := ResolvePolicy(stHP, loadEntry(t, spec(srv.URL+"/v"), ""))
	if err != nil {
		t.Fatal(err)
	}
	e, err := New(p, ConfigFromSettings(stHP))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.EmbedQuery(context.Background(), "q"); err != nil || hits.Load() != 1 || auth.Load() != "Bearer "+testKey {
		t.Fatalf("allowed endpoint: %v hits=%d", err, hits.Load())
	}
	// Migration aid: Python's rule.
	stAny := mustSettings(t, merge(env, map[string]string{"MODEL_URL_ALLOWLIST_PORTLESS_ANY": "true"}))
	if _, err := ResolvePolicy(stAny, loadEntry(t, spec(srv.URL+"/v"), "")); err != nil {
		t.Fatalf("portless-any: %v", err)
	}
	// The tenant's own endpoint is trusted even when the allowlist would
	// refuse it.
	stOwn := mustSettings(t, merge(env, map[string]string{"EMBEDDING_ENDPOINTS": srv.URL + "/v/"}))
	if _, err := ResolvePolicy(stOwn, loadEntry(t, spec(srv.URL+"/v"), "")); err != nil {
		t.Fatalf("tenant's own endpoint: %v", err)
	}
	// The default collection (no entry) is the tenant's settings: not gated.
	if _, err := ResolvePolicy(mustSettings(t, merge(env, map[string]string{"EMBEDDING_ENDPOINTS": srv.URL})), nil); err != nil {
		t.Fatalf("default collection: %v", err)
	}
}

func merge(a, b map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}

// Finding 4: a null inside a vector, or a null vector, is an error, never 0.
func TestNullEmbeddingComponentsRefused(t *testing.T) {
	for _, c := range []struct {
		api, body string
	}{
		{APIOpenAI, `{"data":[{"index":0,"embedding":[1,null]}]}`},
		{APIOpenAI, `{"data":[{"index":0,"embedding":null}]}`},
		{APISidecar, `{"embeddings":[[1,null]]}`},
		{APISidecar, `{"embeddings":[null]}`},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, c.body) }))
		p := openaiPolicy(srv.URL)
		p.VectorDim = 0 // not even the dimension check may hide it
		if c.api == APISidecar {
			p.API, p.Model = APISidecar, ""
		}
		e, err := New(p, Config{Logger: quietLog()})
		if err != nil {
			t.Fatal(err)
		}
		v, err := e.EmbedQuery(context.Background(), "q")
		var ee *Error
		if !errors.As(err, &ee) || ee.Kind != KindBadResponse {
			t.Errorf("%s %s: %v %v", c.api, c.body, v, err)
		}
		srv.Close()
	}
}

// Finding 5: a reserved key in a hand-built extra body is refused at
// request build, never sent as a duplicate JSON key.
func TestReservedExtraBodyKeysRefused(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		okVec(w, "[1,2]")
	}))
	defer srv.Close()
	for _, c := range []struct {
		extra, query map[string]any
	}{
		{map[string]any{"model": "EVIL"}, nil},
		{map[string]any{"input": []any{"other"}}, nil},
		{map[string]any{"encoding_format": "base64"}, nil},
		{nil, map[string]any{"model": "EVIL2"}},
		{nil, map[string]any{"encoding_format": 1}},
	} {
		p := openaiPolicy(srv.URL)
		if c.extra != nil {
			p.ExtraBody = c.extra
		}
		p.QueryExtraBody = c.query
		e, err := New(p, Config{Logger: quietLog()})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.EmbedQuery(context.Background(), "q"); !IsConfig(err) {
			t.Errorf("%v %v: %v", c.extra, c.query, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("%d requests sent", hits.Load())
	}
	p := openaiPolicy(srv.URL)
	p.ExtraBody = map[string]any{"encoding_format": "float", "dimensions": 2}
	e, _ := New(p, Config{Logger: quietLog()})
	if _, err := e.EmbedQuery(context.Background(), "q"); err != nil {
		t.Fatalf("encoding_format=float: %v", err)
	}
}

// Finding 5: no verb prints an endpoint's userinfo or the key.
func TestFormatRedactsEmbedder(t *testing.T) {
	p := openaiPolicy("http://user:URLPASSWORD@h:1/p", "http://u2:PW2@h:2/")
	e, err := New(p, Config{Logger: quietLog(), APIKey: settings.NewHidden(testKey)})
	if err != nil {
		t.Fatal(err)
	}
	s := fmt.Sprintf("%v|%+v|%#v|%s|%v|%+v|%#v|%v", e, e, e, e, p, p, p, &p)
	for _, bad := range []string{"URLPASSWORD", "PW2", testKey} {
		if strings.Contains(s, bad) {
			t.Errorf("%q printed: %s", bad, s)
		}
	}
	if !strings.Contains(s, "h:1") || !strings.Contains(s, "api_key_set:true") {
		t.Errorf("redacted view: %s", s)
	}
}

// Finding 6: an endpoint with a query or fragment is refused; a path
// prefix is fine. Upstream status text in errors is bounded.
func TestEmbedBaseURLAndStatusText(t *testing.T) {
	for _, u := range []string{"http://h:1/x?y=1", "http://h:1/#"} {
		if _, err := New(openaiPolicy(u), Config{Logger: quietLog()}); !IsConfig(err) {
			t.Errorf("%s: %v", u, err)
		}
	}
	if _, err := New(openaiPolicy("http://h:1/router/v"), Config{Logger: quietLog()}); err != nil {
		t.Errorf("path prefix: %v", err)
	}
	long := "500 " + strings.Repeat("y", 300) + "\x1b[31m"
	if got := statusLine(500, long); len([]rune(got)) > 64 || strings.ContainsRune(got, 0x1b) {
		t.Errorf("statusLine: %q", got)
	}
	if got := statusLine(502, "\x00 "); got != "502" {
		t.Errorf("statusLine of control text: %q", got)
	}
}
