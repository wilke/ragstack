package retrieval

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"runtime"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/tenantapi/filters"
	"github.com/ragstack/ragstack/internal/tenantapi/rerank"
	"github.com/ragstack/ragstack/internal/tenantapi/text"
	"github.com/ragstack/ragstack/internal/tenantapi/vector"
)

var quietLog = slog.New(slog.NewTextHandler(io.Discard, nil))

// readable is a test Readable (production uses the tenancy package's type).
type readable struct {
	id      string
	tenants []string
}

func (r readable) ReadableTenants() []string { return r.tenants }
func (r readable) CollectionID() string      { return r.id }

// mustScope is a scope over the empty filter, made for collection id.
func mustScope(t testing.TB, id string, tenants ...string) filters.Scoped {
	t.Helper()
	e, err := filters.Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	s, err := e.Scope(readable{id, tenants})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// fixture chunk, as the generator writes it.
type fxChunk struct {
	ID             string         `json:"id"`
	DocID          string         `json:"doc_id"`
	Content        string         `json:"content"`
	Metadata       map[string]any `json:"metadata"`
	StartChar      int64          `json:"start_char"`
	EndChar        int64          `json:"end_char"`
	SymbolGlossary string         `json:"symbol_glossary"`
}

type fxCollection struct {
	ID       string              `json:"id"`
	Universe []fxChunk           `json:"universe"`
	Vector   map[string][]string `json:"vector"`
	Text     map[string][]string `json:"text"`
}

// calls records every store / reranker call, safe for concurrent legs.
type calls struct {
	mu       sync.Mutex
	vector   []string
	text     []string
	get      map[string][][]string
	glossary map[string][][]string
	passages [][]string
}

func newCalls() *calls {
	return &calls{get: map[string][][]string{}, glossary: map[string][][]string{}}
}

func callKey(cid, query string, k int) string { return cid + "|" + query + "|" + strconv.Itoa(k) }

func (c *calls) sortedVector() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := append([]string(nil), c.vector...)
	sort.Strings(out)
	return out
}

func (c *calls) sortedText() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := append([]string(nil), c.text...)
	sort.Strings(out)
	return out
}

// fakeVector serves a fixture collection: the ranked ids per query, cut to
// the requested limit, as Qdrant would. GetChunks deliberately does NOT
// filter by tenant (a broken store), so the retrieval package's own scope
// re-check is what keeps foreign neighbours out.
type fakeVector struct {
	cid     string
	byID    map[string]fxChunk
	ranked  map[string][]string
	queries []string
	calls   *calls
}

func newFakeVector(col fxCollection, queries []string, cl *calls) *fakeVector {
	f := &fakeVector{cid: col.ID, byID: map[string]fxChunk{}, ranked: col.Vector, queries: queries, calls: cl}
	for _, c := range col.Universe {
		f.byID[c.ID] = c
	}
	return f
}

func vchunk(c fxChunk) vector.Chunk {
	return vector.Chunk{ID: c.ID, DocID: c.DocID, Content: c.Content, StartChar: c.StartChar,
		EndChar: c.EndChar, Metadata: c.Metadata}
}

func (f *fakeVector) Search(ctx context.Context, scope filters.Scoped, q vector.Query) ([]vector.ScoredChunk, error) {
	if _, err := scope.Tenants(); err != nil {
		return nil, err
	}
	query := f.queries[int(q.Vector[0])]
	f.calls.mu.Lock()
	f.calls.vector = append(f.calls.vector, callKey(f.cid, query, q.TopK))
	f.calls.mu.Unlock()
	ids := f.ranked[query]
	if len(ids) > q.TopK {
		ids = ids[:q.TopK]
	}
	out := make([]vector.ScoredChunk, len(ids))
	for i, id := range ids {
		out[i] = vector.ScoredChunk{Chunk: vchunk(f.byID[id]), Score: 1 - float64(i)*0.01}
	}
	return out, nil
}

func (f *fakeVector) GetChunks(ctx context.Context, scope filters.Scoped, ids []string) ([]vector.Chunk, error) {
	if err := scope.CheckChunkKeys(); err != nil {
		return nil, err
	}
	f.calls.mu.Lock()
	f.calls.get[f.cid] = append(f.calls.get[f.cid], append([]string(nil), ids...))
	f.calls.mu.Unlock()
	var out []vector.Chunk
	for _, id := range ids {
		if c, ok := f.byID[id]; ok {
			out = append(out, vchunk(c))
		}
	}
	return out, nil
}

type fakeText struct {
	cid    string
	byID   map[string]fxChunk
	ranked map[string][]string
	calls  *calls
}

