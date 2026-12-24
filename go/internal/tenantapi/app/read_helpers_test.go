package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/embed"
	"github.com/ragstack/ragstack/internal/tenantapi/filters"
	"github.com/ragstack/ragstack/internal/tenantapi/rerank"
	"github.com/ragstack/ragstack/internal/tenantapi/retrieval"
	"github.com/ragstack/ragstack/internal/tenantapi/text"
	"github.com/ragstack/ragstack/internal/tenantapi/vector"
)

// The fixture the Python generator wrote (testdata/gen_read_golden.py).

type gChunk struct {
	ID             string         `json:"id"`
	DocID          string         `json:"doc_id"`
	Content        string         `json:"content"`
	Metadata       map[string]any `json:"metadata"`
	StartChar      int64          `json:"start_char"`
	EndChar        int64          `json:"end_char"`
	SymbolGlossary string         `json:"symbol_glossary"`
}

type gRank struct {
	ID    string
	Score float64
}

func (r *gRank) UnmarshalJSON(b []byte) error {
	var pair []json.RawMessage
	if err := json.Unmarshal(b, &pair); err != nil || len(pair) != 2 {
		return errors.New("a ranking entry is [id, score]")
	}
	if err := json.Unmarshal(pair[0], &r.ID); err != nil {
		return err
	}
	return json.Unmarshal(pair[1], &r.Score)
}

type gCollection struct {
	ID       string             `json:"id"`
	Physical string             `json:"physical"`
	Chunks   []gChunk           `json:"chunks"`
	Vector   map[string][]gRank `json:"vector"`
	Text     map[string][]gRank `json:"text"`
}

type gCase struct {
	Name        string            `json:"name"`
	Method      string            `json:"method"`
	Path        string            `json:"path"`
	Who         *string           `json:"who"`
	Body        *string           `json:"body"`
	ContentType string            `json:"content_type"`
	Status      int               `json:"status"`
	Headers     map[string]string `json:"headers"`
	Response    json.RawMessage   `json:"response"`
}

type golden struct {
	Derived     string            `json:"derived"`
	Keys        map[string]string `json:"keys"`
	Tenants     map[string]string `json:"tenants"`
	Roles       map[string]string `json:"roles"`
	Collections []gCollection     `json:"collections"`
	Cases       []gCase           `json:"cases"`
}

func loadGolden(t testing.TB) *golden {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", "read", "golden.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	dec.UseNumber() // metadata numbers stay as written (2020, not 2020.0)
	var g golden
	if err := dec.Decode(&g); err != nil {
		t.Fatal(err)
	}
	return &g
}

// world is the fake store side of one test: every collection's chunks and
// rankings, and a record of every call that reached a store, an embedder or
// a reranker.
type world struct {
	cols    map[string]*gCollection // by registry entry id
	queries map[string]int
	byIndex []string

	mu       sync.Mutex
	calls    []call
	handles  []string // "vector|text <entry id> <physical name>"
	vecErr   error    // returned by every vector Search / GetChunks
	textErr  error    // returned by every text Search
	embedErr error
	block    chan struct{} // when set, a store call waits for it or the context
	leaky    bool          // GetChunks ignores the scope (a store that over-returns)
}

type call struct {
	Kind    string // vector.search, vector.get, text.search, text.glossary, embed, rerank
	Entry   string
	Tenants []string
	Must    int // conditions bound into the scope, tenant excluded
	IDs     []string
	TopK    int
}

func newWorld(g *golden) *world {
	w := &world{cols: map[string]*gCollection{}, queries: map[string]int{}}
	for i := range g.Collections {
		c := &g.Collections[i]
		w.cols[c.ID] = c
		for q := range c.Vector {
			if _, ok := w.queries[q]; !ok {
				w.queries[q] = len(w.byIndex)
				w.byIndex = append(w.byIndex, q)
			}
		}
	}
	return w
}

func (w *world) record(c call) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.calls = append(w.calls, c)
}

