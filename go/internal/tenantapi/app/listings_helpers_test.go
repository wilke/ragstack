package app

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/embed"
	"github.com/ragstack/ragstack/internal/tenantapi/filters"
	"github.com/ragstack/ragstack/internal/tenantapi/retrieval"
	"github.com/ragstack/ragstack/internal/tenantapi/text"
	"github.com/ragstack/ragstack/internal/tenantapi/vector"
)

// The fixture testdata/gen_listings_golden.py wrote, and the fake stores
// that replay its in-memory stores under the scope the Go handlers hand
// them.

type lChunk struct {
	ID       string         `json:"id"`
	DocID    string         `json:"doc_id"`
	Metadata map[string]any `json:"metadata"`
}

type lCollection struct {
	ID       string   `json:"id"`
	Physical string   `json:"physical"`
	Failing  bool     `json:"failing"`
	Chunks   []lChunk `json:"chunks"`
}

type lCase struct {
	Name     string            `json:"name"`
	Path     string            `json:"path"`
	Who      *string           `json:"who"`
	Status   int               `json:"status"`
	Headers  map[string]string `json:"headers"`
	Response json.RawMessage   `json:"response"`
}

type lGolden struct {
	Derived     string              `json:"derived"`
	Model       string              `json:"model"`
	Keys        map[string]string   `json:"keys"`
	Tenants     map[string]string   `json:"tenants"`
	Roles       map[string]string   `json:"roles"`
	Allowlist   map[string][]string `json:"allowlist"`
	Order       []string            `json:"order"`
	Jobs        map[string]string   `json:"jobs"`
	Collections []lCollection       `json:"collections"`
	Cases       []lCase             `json:"cases"`
}

func loadListingsGolden(t testing.TB) *lGolden {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", "listings", "golden.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	dec.UseNumber()
	var g lGolden
	if err := dec.Decode(&g); err != nil {
		t.Fatal(err)
	}
	return &g
}

// lWorld is the store side: every collection's chunks, a record of every
// store call, and injectable failures.
type lWorld struct {
	cols map[string]*lCollection // by registry entry id

	mu      sync.Mutex
	calls   []lCall
	countVE error // when set, every vector count fails with it
	countTE error // when set, every text count fails with it
	listErr error // when set, every listing fails with it
	leaky   bool  // ListDocuments ignores the scope (a store that over-returns)
}

type lCall struct {
	Kind    string // vector.count, text.count, text.list
	Entry   string
	Tenants []string
	Limit   int
	Cursor  string
}

func newLWorld(g *lGolden) *lWorld {
	w := &lWorld{cols: map[string]*lCollection{}}
	for i := range g.Collections {
		w.cols[g.Collections[i].ID] = &g.Collections[i]
	}
	return w
}

func (w *lWorld) record(c lCall) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.calls = append(w.calls, c)
}

func (w *lWorld) taken() []lCall {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := w.calls
	w.calls = nil
	return out
}

func (w *lWorld) scoped(kind, entry string, s filters.Scoped) (lCall, error) {
	if err := s.For(entry); err != nil {
		return lCall{}, err
	}
	tenants, err := s.Tenants()
	if err != nil {
		return lCall{}, err
	}
	return lCall{Kind: kind, Entry: entry, Tenants: tenants}, nil
}

func (w *lWorld) count(entry string, tenants []string) int64 {
	allowed := map[string]bool{}
	for _, t := range tenants {
		allowed[t] = true
	}
	var n int64
	if c := w.cols[entry]; c != nil {
		for _, ch := range c.Chunks {
			if tn, _ := ch.Metadata["tenant_id"].(string); allowed[tn] {
				n++
			}
		}
	}
	return n
}

type lVectors struct{ w *lWorld }

func (v lVectors) Collection(entryID, physical string) (vector.Collection, error) {
	return &lVec{w: v.w, id: entryID, physical: physical}, nil
}
func (lVectors) Healthcheck(context.Context) error { return nil }
func (lVectors) Close()                            {}

type lVec struct {
	vector.Collection // methods the listings never call
	w                 *lWorld
	id, physical      string
}

func (c *lVec) Name() string    { return c.physical }
func (c *lVec) EntryID() string { return c.id }

