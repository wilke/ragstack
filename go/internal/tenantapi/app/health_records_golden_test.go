package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/filters"
	"github.com/ragstack/ragstack/internal/tenantapi/httpapi"
	"github.com/ragstack/ragstack/internal/tenantapi/rerank"
	"github.com/ragstack/ragstack/internal/tenantapi/text"
	"github.com/ragstack/ragstack/internal/tenantapi/vector"
)

// Request-path dependency verdicts against the Python sequences of
// testdata/gen_health_records_golden.py: a dependency goes down and comes
// back while real requests and deep-health reads interleave on a moved
// clock; every step's status and every deep-health check's name, ok, state,
// detail and latency nullness must be Python's, but for the listed text
// rules below.

type hrStep struct {
	Op   string  `json:"op"`
	Dep  string  `json:"dep"`
	Path string  `json:"path"`
	T    float64 `json:"t"`
}

type hrResult struct {
	Step     int       `json:"step"`
	Status   int       `json:"status"`
	Degraded *[]string `json:"degraded"`
	Sources  *int      `json:"sources"`
	Response *string   `json:"response"`
}

type hrSequence struct {
	Dep     string     `json:"dep"`
	Steps   []hrStep   `json:"steps"`
	Results []hrResult `json:"results"`
}

type hrGolden struct {
	Config    map[string]string `json:"config"`
	Retrieve  map[string]any    `json:"retrieve"`
	Sequences []hrSequence      `json:"sequences"`
}

// hrWorld is the outage switchboard of the stub dependencies and stores.
type hrWorld struct {
	mu   sync.Mutex
	down map[string]bool // "ce", "emb", "llm", "vector", "text"
}

func (w *hrWorld) isDown(k string) bool { w.mu.Lock(); defer w.mu.Unlock(); return w.down[k] }
func (w *hrWorld) set(k string, d bool) { w.mu.Lock(); w.down[k] = d; w.mu.Unlock() }

// hrStub is the generator's Stub, path for path.
func hrStub(w *hrWorld) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		answer := func(code int, body any) {
			b, _ := json.Marshal(body)
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(code)
			_, _ = rw.Write(b)
		}
		p := r.URL.Path
		prefix := strings.SplitN(strings.TrimPrefix(p, "/"), "/", 2)[0]
		if w.isDown(prefix) {
			answer(500, map[string]any{})
			return
		}
		var body map[string]any
		if r.Method == http.MethodPost {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
		}
		switch {
		case r.Method == http.MethodGet && (p == "/ce/ready" || p == "/emb/ready"):
			answer(200, map[string]any{"status": "ready"})
		case r.Method == http.MethodGet && p == "/llm/v1/models":
			answer(200, map[string]any{"object": "list", "data": []any{map[string]any{"id": "golden-llm", "object": "model"}}})
		case r.Method == http.MethodPost && p == "/ce/rerank":
			n := 0
			if k, ok := body["top_k"].(float64); ok && k > 0 {
				n = int(k)
			} else if d, ok := body["documents"].([]any); ok {
				n = len(d)
			}
			scores, idx := make([]float64, n), make([]int, n)
			for i := range n {
				scores[i], idx[i] = 1.0-0.1*float64(i), i
			}
			answer(200, map[string]any{"scores": scores, "indices": idx})
		case r.Method == http.MethodPost && p == "/emb/embed":
			texts, _ := body["texts"].([]any)
			embs := make([][]float64, len(texts))
			for i := range embs {
				embs[i] = []float64{0.1, 0.2, 0.3, 0.4}
			}
			answer(200, map[string]any{"embeddings": embs})
		case r.Method == http.MethodPost && p == "/llm/v1/chat/completions":
			answer(200, map[string]any{"id": "stub", "object": "chat.completion", "model": "golden-llm",
				"choices": []any{map[string]any{"index": 0, "finish_reason": "stop",
					"message": map[string]any{"role": "assistant", "content": "stub answer"}}}})
		default:
			answer(404, map[string]any{"detail": "Not Found"})
		}
	}))
}

// The stores: the admin golden's corpus, in memory; a "down" store fails
// every search and its probe as unreachable.
type hrVectors struct {
	w      *hrWorld
	corpus map[string]map[string][2]int
}

func (v hrVectors) Collection(entryID, physical string) (vector.Collection, error) {
	return &hrCollection{v: v, id: entryID, name: physical}, nil
}
func (v hrVectors) Healthcheck(context.Context) error {
	if v.w.isDown("vector") {
		return &vector.Error{Kind: vector.KindUnreachable, Op: "health"}
	}
	return nil
}
func (hrVectors) Close() {}

