package rerank

// Regression tests for the P15 review findings (PR #1098).

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
)

const reviewKey = "rk-REVIEW-SECRET-9999"

func twoCands() []Candidate {
	return []Candidate{{Content: "PRIVATE-DOC-a"}, {Content: "PRIVATE-DOC-b"}}
}

// countingServer counts the connections the server holds open.
func countingServer(t *testing.T, h http.HandlerFunc) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var open atomic.Int32
	srv := httptest.NewUnstartedServer(h)
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		switch s {
		case http.StateNew:
			open.Add(1)
		case http.StateClosed, http.StateHijacked:
			open.Add(-1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)
	return srv, &open
}

// Finding 1: 300 per-request overrides share one transport: a bounded
// number of connections and no goroutine growth.
func TestOverridesShareOneTransport(t *testing.T) {
	for _, prov := range []string{"vllm", "sidecar"} {
		t.Run(prov, func(t *testing.T) {
			srv, open := countingServer(t, func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				if strings.HasSuffix(r.URL.Path, "/v1/rerank") {
					io.WriteString(w, `{"results":[{"index":0,"relevance_score":1},{"index":1,"relevance_score":0}]}`)
					return
				}
				io.WriteString(w, `{"scores":[1,0],"indices":[0,1]}`)
			})
			st := mustSettings(t, map[string]string{"MODEL_URL_ALLOWLIST": fmt.Sprintf(`[%q]`, srv.URL)})
			st.RerankerAPIKey = settings.NewHidden(reviewKey)
			models := regFor(t, srv.URL, prov)
			runtime.GC()
			g0 := runtime.NumGoroutine()
			for i := 0; i < 300; i++ {
				r, _, err := ForRequest(models, st, "x", nil, Env{Logger: quietLog()})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := r.Score(context.Background(), "q", twoCands(), NoTopK); err != nil {
					t.Fatal(err)
				}
			}
			if n := open.Load(); n > 2 {
				t.Errorf("300 overrides left %d connections open on the server, want <= 2", n)
			}
			if d := runtime.NumGoroutine() - g0; d > 6 {
				t.Errorf("goroutines grew by %d after 300 overrides", d)
			}
		})
	}
	if sidecarTransport.MaxConnsPerHost == 0 || vllmTransport.MaxIdleConnsPerHost == 0 || vllmTransport.IdleConnTimeout == 0 {
		t.Error("the shared transports must be bounded")
	}
}

func mustSettings(t *testing.T, env map[string]string) *settings.Settings {
	t.Helper()
	st, probs := settings.Load(env)
	if len(probs) > 0 {
		t.Fatal(probs)
	}
	return st
}