func newFakeText(col fxCollection, cl *calls) *fakeText {
	f := &fakeText{cid: col.ID, byID: map[string]fxChunk{}, ranked: col.Text, calls: cl}
	for _, c := range col.Universe {
		f.byID[c.ID] = c
	}
	return f
}

func (f *fakeText) Search(ctx context.Context, query string, topK int, s filters.Scoped) (text.SearchResult, error) {
	if _, err := s.Tenants(); err != nil {
		return text.SearchResult{}, err
	}
	f.calls.mu.Lock()
	f.calls.text = append(f.calls.text, callKey(f.cid, query, topK))
	f.calls.mu.Unlock()
	ids := f.ranked[query]
	if len(ids) > topK {
		ids = ids[:topK]
	}
	var res text.SearchResult
	for i, id := range ids {
		c := f.byID[id]
		res.Hits = append(res.Hits, text.Hit{ChunkID: c.ID, DocID: c.DocID, Content: c.Content,
			StartChar: c.StartChar, EndChar: c.EndChar, Metadata: c.Metadata,
			SymbolGlossary: c.SymbolGlossary, Score: 9 - float64(i)*0.1})
	}
	return res, nil
}

func (f *fakeText) SymbolGlossaries(ctx context.Context, ids []string, s filters.Scoped, timeout time.Duration) (map[text.GlossaryKey]string, error) {
	tenants, err := s.Tenants()
	if err != nil {
		return nil, err
	}
	f.calls.mu.Lock()
	f.calls.glossary[f.cid] = append(f.calls.glossary[f.cid], append([]string(nil), ids...))
	f.calls.mu.Unlock()
	in := map[string]bool{}
	for _, t := range tenants {
		in[t] = true
	}
	out := map[text.GlossaryKey]string{}
	for _, id := range ids {
		c, ok := f.byID[id]
		if !ok || c.SymbolGlossary == "" {
			continue
		}
		owner := fmt.Sprint(c.Metadata["tenant_id"])
		if in[owner] {
			out[text.GlossaryKey{Tenant: owner, ChunkID: id}] = c.SymbolGlossary
		}
	}
	return out, nil
}

type fakeEmbedder struct{ queries []string }

func (f fakeEmbedder) EmbedQuery(ctx context.Context, q string) ([]float64, error) {
	for i, v := range f.queries {
		if v == q {
			return []float64{float64(i)}, nil
		}
	}
	return nil, fmt.Errorf("fake embedder: unknown query %q", q)
}

// FakeReranker is the generator's FakeReranker: a coarse hash of each
// passage, ties broken by pool index.
type FakeReranker struct {
	model   string
	include bool
	fail    string
	calls   *calls
}

func passageScore(p string) float64 {
	sum := sha1.Sum([]byte(p))
	h, _ := strconv.ParseUint(hex.EncodeToString(sum[:])[:8], 16, 64)
	return float64(h%7) / 7.0
}

func (f *FakeReranker) Score(ctx context.Context, query string, cands []rerank.Candidate, topK int) ([]rerank.Result, error) {
	ps := make([]string, len(cands))
	for i, c := range cands {
		ps[i] = rerank.Passage(c, f.include)
	}
	if f.calls != nil {
		f.calls.mu.Lock()
		f.calls.passages = append(f.calls.passages, ps)
		f.calls.mu.Unlock()
	}
	switch f.fail {
	case "connect":
		return nil, &rerank.TransportError{Class: "ConnectError", Msg: "boom"}
	case "invalid":
		return nil, &rerank.InvalidResponseError{Class: "ValueError", Msg: "rerank response invalid: no results"}
	}
	res := make([]rerank.Result, len(cands))
	for i := range cands {
		res[i] = rerank.Result{Index: i, Score: passageScore(ps[i])}
	}
	sort.SliceStable(res, func(a, b int) bool { return res[a].Score > res[b].Score })
	if topK != rerank.NoTopK && len(res) > topK {
		res = res[:topK]
	}
	return res, nil
}

func (f *FakeReranker) Model() string               { return f.model }
func (f *FakeReranker) IncludeSymbolGlossary() bool { return f.include }

// noLeak fails the test if goroutines started during fn are still alive
// shortly after it returns.
func noLeak(t *testing.T, fn func()) {
	t.Helper()
	before := runtime.NumGoroutine()
	fn()
	deadline := time.Now().Add(2 * time.Second)
	for {
		n := runtime.NumGoroutine()
		if n <= before {
			return
		}
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<16)
			buf = buf[:runtime.Stack(buf, true)]
			t.Fatalf("goroutine leak: %d before, %d after\n%s", before, n, buf)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