type hrCollection struct {
	vector.Collection
	v        hrVectors
	id, name string
}

func (c *hrCollection) Name() string    { return c.name }
func (c *hrCollection) EntryID() string { return c.id }

// chunks are the generator's chunks_for: (vector, text) chunks per tenant.
func hrChunks(corpus map[string]map[string][2]int, id string, leg int) []vector.Chunk {
	var out []vector.Chunk
	for tenant, n := range corpus[id] {
		for i := range n[leg] {
			out = append(out, vector.Chunk{ID: fmt.Sprintf("%s-%s-%d", id, tenant, i), DocID: id + "-" + tenant + "-doc",
				Content: fmt.Sprintf("text %s %s %d", id, tenant, i), EndChar: 10,
				Metadata: map[string]any{"tenant_id": tenant}})
		}
	}
	return out
}

func (c *hrCollection) Search(_ context.Context, s filters.Scoped, q vector.Query) ([]vector.ScoredChunk, error) {
	if c.v.w.isDown("vector") {
		return nil, &vector.Error{Kind: vector.KindUnreachable, Op: "search", Collection: c.name}
	}
	var out []vector.ScoredChunk
	for _, ch := range hrChunks(c.v.corpus, c.id, 0) {
		if s.Matches(ch.Metadata) && len(out) < q.TopK {
			out = append(out, vector.ScoredChunk{Chunk: ch, Score: 0.5})
		}
	}
	return out, nil
}

func (c *hrCollection) GetChunks(context.Context, filters.Scoped, []string) ([]vector.Chunk, error) {
	return nil, nil
}

type hrTexts struct {
	w      *hrWorld
	corpus map[string]map[string][2]int
}

func (x hrTexts) Store(entryID, index string) (text.Store, error) {
	return &hrIndex{x: x, id: entryID}, nil
}

type hrIndex struct {
	text.Store
	x  hrTexts
	id string
}

func (i *hrIndex) Probe(context.Context) error {
	if i.x.w.isDown("text") {
		return &text.Error{Kind: text.KindUnreachable, Op: "probe"}
	}
	return nil
}

func (i *hrIndex) Search(_ context.Context, _ string, topK int, s filters.Scoped) (text.SearchResult, error) {
	if i.x.w.isDown("text") {
		return text.SearchResult{}, &text.Error{Kind: text.KindUnreachable, Op: "search"}
	}
	var res text.SearchResult
	for _, ch := range hrChunks(i.x.corpus, i.id, 1) {
		if s.Matches(ch.Metadata) && len(res.Hits) < topK {
			res.Hits = append(res.Hits, text.Hit{ChunkID: ch.ID, DocID: ch.DocID, Content: ch.Content,
				EndChar: ch.EndChar, Metadata: ch.Metadata, Score: 1})
		}
	}
	return res, nil
}

func (i *hrIndex) SymbolGlossaries(context.Context, []string, filters.Scoped, time.Duration) (map[text.GlossaryKey]string, error) {
	return map[text.GlossaryKey]string{}, nil
}

// hrClock is the verdict cache's clock: a fixed origin plus the offset the
// sequence sets.
type hrClock struct{ off atomic.Int64 }

var hrOrigin = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func (c *hrClock) now() time.Time { return hrOrigin.Add(time.Duration(c.off.Load())) }
func (c *hrClock) set(t float64)  { c.off.Store(int64(t * float64(time.Second))) }

type hrApp struct {
	*App
	w     *hrWorld
	clock *hrClock
	key   string
	body  []byte
}