// Finding 2: with the default allowlist and the strict default rule, a
// registered model on another loopback port is refused before any request
// (and the key is never sent); the detail names neither the allowlist nor
// the URL; the server-side log has the URL without userinfo.
func TestRegistryEntryStrictPortByDefault(t *testing.T) {
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer other.Close()
	st := mustSettings(t, nil) // default ["http://localhost","http://127.0.0.1"]
	st.RerankerAPIKey = settings.NewHidden(reviewKey)
	for _, prov := range []string{"vllm", "sidecar"} {
		_, _, err := ForRequest(regFor(t, other.URL, prov), st, "x", nil, Env{Logger: quietLog()})
		var re *RequestError
		if !errors.As(err, &re) || re.Status != 400 {
			t.Fatalf("%s: %v", prov, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatal("a refused endpoint was called")
	}
	var lb bytes.Buffer
	st2 := mustSettings(t, map[string]string{"MODEL_URL_ALLOWLIST": `["http://opuser:OPPASS@internal-host.example:8011","http://ok:1"]`})
	_, _, err := ForRequest(regFor(t, "http://u:ENTRYPASS@elsewhere:1/x", "vllm"), st2, "x", nil,
		Env{Logger: slog.New(slog.NewTextHandler(&lb, nil))})
	if err == nil || err.Error() != "model 'x': its endpoint is not permitted by model_url_allowlist" {
		t.Fatalf("detail: %v", err)
	}
	if !strings.Contains(lb.String(), "model=x") || strings.Contains(lb.String(), "elsewhere") {
		t.Errorf("the refusal is logged with the entry name and no URL: %s", lb.String())
	}
	for _, bad := range []string{"OPPASS", "ENTRYPASS", "opuser", "internal-host"} {
		if strings.Contains(err.Error()+lb.String(), bad) {
			t.Errorf("%q leaked: %v | %s", bad, err, lb.String())
		}
	}
	// The migration aid restores Python's rule.
	st3 := mustSettings(t, map[string]string{"MODEL_URL_ALLOWLIST_PORTLESS_ANY": "true"})
	if _, _, err := ForRequest(regFor(t, other.URL, "vllm"), st3, "x", nil, Env{Logger: quietLog()}); err != nil {
		t.Fatalf("portless-any: %v", err)
	}
}

// Finding 3: bracket tricks are refused through the override path.
func TestRegistryEntryBracketHostsRefused(t *testing.T) {
	st := mustSettings(t, map[string]string{"MODEL_URL_ALLOWLIST": `["http://127.0.0.1","http://localhost","http://evil.com"]`,
		"MODEL_URL_ALLOWLIST_PORTLESS_ANY": "true"})
	for _, u := range []string{"http://[127.0.0.1]", "http://[localhost]", "http://evil.com[::1]:80"} {
		if _, _, err := ForRequest(regFor(t, u, "sidecar"), st, "x", nil, Env{Logger: quietLog()}); err == nil {
			t.Errorf("%s: allowed", u)
		}
	}
}

// Finding 6: a base URL with a query or fragment is refused (it would turn
// the call into a different operation); a path prefix is fine.
func TestBaseURLWithQueryOrFragmentRefused(t *testing.T) {
	var seen atomic.Value
	seen.Store("")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Store(r.URL.String())
		io.WriteString(w, `{"scores":[1,0],"indices":[0,1]}`)
	}))
	defer srv.Close()
	st := mustSettings(t, map[string]string{"MODEL_URL_ALLOWLIST": fmt.Sprintf(`[%q]`, srv.URL)})
	for _, u := range []string{srv.URL + "/other_index/_close?x=", srv.URL + "/other_index/_doc#"} {
		for _, prov := range []string{"vllm", "sidecar"} {
			r, _, err := ForRequest(regFor(t, u, prov), st, "x", nil, Env{Logger: quietLog()})
			if err == nil {
				r.Score(context.Background(), "q", twoCands(), NoTopK)
				t.Errorf("%s %s: accepted", prov, u)
			}
		}
	}
	if seen.Load() != "" {
		t.Fatalf("the server saw %v", seen.Load())
	}
	if _, err := NewVLLM(VLLMConfig{BaseURL: srv.URL + "/r?x=1", Model: "m"}); err == nil {
		t.Error("NewVLLM must refuse a query")
	}
	if _, err := NewSidecar(SidecarConfig{BaseURL: srv.URL + "?x=1"}).Score(context.Background(), "q", twoCands(), NoTopK); err == nil {
		t.Error("a sidecar with a query in its base URL must refuse to call")
	}
	r, _, err := ForRequest(regFor(t, srv.URL+"/prefix", "sidecar"), st, "x", nil, Env{Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Score(context.Background(), "q", twoCands(), NoTopK); err != nil || seen.Load() != "/prefix/rerank" {
		t.Fatalf("path prefix: %v %v", err, seen.Load())
	}
}

// Finding 4: a null score, a short or an empty answer is never "ranked":
// non-strict keeps the fused order with a degraded entry, strict is
// unavailable.
func TestNullAndShortRerankAnswers(t *testing.T) {
	cases := []struct {
		provider, body string
	}{
		{"sidecar", `{"scores":[null,null],"indices":[1,0]}`},
		{"sidecar", `{"scores":[0.5,null],"indices":[1,0]}`},
		{"sidecar", `{"scores":[],"indices":[]}`},
		{"sidecar", `{"scores":[0.9],"indices":[1]}`},
		{"vllm", `{"results":[{"index":0,"relevance_score":null},{"index":1,"relevance_score":1}]}`},
		{"vllm", `{"results":[{"index":0,"relevance_score":1}]}`},
		{"vllm", `{"results":[]}`},
	}
	for _, c := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, c.body) }))
		var r Reranker = NewSidecar(SidecarConfig{BaseURL: srv.URL, Model: "sc"})
		if c.provider == "vllm" {
			r = mustVLLM(t, VLLMConfig{BaseURL: srv.URL, Model: "m", Logger: quietLog()})
		}
		a, err := Apply(context.Background(), r, "q", twoCands(), ApplyOptions{TopK: NoTopK, Logger: quietLog()})
		if err != nil || a.Reranked || len(a.Degraded) != 1 || a.Results != nil {
			t.Errorf("%s %s non-strict: reranked=%v results=%v degraded=%v err=%v", c.provider, c.body, a.Reranked, a.Results, a.Degraded, err)
		}
		a, err = Apply(context.Background(), r, "q", twoCands(), ApplyOptions{TopK: NoTopK, Strict: true, Logger: quietLog()})
		var ue *UnavailableError
		if !errors.As(err, &ue) || a.Reranked {
			t.Errorf("%s %s strict: reranked=%v err=%v", c.provider, c.body, a.Reranked, err)
		}
		srv.Close()
	}
	// A sidecar answering exactly the top_k asked for is still fine.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"scores":[0.9],"indices":[1]}`)
	}))
	defer srv.Close()
	res, err := NewSidecar(SidecarConfig{BaseURL: srv.URL}).Score(context.Background(), "q", twoCands(), 1)
	if err != nil || len(res) != 1 || res[0].Index != 1 {
		t.Fatalf("top_k=1: %v %v", res, err)
	}
}