func (c *lVec) CountTenants(_ context.Context, s filters.Scoped) (int64, error) {
	cl, err := c.w.scoped("vector.count", c.id, s)
	if err != nil {
		return 0, err
	}
	c.w.record(cl)
	if c.w.countVE != nil {
		return 0, c.w.countVE
	}
	if col := c.w.cols[c.id]; col != nil && col.Failing {
		return 0, &vector.Error{Kind: vector.KindUnreachable, Op: "count", Collection: c.physical}
	}
	return c.w.count(c.id, cl.Tenants), nil
}

type lTexts struct{ w *lWorld }

func (x lTexts) Store(entryID, index string) (text.Store, error) {
	return &lText{w: x.w, id: entryID, index: index}, nil
}

type lText struct {
	text.Store // methods the listings never call
	w          *lWorld
	id, index  string
}

func (x *lText) Index() string   { return x.index }
func (x *lText) EntryID() string { return x.id }

func (x *lText) CountTenants(_ context.Context, s filters.Scoped) (int64, error) {
	cl, err := x.w.scoped("text.count", x.id, s)
	if err != nil {
		return 0, err
	}
	x.w.record(cl)
	if x.w.countTE != nil {
		return 0, x.w.countTE
	}
	if col := x.w.cols[x.id]; col != nil && col.Failing {
		return 0, &text.Error{Op: "count", Index: x.index, Kind: text.KindUnreachable}
	}
	return x.w.count(x.id, cl.Tenants), nil
}

// chunkLevel is documents._CHUNK_LEVEL_KEYS.
var chunkLevel = map[string]bool{"content": true, "chunk_id": true, "doc_id": true, "start_char": true,
	"end_char": true, "chunk_index": true, "prev_chunk_id": true, "next_chunk_id": true}