func newHRApp(t testing.TB, g *hrGolden, admin *adminGolden, mod func(*Config)) *hrApp {
	t.Helper()
	w := &hrWorld{down: map[string]bool{}}
	stub := hrStub(w)
	t.Cleanup(stub.Close)
	host := strings.TrimPrefix(stub.URL, "http://127.0.0.1:")
	dir := t.TempDir()
	for _, n := range []string{"registry.db", "acl.db"} {
		copyFile(t, filepath.Join("testdata", "admin", n), filepath.Join(dir, n))
	}
	env := map[string]string{
		"COLLECTION_STORE_PATH": filepath.Join(dir, "registry.db"),
		"USER_STORE_PATH":       filepath.Join(dir, "acl.db"),
		"LOG_LEVEL":             "CRITICAL",
	}
	for k, v := range g.Config {
		if k != "LOG_LEVEL" {
			env[k] = strings.ReplaceAll(v, "{stub}", host)
		}
	}
	st, probs := settings.Load(env)
	if len(probs) > 0 {
		t.Fatal(probs)
	}
	clock := &hrClock{}
	cfg := Config{Settings: st, Log: &syncBuf{},
		Vector: hrVectors{w: w, corpus: admin.Corpus}, Text: hrTexts{w: w, corpus: admin.Corpus},
		Clock: clock.now}
	if mod != nil {
		mod(&cfg)
	}
	a, err := Build(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	body, _ := json.Marshal(g.Retrieve)
	return &hrApp{App: a, w: w, clock: clock, key: admin.Keys["admin"], body: body}
}

func (a *hrApp) do(method, path string, body []byte) *httptest.ResponseRecorder {
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req := httptest.NewRequest(method, path, r)
	req.Header.Set("X-API-Key", a.key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	a.Handler.ServeHTTP(rec, req)
	return rec
}

// The text rules by which a Go deep-health detail differs from Python's.
var (
	// A request-path reason names no URL in Go (rerank.StatusError drops
	// httpx's "for url '...'").
	hrForURL = regexp.MustCompile(` for url '[^']*'`)
	// A store probe failure is a fixed classification in Go, never the
	// exception text.
	hrStoreExc = regexp.MustCompile(`^(qdrant|elasticsearch): StoreUnavailable: stub outage$`)
)

// hrCheck is one deep-health check as compared.
type hrCheck struct {
	Name, State, Detail string
	OK, NullLatency     bool
}

func hrHealth(t testing.TB, raw []byte, python bool) (string, []hrCheck, int) {
	t.Helper()
	var b struct {
		Status string `json:"status"`
		Checks []struct {
			Name      string   `json:"name"`
			OK        bool     `json:"ok"`
			State     string   `json:"state"`
			Detail    *string  `json:"detail"`
			LatencyMS *float64 `json:"latency_ms"`
		} `json:"checks"`
	}
	if err := json.Unmarshal(raw, &b); err != nil {
		t.Fatalf("not JSON: %s", raw)
	}
	listed := 0
	var out []hrCheck
	for _, c := range b.Checks {
		d := ""
		if c.Detail != nil {
			d = stubAddr.ReplaceAllString(*c.Detail, "127.0.0.1:<stub>")
		}
		if python {
			if n := hrForURL.ReplaceAllString(d, ""); n != d {
				d, listed = n, listed+1
			}
			if m := hrStoreExc.FindStringSubmatch(d); m != nil {
				d, listed = m[1]+": unreachable", listed+1
			}
		}
		out = append(out, hrCheck{Name: c.Name, OK: c.OK, State: c.State, Detail: d, NullLatency: c.LatencyMS == nil})
	}
	return b.Status, out, listed
}

func loadHRGolden(t testing.TB) *hrGolden {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "admin", "health_records.json"))
	if err != nil {
		t.Fatal(err)
	}
	var g hrGolden
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	return &g
}

// TestHealthRecordsGolden replays every Python sequence.
func TestHealthRecordsGolden(t *testing.T) {
	g := *loadHRGolden(t)
	admin := loadAdminGolden(t)
	var calls, healths, listed int
	for _, seq := range g.Sequences {
		t.Run(seq.Dep, func(t *testing.T) {
			a := newHRApp(t, &g, admin, nil)
			want := map[int]hrResult{}
			for _, r := range seq.Results {
				want[r.Step] = r
			}
			for i, s := range seq.Steps {
				switch s.Op {
				case "clock":
					a.clock.set(s.T)
				case "down", "up":
					a.w.set(s.Dep, s.Op == "down")
				case "call":
					calls++
					py := want[i]
					rec := a.do(http.MethodPost, s.Path, a.body)
					var body struct {
						Degraded []struct {
							Component string `json:"component"`
						} `json:"degraded"`
						Sources []json.RawMessage `json:"sources"`
					}
					_ = json.Unmarshal(rec.Body.Bytes(), &body)
					comps := []string{}
					for _, d := range body.Degraded {
						comps = append(comps, d.Component)
					}
					if rec.Code != py.Status {
						t.Errorf("step %d %s: status python %d go %d (%s)", i, s.Path, py.Status, rec.Code, rec.Body.String())
						continue
					}
					if py.Degraded != nil && strings.Join(*py.Degraded, ",") != strings.Join(comps, ",") {
						t.Errorf("step %d %s: degraded python %v go %v", i, s.Path, *py.Degraded, comps)
					}
					if py.Sources != nil && rec.Code == 200 && *py.Sources != len(body.Sources) {
						t.Errorf("step %d %s: sources python %d go %d", i, s.Path, *py.Sources, len(body.Sources))
					}
				case "health":
					healths++
					py := want[i]
					rec := a.do(http.MethodGet, "/v1/health/deep", nil)
					if rec.Code != py.Status {
						t.Errorf("step %d health: status python %d go %d", i, py.Status, rec.Code)
						continue
					}
					ps, pc, n := hrHealth(t, []byte(*py.Response), true)
					gs, gc, _ := hrHealth(t, rec.Body.Bytes(), false)
					listed += n
					if ps != gs {
						t.Errorf("step %d health: status python %s go %s", i, ps, gs)
					}
					if len(pc) != len(gc) {
						t.Fatalf("step %d health: %d checks python, %d go", i, len(pc), len(gc))
					}
					for k := range pc {
						if pc[k].Name == "doi_resolver" { // both disabled here; detail texts differ by design (diffDOI)
							pc[k].Detail, gc[k].Detail = "", ""
						}
						if pc[k] != gc[k] {
							t.Errorf("step %d health: check %d\n   python %+v\n   go     %+v", i, k, pc[k], gc[k])
						}
					}
				}
			}
		})
	}
	t.Logf("health records golden: %d sequences, %d real calls, %d deep-health reads; %d details compared after a listed text rule",
		len(g.Sequences), calls, healths, listed)
}