type panicky struct {
	mode  *string
	calls *int
}

func (p panicky) Score(context.Context, string, []Candidate, int) ([]Result, error) {
	*p.calls++
	switch *p.mode {
	case "panic":
		panic("boom")
	case "fail":
		return nil, &HTTPError{Status: 500}
	}
	return []Result{{0, 1}}, nil
}
func (panicky) Model() string               { return "p" }
func (panicky) IncludeSymbolGlossary() bool { return false }

// Finding 5: a panic in the half-open trial releases the trial slot.
func TestBreakerTrialPanicReleasesSlot(t *testing.T) {
	now := time.Unix(0, 0)
	mode, calls := "fail", 0
	ch := &Chain{Primary: panicky{&mode, &calls}, Fallback: NewSidecar(SidecarConfig{BaseURL: "http://127.0.0.1:1"}),
		PrimaryID: "p", FallbackID: "f", Breaker: NewBreaker(1, time.Minute, "p", func() time.Time { return now }, quietLog())}
	ch.Breaker.RecordFailure(false)
	if ch.Breaker.State() != BreakerOpen {
		t.Fatal(ch.Breaker.State())
	}
	now = now.Add(2 * time.Minute)
	mode = "panic"
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("the panic must propagate")
			}
		}()
		ch.ScoreWithOutcome(context.Background(), "q", twoCands(), NoTopK, false)
	}()
	mode = "ok"
	before := calls
	_, out, err := ch.ScoreWithOutcome(context.Background(), "q", twoCands(), NoTopK, false)
	if err != nil || calls != before+1 || out.Used != "p" || ch.Breaker.State() != BreakerClosed {
		t.Fatalf("after a panicking trial: calls=%d out=%+v err=%v state=%s", calls-before, out, err, ch.Breaker.State())
	}
}

// Finding 5: no verb prints a URL's userinfo or the key.
func TestFormatRedactsClients(t *testing.T) {
	u := "http://user:URLPASS@h:1/r?token=QTOKEN#frag"
	v := mustVLLM(t, VLLMConfig{BaseURL: "http://user:URLPASS@h:1/r", Model: "m", APIKey: settings.NewHidden(reviewKey), Logger: quietLog()})
	s := NewSidecar(SidecarConfig{BaseURL: u})
	ch := &Chain{Primary: v, Fallback: s, PrimaryID: "m", FallbackID: "f", Breaker: NewBreaker(3, time.Minute, "m", nil, quietLog())}
	var all []string
	for _, x := range []any{v, s, ch, *ch, Describe(ch)} {
		all = append(all, fmt.Sprintf("%v|%+v|%#v|%s", x, x, x, x))
	}
	joined := strings.Join(all, "\n")
	for _, bad := range []string{"URLPASS", reviewKey, "QTOKEN", "frag"} {
		if strings.Contains(joined, bad) {
			t.Errorf("%q printed: %s", bad, joined)
		}
	}
	if !strings.Contains(joined, "h:1") {
		t.Errorf("the redacted URL should still be shown: %s", joined)
	}
}

// Finding 6: upstream free text in errors is bounded and has no control
// characters; error.type is kept.
func TestUpstreamErrorTextBounded(t *testing.T) {
	long := strings.Repeat("x", 500)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Model-Router-Request-Id", "rid-"+long)
		w.WriteHeader(503)
		fmt.Fprintf(w, `{"error":{"type":"busy\u001b[31m\u0007 %s","message":"FREE TEXT %s"}}`, long, long)
	}))
	defer srv.Close()
	v := mustVLLM(t, VLLMConfig{BaseURL: srv.URL, Model: "m", Logger: quietLog()})
	_, err := v.Score(context.Background(), "q", twoCands(), NoTopK)
	var h *HTTPError
	if !errors.As(err, &h) || !strings.HasPrefix(h.ErrorType, "busy[31m") || len([]rune(h.ErrorType)) > 64 || len([]rune(h.RequestID)) > 128 {
		t.Fatalf("%#v", err)
	}
	reason := DegradedReason(err)
	if strings.ContainsAny(reason+err.Error(), "\x1b\x07") || strings.Contains(reason+err.Error(), "FREE TEXT") || len([]rune(reason)) > 200 {
		t.Errorf("reason %q / error %q", reason, err.Error())
	}
	if got := upstreamText(" a\x00b c\x9bd\n ", 3); got != "abc" {
		t.Errorf("upstreamText: %q", got)
	}
	if got := DegradedReason(errors.New("bad \x1b[2Jthing")); strings.ContainsRune(got, 0x1b) {
		t.Errorf("DegradedReason keeps a control char: %q", got)
	}
}