// ListDocuments is InMemoryTextIndex.list_documents (stores/memory.py:268).
func (x *lText) ListDocuments(_ context.Context, s filters.Scoped, limit int, cursor string) (text.DocumentPage, error) {
	cl, err := x.w.scoped("text.list", x.id, s)
	if err != nil {
		return text.DocumentPage{}, err
	}
	cl.Limit, cl.Cursor = limit, cursor
	x.w.record(cl)
	if x.w.listErr != nil {
		return text.DocumentPage{}, x.w.listErr
	}
	col := x.w.cols[x.id]
	if col != nil && col.Failing {
		return text.DocumentPage{}, &text.Error{Op: "list_documents", Index: x.index, Kind: text.KindUnreachable}
	}
	allowed := map[string]bool{}
	for _, t := range cl.Tenants {
		allowed[t] = true
	}
	counts := map[string]int64{}
	exemplar := map[string]lChunk{}
	if col != nil {
		for _, ch := range col.Chunks {
			if tn, _ := ch.Metadata["tenant_id"].(string); !allowed[tn] && !x.w.leaky {
				continue
			}
			counts[ch.DocID]++
			if _, ok := exemplar[ch.DocID]; !ok {
				exemplar[ch.DocID] = ch
			}
		}
	}
	ids := make([]string, 0, len(exemplar))
	for id := range exemplar {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	start := 0
	if cursor != "" {
		anchor, err := text.DecodeCursor(cursor)
		if err != nil {
			return text.DocumentPage{}, err
		}
		start = sort.Search(len(ids), func(i int) bool { return ids[i] > anchor }) // bisect_right
	}
	end := start + limit
	if end > len(ids) {
		end = len(ids)
	}
	page := text.DocumentPage{Documents: []text.DocumentSummary{}}
	for _, id := range ids[start:end] {
		meta := map[string]any{}
		for k, v := range exemplar[id].Metadata {
			if !chunkLevel[k] {
				meta[k] = v
			}
		}
		source := ""
		if v, _ := meta["source_path"].(string); v != "" {
			source = v
		} else if v, _ := meta["filename"].(string); v != "" {
			source = v
		}
		page.Documents = append(page.Documents, text.DocumentSummary{DocID: id, Source: source,
			ChunkCount: counts[id], Metadata: meta})
	}
	if end > start && start+limit < len(ids) {
		page.NextCursor = text.EncodeCursor(ids[end-1])
	}
	return page, nil
}

type nopEmbedder struct{}

func (nopEmbedder) EmbedQuery(context.Context, string) ([]float64, error) { return []float64{0}, nil }

type listApp struct {
	*App
	w    *lWorld
	g    *lGolden
	logs *syncBuf
	dir  string
}

// newListApp builds the whole app over copies of the generator's registry,
// ACL and job databases and manifests, with the fake stores of a new world.
func newListApp(t testing.TB, extra map[string]string) *listApp {
	t.Helper()
	a, err := newListAppErr(t, extra)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// newListAppErr is newListApp returning Build's error.
func newListAppErr(t testing.TB, extra map[string]string) (*listApp, error) {
	t.Helper()
	return newListAppPrep(t, extra, nil)
}

// newListAppPrep is newListAppErr with prep run on the copied store files
// before the app is built (prep may be nil).
func newListAppPrep(t testing.TB, extra map[string]string, prep func(dir string)) (*listApp, error) {
	t.Helper()
	g := loadListingsGolden(t)
	dir := t.TempDir()
	src := filepath.Join("testdata", "listings")
	for _, n := range []string{"registry.db", "acl.db", "jobs.db"} {
		copyFile(t, filepath.Join(src, n), filepath.Join(dir, n))
	}
	mdir := filepath.Join(dir, "manifests")
	if err := os.Mkdir(mdir, 0o700); err != nil {
		t.Fatal(err)
	}
	ms, err := os.ReadDir(filepath.Join(src, "manifests"))
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range ms {
		copyFile(t, filepath.Join(src, "manifests", m.Name()), filepath.Join(mdir, m.Name()))
	}
	if prep != nil {
		prep(dir)
	}
	keys, _ := json.Marshal(mapKeys(g.Tenants))
	tenants, _ := json.Marshal(g.Tenants)
	roles, _ := json.Marshal(g.Roles)
	allow, _ := json.Marshal(g.Allowlist)
	env := map[string]string{
		"API_KEYS": string(keys), "API_KEY_TENANTS": string(tenants), "API_KEY_ROLES": string(roles),
		"TENANT_COLLECTIONS":       string(allow),
		"COLLECTION_STORE_BACKEND": "sqlite", "COLLECTION_STORE_PATH": filepath.Join(dir, "registry.db"),
		"USER_STORE_BACKEND": "sqlite", "USER_STORE_PATH": filepath.Join(dir, "acl.db"),
		"JOB_STORE_BACKEND": "sqlite", "JOB_STORE_PATH": filepath.Join(dir, "jobs.db"),
		"COLLECTION_MANIFEST_DIR":    mdir,
		"QDRANT_COLLECTION_EXPLICIT": g.Derived, "EMBEDDING_MODEL": g.Model, "EMBEDDING_MODEL_DIM": "4",
		"EMBEDDING_API": "sidecar", "GRAPH_BACKEND": "disabled",
		"REQUIRE_DURABLE_BACKENDS": "false", "TENANT_MAX_CONCURRENCY": "0",
	}
	for k, v := range extra {
		if v == "" {
			delete(env, k)
			continue
		}
		env[k] = v
	}
	st, probs := settings.Load(env)
	if len(probs) > 0 {
		t.Fatal(probs)
	}
	w := newLWorld(g)
	logs := &syncBuf{}
	a, err := Build(Config{Settings: st, Log: logs, Vector: lVectors{w}, Text: lTexts{w},
		Embedders: func(embed.Policy) (retrieval.QueryEmbedder, error) { return nopEmbedder{}, nil },
		Rerankers: noRerankers{}})
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { _ = a.Close() })
	w.taken()
	return &listApp{App: a, w: w, g: g, logs: logs, dir: dir}, nil
}

func (a *listApp) get(path, who string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", path, nil)
	if who != "" {
		key, ok := a.g.Keys[who]
		if !ok {
			key = "lk-not-a-key"
		}
		req.Header.Set("X-API-Key", key)
	}
	rec := httptest.NewRecorder()
	a.Handler.ServeHTTP(rec, req)
	return rec
}