func (w *world) taken() []call {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := append([]call(nil), w.calls...)
	w.calls = nil
	return out
}

func (w *world) wait(ctx context.Context) error {
	w.mu.Lock()
	b := w.block
	w.mu.Unlock()
	if b == nil {
		return nil
	}
	select {
	case <-b:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (w *world) scopeCall(kind, entry string, s filters.Scoped) (call, error) {
	if err := s.For(entry); err != nil {
		return call{}, err
	}
	tenants, err := s.Tenants()
	if err != nil {
		return call{}, err
	}
	must, mustNot, err := s.Clauses()
	if err != nil {
		return call{}, err
	}
	return call{Kind: kind, Entry: entry, Tenants: tenants, Must: len(must) + len(mustNot)}, nil
}

// --- vector ---------------------------------------------------------------

type fakeVectors struct{ w *world }

func (f fakeVectors) Collection(entryID, physical string) (vector.Collection, error) {
	f.w.mu.Lock()
	f.w.handles = append(f.w.handles, "vector "+entryID+" "+physical)
	f.w.mu.Unlock()
	return &fakeCollection{w: f.w, id: entryID, physical: physical}, nil
}
func (fakeVectors) Healthcheck(context.Context) error { return nil }
func (fakeVectors) Close()                            {}

// fakeCollection embeds the interface for the methods the read routes never
// call (they would panic on the nil).
type fakeCollection struct {
	vector.Collection
	w            *world
	id, physical string
}

func (c *fakeCollection) Name() string    { return c.physical }
func (c *fakeCollection) EntryID() string { return c.id }

func vchunk(c gChunk) vector.Chunk {
	return vector.Chunk{ID: c.ID, DocID: c.DocID, Content: c.Content, StartChar: c.StartChar,
		EndChar: c.EndChar, Metadata: c.Metadata}
}

func (c *fakeCollection) chunk(id string) (gChunk, bool) {
	col := c.w.cols[c.id]
	if col == nil {
		return gChunk{}, false
	}
	for _, ch := range col.Chunks {
		if ch.ID == id {
			return ch, true
		}
	}
	return gChunk{}, false
}

func (c *fakeCollection) Search(ctx context.Context, scope filters.Scoped, q vector.Query) ([]vector.ScoredChunk, error) {
	cl, err := c.w.scopeCall("vector.search", c.id, scope)
	if err != nil {
		return nil, err
	}
	cl.TopK = q.TopK
	c.w.record(cl)
	if err := c.w.wait(ctx); err != nil {
		return nil, err
	}
	if c.w.vecErr != nil {
		return nil, c.w.vecErr
	}
	col := c.w.cols[c.id]
	if col == nil || len(q.Vector) == 0 || int(q.Vector[0]) < 0 {
		return nil, nil
	}
	var out []vector.ScoredChunk
	for _, r := range col.Vector[c.w.byIndex[int(q.Vector[0])]] {
		ch, _ := c.chunk(r.ID)
		if !scope.Matches(ch.Metadata) {
			continue
		}
		out = append(out, vector.ScoredChunk{Chunk: vchunk(ch), Score: r.Score})
		if len(out) == q.TopK {
			break
		}
	}
	return out, nil
}

func (c *fakeCollection) GetChunks(ctx context.Context, scope filters.Scoped, ids []string) ([]vector.Chunk, error) {
	if err := scope.CheckChunkKeys(); err != nil {
		return nil, err
	}
	cl, err := c.w.scopeCall("vector.get", c.id, scope)
	if err != nil {
		return nil, err
	}
	cl.IDs = append([]string(nil), ids...)
	c.w.record(cl)
	if err := c.w.wait(ctx); err != nil {
		return nil, err
	}
	if c.w.vecErr != nil {
		return nil, c.w.vecErr
	}
	seen := map[string]bool{}
	var out []vector.Chunk
	for _, id := range ids {
		ch, ok := c.chunk(id)
		if !ok || seen[id] {
			continue
		}
		seen[id] = true
		if c.w.leaky || scope.Matches(ch.Metadata) {
			out = append(out, vchunk(ch))
		}
	}
	return out, nil
}

// --- text -----------------------------------------------------------------

type fakeTexts struct{ w *world }

func (f fakeTexts) Store(entryID, index string) (text.Store, error) {
	f.w.mu.Lock()
	f.w.handles = append(f.w.handles, "text "+entryID+" "+index)
	f.w.mu.Unlock()
	return &fakeIndex{w: f.w, id: entryID}, nil
}

type fakeIndex struct {
	text.Store
	w  *world
	id string
}

func (x *fakeIndex) Search(ctx context.Context, query string, topK int, s filters.Scoped) (text.SearchResult, error) {
	cl, err := x.w.scopeCall("text.search", x.id, s)
	if err != nil {
		return text.SearchResult{}, err
	}
	cl.TopK = topK
	x.w.record(cl)
	if err := x.w.wait(ctx); err != nil {
		return text.SearchResult{}, err
	}
	if x.w.textErr != nil {
		return text.SearchResult{}, x.w.textErr
	}
	var res text.SearchResult
	col := x.w.cols[x.id]
	if col == nil {
		return res, nil
	}
	for _, r := range col.Text[query] {
		var ch gChunk
		for _, c := range col.Chunks {
			if c.ID == r.ID {
				ch = c
			}
		}
		if !s.Matches(ch.Metadata) {
			continue
		}
		res.Hits = append(res.Hits, text.Hit{ChunkID: ch.ID, DocID: ch.DocID, Content: ch.Content,
			StartChar: ch.StartChar, EndChar: ch.EndChar, Metadata: ch.Metadata,
			SymbolGlossary: ch.SymbolGlossary, Score: r.Score})
		if len(res.Hits) == topK {
			break
		}
	}
	return res, nil
}

func (x *fakeIndex) SymbolGlossaries(ctx context.Context, ids []string, s filters.Scoped, _ time.Duration) (map[text.GlossaryKey]string, error) {
	cl, err := x.w.scopeCall("text.glossary", x.id, s)
	if err != nil {
		return nil, err
	}
	cl.IDs = append([]string(nil), ids...)
	x.w.record(cl)
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	allowed := map[string]bool{}
	for _, t := range cl.Tenants {
		allowed[t] = true
	}
	out := map[text.GlossaryKey]string{}
	if col := x.w.cols[x.id]; col != nil {
		for _, c := range col.Chunks {
			tenant, _ := c.Metadata["tenant_id"].(string)
			if want[c.ID] && c.SymbolGlossary != "" && allowed[tenant] {
				out[text.GlossaryKey{Tenant: tenant, ChunkID: c.ID}] = c.SymbolGlossary
			}
		}
	}
	return out, nil
}

// --- embedder and reranker -------------------------------------------------

// fakeEmbedder prepares the text as the real embedder does (the policy's
// normalisation and size rule) and answers a vector naming the query.
type fakeEmbedder struct {
	w *world
	p embed.Policy
}

func (e fakeEmbedder) EmbedQuery(ctx context.Context, q string) ([]float64, error) {
	e.w.record(call{Kind: "embed"})
	if e.w.embedErr != nil {
		return nil, e.w.embedErr
	}
	q = e.p.Prepared(q, embed.RoleQuery)
	if i, ok := e.w.queries[q]; ok {
		return []float64{float64(i)}, nil
	}
	return []float64{-1}, nil
}

func (w *world) embedders(p embed.Policy) (retrieval.QueryEmbedder, error) {
	return fakeEmbedder{w, p}, nil
}

// noRerankers is a server with reranking off and an empty model registry
// (what the generator's Python app has).
type noRerankers struct{ def rerank.Reranker }

func (n noRerankers) ForRequest(id string) (rerank.Reranker, bool, error) {
	return rerank.ForRequest(rerank.EmptyModels(), nil, id, n.def, rerank.Env{})
}

// --- the app under test -----------------------------------------------------

type readApp struct {
	*App
	w    *world
	g    *golden
	logs *syncBuf
	st   *settings.Settings
}

func copyFile(t testing.TB, from, to string) {
	t.Helper()
	b, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// newReadApp builds the whole app over copies of the generator's registry
// and ACL databases (the real readers), with the fake stores of w. extra
// overrides settings; mod, when given, changes the Config before Build.
func newReadApp(t testing.TB, extra map[string]string, mod func(*Config)) *readApp {
	t.Helper()
	g := loadGolden(t)
	dir := t.TempDir()
	for _, n := range []string{"registry.db", "acl.db"} {
		copyFile(t, filepath.Join("testdata", "read", n), filepath.Join(dir, n))
	}
	keys, _ := json.Marshal(mapKeys(g.Tenants))
	tenants, _ := json.Marshal(g.Tenants)
	roles, _ := json.Marshal(g.Roles)
	env := map[string]string{
		"API_KEYS": string(keys), "API_KEY_TENANTS": string(tenants), "API_KEY_ROLES": string(roles),
		"COLLECTION_STORE_BACKEND": "sqlite", "COLLECTION_STORE_PATH": filepath.Join(dir, "registry.db"),
		"USER_STORE_BACKEND": "sqlite", "USER_STORE_PATH": filepath.Join(dir, "acl.db"),
		"QDRANT_COLLECTION_EXPLICIT": g.Derived, "GRAPH_BACKEND": "disabled",
		"REQUIRE_DURABLE_BACKENDS": "false", "TENANT_MAX_CONCURRENCY": "0",
	}
	for k, v := range extra {
		env[k] = v
	}
	st, probs := settings.Load(env)
	if len(probs) > 0 {
		t.Fatal(probs)
	}
	w := newWorld(g)
	logs := &syncBuf{}
	c := Config{Settings: st, Log: logs, Vector: fakeVectors{w}, Text: fakeTexts{w},
		Embedders: w.embedders, Rerankers: noRerankers{}}
	if mod != nil {
		mod(&c)
	}
	a, err := Build(c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	w.taken()
	return &readApp{App: a, w: w, g: g, logs: logs, st: st}
}

func mapKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func (a *readApp) do(method, path, who, contentType string, body io.Reader) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, body)
	if who != "" {
		key, ok := a.g.Keys[who]
		if !ok {
			key = "gk-not-a-key"
		}
		req.Header.Set("X-API-Key", key)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	a.Handler.ServeHTTP(rec, req)
	return rec
}

func (a *readApp) retrieve(who string, body any) *httptest.ResponseRecorder {
	b, _ := json.Marshal(body)
	return a.do("POST", "/v1/retrieve", who, "application/json", bytes.NewReader(b))
}

func (a *readApp) chunks(who, query string) *httptest.ResponseRecorder {
	return a.do("GET", "/v1/chunks"+query, who, "", nil)
}

// normalise is the JSON normalisation both sides get before the byte
// comparison: parsed and re-encoded (sorted keys, one number spelling),
// with every request_id value replaced.
func normalise(t testing.TB, raw []byte) string {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return "not JSON: " + string(raw)
	}
	var walk func(any) any
	walk = func(x any) any {
		switch m := x.(type) {
		case map[string]any:
			for k, e := range m {
				if k == "request_id" {
					m[k] = "<request id>"
				} else {
					m[k] = walk(e)
				}
			}
		case []any:
			for i := range m {
				m[i] = walk(m[i])
			}
		}
		return x
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(walk(v)); err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(buf.String())
}

func detail(t testing.TB, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var e struct {
		Detail any `json:"detail"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil {
		t.Fatalf("body is not JSON: %s", rec.Body.String())
	}
	s, _ := e.Detail.(string)
	return s
}