// overrideRerankers is the server's reranker source with one per-request
// override id, "override-ce", that answers the server's own client but
// reports it as not shared (as a registry override is).
type overrideRerankers struct{ inner httpapi.Rerankers }

func (o overrideRerankers) ForRequest(id string) (rerank.Reranker, bool, error) {
	if id == "override-ce" {
		r, _, err := o.inner.ForRequest("")
		return r, false, err
	}
	return o.inner.ForRequest(id)
}

func (a *hrApp) reranker(t *testing.T) hrCheck {
	t.Helper()
	rec := a.do(http.MethodGet, "/v1/health/deep", nil)
	_, cs, _ := hrHealth(t, rec.Body.Bytes(), false)
	for _, c := range cs {
		if c.Name == "reranker" {
			return c
		}
	}
	t.Fatal("no reranker check")
	return hrCheck{}
}

// TestHealthRecordsStrictAndOverride: a strict (rerank_required) failure is
// recorded with its 503; a per-request override's outcome is not recorded
// (_maybe_rerank's `shared`), and the server's own next call is.
func TestHealthRecordsStrictAndOverride(t *testing.T) {
	g, admin := loadHRGolden(t), loadAdminGolden(t)
	a := newHRApp(t, g, admin, func(c *Config) {
		rr, err := newRerankers(c.Settings, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		c.Rerankers = overrideRerankers{rr}
	})
	body := func(extra map[string]any) []byte {
		m := map[string]any{}
		for k, v := range g.Retrieve {
			m[k] = v
		}
		for k, v := range extra {
			m[k] = v
		}
		b, _ := json.Marshal(m)
		return b
	}
	if c := a.reranker(t); c.State != "ok" || c.NullLatency {
		t.Fatalf("baseline %+v", c)
	}
	a.w.set("ce", true)
	a.clock.set(1)
	if rec := a.do(http.MethodPost, "/v1/retrieve", body(map[string]any{"reranker": "override-ce"})); rec.Code != 200 ||
		!strings.Contains(rec.Body.String(), `"component":"rerank"`) {
		t.Fatalf("override: %d %s", rec.Code, rec.Body.String())
	}
	if c := a.reranker(t); c.State != "ok" || strings.Contains(c.Detail, "[request path]") {
		t.Fatalf("an override's failure was recorded: %+v", c)
	}
	if rec := a.do(http.MethodPost, "/v1/retrieve", body(map[string]any{"rerank_required": true})); rec.Code != 503 {
		t.Fatalf("strict: %d %s", rec.Code, rec.Body.String())
	}
	if c := a.reranker(t); c.State != "down" || !c.NullLatency || !strings.HasSuffix(c.Detail, "[request path]") ||
		strings.Contains(c.Detail, "127.0.0.1") {
		t.Fatalf("strict failure not recorded: %+v", c)
	}
	a.w.set("ce", false)
	a.clock.set(2)
	if rec := a.do(http.MethodPost, "/v1/query", body(map[string]any{"reranker": "override-ce"})); rec.Code != 200 {
		t.Fatalf("override query: %d %s", rec.Code, rec.Body.String())
	}
	if c := a.reranker(t); c.State != "down" {
		t.Fatalf("an override's success was recorded: %+v", c)
	}
	if rec := a.do(http.MethodPost, "/v1/query", body(nil)); rec.Code != 200 {
		t.Fatalf("query: %d %s", rec.Code, rec.Body.String())
	}
	if c := a.reranker(t); c.State != "ok" || c.Detail != "last rerank call succeeded [request path]" {
		t.Fatalf("the server reranker's success on /v1/query was not recorded: %+v", c)
	}
}
