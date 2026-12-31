package vector

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/filters"
)

type capturedRequest struct {
	Server      string  `json:"server"`
	Method      string  `json:"method"`
	Path        string  `json:"path"`
	Query       string  `json:"query"`
	APIKey      *string `json:"api_key"`
	ContentType *string `json:"content_type"`
	Body        string  `json:"body"`
}

type captures struct {
	Tenant string   `json:"tenant"`
	Extra  []string `json:"extra"`
	APIKey string   `json:"api_key"`
	Search []struct {
		Filters    string          `json:"filters"`
		Exclude    bool            `json:"exclude_boilerplate"`
		Vector     string          `json:"vector"`
		TopK       int             `json:"top_k"`
		HNSWEF     *int            `json:"hnsw_ef"`
		Collection string          `json:"collection"`
		Request    capturedRequest `json:"request"`
	} `json:"search"`
	Retrieve []struct {
		IDs        []string        `json:"ids"`
		Filters    string          `json:"filters"`
		Collection string          `json:"collection"`
		Request    capturedRequest `json:"request"`
	} `json:"retrieve"`
	Count []struct {
		Tenants    []string          `json:"tenants"`
		Collection string            `json:"collection"`
		Result     int64             `json:"result"`
		Requests   []capturedRequest `json:"requests"`
	} `json:"count"`
	Routed []struct {
		Collection string            `json:"collection"`
		HNSWEF     *int              `json:"hnsw_ef"`
		Requests   []capturedRequest `json:"requests"`
	} `json:"routed"`
	Healthcheck []capturedRequest `json:"healthcheck"`
	PointIDs    []struct {
		ChunkID string `json:"chunk_id"`
		Tenant  string `json:"tenant"`
		ID      string `json:"id"`
	} `json:"point_ids"`
}

// The vectors of gen_python_captures.py, as Python's float literals.
var captureVectors = map[string][]float64{
	"simple": {0.1, -0.2, 0.3, 1.0, 0.0, -1.0},
	"awkward": {
		1e-05, 9.99e-06, -1e-05, 1e-07, 1.5e-07, 1e15, 9999999999999998.0, 1e16,
		1.5e16, -2.5e20, 5e-324, 2.2250738585072014e-308, 1.7976931348623157e308,
		0.30000000000000004, 123456.789, negZero(), 0.1000000014901161193847656,
		3.4028234663852886e38, 1.401298464324817e-45, 100.0, 12345678901234567.0,
		0.0001, 0.001, 1e21, 1e22, 1.0000000000000002,
	},
}

func negZero() float64 { z := 0.0; return -z }

func loadCaptures(t *testing.T) captures {
	t.Helper()
	raw, err := os.ReadFile("testdata/python_captures.json")
	if err != nil {
		t.Fatal(err)
	}
	var c captures
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

type tenantSet []string

func (s tenantSet) ReadableTenants() []string { return s }
func (s tenantSet) CollectionID() string      { return testEntry }

// testEntry is the registry entry id of the tests' handles and scopes. It is
// deliberately not a physical collection name used anywhere in the tests.
const testEntry = "entry-1"

// scopedFrom is the router's construction: Parse, optional exclusion, Scope
// over (tenant, "public", extras...).
func scopedFrom(t *testing.T, c captures, raw string, exclude bool) filters.Scoped {
	t.Helper()
	e, err := filters.Parse(json.RawMessage(raw))
	if err != nil {
		t.Fatalf("parse %s: %v", raw, err)
	}
	if exclude {
		e = e.WithExcludeBoilerplate()
	}
	s, err := e.Scope(append(tenantSet{c.Tenant, "public"}, c.Extra...))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func scopeOf(t *testing.T, tenants ...string) filters.Scoped {
	t.Helper()
	s, err := filters.Expr{}.Scope(tenantSet(tenants))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// recorder is an httptest server that records every request and answers
// from a canned table, like the Python generator's.
type recorder struct {
	name string
	srv  *httptest.Server
	mu   sync.Mutex
	got  []capturedRequest
	// failExact makes the exact count of this collection answer as Qdrant
	// does when the count's ?timeout= expires (500, "... timed out ...").
	failExact string
	// reply overrides the canned answer when set.
	reply func(w http.ResponseWriter, r *http.Request, body []byte) bool
}

func newRecorder(t *testing.T, name string) *recorder {
	rec := &recorder{name: name}
	rec.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		cr := capturedRequest{Server: name, Method: r.Method, Path: r.URL.EscapedPath(), Query: r.URL.RawQuery, Body: string(body)}
		if k := r.Header.Get("api-key"); k != "" {
			cr.APIKey = &k
		}
		if ct := r.Header.Get("Content-Type"); ct != "" {
			cr.ContentType = &ct
		}
		rec.mu.Lock()
		rec.got = append(rec.got, cr)
		reply := rec.reply
		rec.mu.Unlock()
		if reply != nil && reply(w, r, body) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		p := r.URL.Path
		switch {
		case strings.HasSuffix(p, "/points/query"):
			io.WriteString(w, `{"status":"ok","time":0,"result":{"points":[]}}`)
		case strings.HasSuffix(p, "/points/count"):
			if rec.failExact != "" && strings.Contains(p, rec.failExact) && strings.Contains(string(body), `"exact":true`) {
				w.WriteHeader(http.StatusInternalServerError)
				io.WriteString(w, qdrantCountTimeoutBody)
				return
			}
			io.WriteString(w, `{"status":"ok","time":0,"result":{"count":7}}`)
		case strings.HasSuffix(p, "/points"):
			io.WriteString(w, `{"status":"ok","time":0,"result":[]}`)
		case p == "/collections":
			io.WriteString(w, `{"status":"ok","time":0,"result":{"collections":[]}}`)
		default:
			w.WriteHeader(404)
			io.WriteString(w, `{"status":{"error":"not found"},"time":0}`)
		}
	}))
	t.Cleanup(rec.srv.Close)
	return rec
}

func (r *recorder) take() []capturedRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.got
	r.got = nil
	return out
}

func newTestPool(t *testing.T, cfg Config) *Pool {
	t.Helper()
	p, err := NewPool(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

func compareRequest(t *testing.T, label string, got, want capturedRequest) {
	t.Helper()
	if got.Method != want.Method || got.Path != want.Path || got.Query != want.Query {
		t.Errorf("%s: got %s %s?%s, want %s %s?%s", label, got.Method, got.Path, got.Query, want.Method, want.Path, want.Query)
	}
	if got.Body != want.Body {
		t.Errorf("%s: body differs\n got %s\nwant %s", label, got.Body, want.Body)
	}
	if (got.APIKey == nil) != (want.APIKey == nil) || (got.APIKey != nil && *got.APIKey != *want.APIKey) {
		t.Errorf("%s: api-key header differs", label)
	}
	if (got.ContentType == nil) != (want.ContentType == nil) {
		t.Errorf("%s: content-type presence differs: got %v want %v", label, got.ContentType, want.ContentType)
	}
	if got.Server != want.Server {
		t.Errorf("%s: sent to %s, Python sent to %s", label, got.Server, want.Server)
	}
}

func one(t *testing.T, r *recorder) capturedRequest {
	t.Helper()
	got := r.take()
	if len(got) != 1 {
		t.Fatalf("want 1 request, got %d", len(got))
	}
	return got[0]
}

func TestCapturesSearch(t *testing.T) {
	c := loadCaptures(t)
	rec := newRecorder(t, "default")
	if len(c.Search) < 30 {
		t.Fatalf("only %d search rows", len(c.Search))
	}
	for _, row := range c.Search {
		p := newTestPool(t, Config{URL: rec.srv.URL, APIKey: settings.NewHidden(c.APIKey), HNSWEF: row.HNSWEF})
		coll, _ := p.Collection(testEntry, row.Collection)
		vec, ok := captureVectors[row.Vector]
		if !ok {
			t.Fatalf("unknown vector %q", row.Vector)
		}
		got, err := coll.Search(context.Background(), scopedFrom(t, c, row.Filters, row.Exclude), Query{Vector: vec, TopK: row.TopK})
		if err != nil {
			t.Fatalf("%s: %v", row.Filters, err)
		}
		if len(got) != 0 {
			t.Fatalf("canned reply has no points, got %d", len(got))
		}
		compareRequest(t, "search "+row.Filters, one(t, rec), row.Request)
	}
}

func TestCapturesRetrieve(t *testing.T) {
	c := loadCaptures(t)
	rec := newRecorder(t, "default")
	p := newTestPool(t, Config{URL: rec.srv.URL, APIKey: settings.NewHidden(c.APIKey)})
	for _, row := range c.Retrieve {
		coll, _ := p.Collection(testEntry, row.Collection)
		if _, err := coll.GetChunks(context.Background(), scopedFrom(t, c, row.Filters, false), row.IDs); err != nil {
			t.Fatal(err)
		}
		compareRequest(t, "retrieve", one(t, rec), row.Request)
	}
}

func TestCapturesCount(t *testing.T) {
	c := loadCaptures(t)
	rec := newRecorder(t, "default")
	rec.failExact = "count_fallback"
	p := newTestPool(t, Config{URL: rec.srv.URL, APIKey: settings.NewHidden(c.APIKey)})
	for _, row := range c.Count {
		coll, _ := p.Collection(testEntry, row.Collection)
		n, err := coll.CountTenants(context.Background(), scopeOf(t, row.Tenants...))
		if err != nil {
			t.Fatal(err)
		}
		if n != row.Result {
			t.Errorf("count = %d, Python %d", n, row.Result)
		}
		got := rec.take()
		if len(got) != len(row.Requests) {
			t.Fatalf("%v: %d requests, Python sent %d", row.Tenants, len(got), len(row.Requests))
		}
		for i := range got {
			compareRequest(t, "count", got[i], row.Requests[i])
		}
	}
}

func TestCapturesRouted(t *testing.T) {
	c := loadCaptures(t)
	def := newRecorder(t, "default")
	routed := newRecorder(t, "routed")
	for _, row := range c.Routed {
		p := newTestPool(t, Config{
			URL: def.srv.URL, Routes: map[string]string{row.Collection: routed.srv.URL + "/"},
			APIKey: settings.NewHidden(c.APIKey), HNSWEF: row.HNSWEF,
		})
		if p.BaseURL(row.Collection) != routed.srv.URL || p.BaseURL("other") != def.srv.URL {
			t.Fatalf("routing: %s / %s", p.BaseURL(row.Collection), p.BaseURL("other"))
		}
		coll, _ := p.Collection(testEntry, row.Collection)
		ctx := context.Background()
		if _, err := coll.Search(ctx, scopedFrom(t, c, `{"a": 1}`, true), Query{Vector: captureVectors["simple"], TopK: 5}); err != nil {
			t.Fatal(err)
		}
		if _, err := coll.GetChunks(ctx, scopedFrom(t, c, `{}`, false), []string{"c1"}); err != nil {
			t.Fatal(err)
		}
		if _, err := coll.CountTenants(ctx, scopeOf(t, c.Tenant, "public")); err != nil {
			t.Fatal(err)
		}
		if n := len(def.take()); n != 0 {
			t.Fatalf("%d requests reached the default instance", n)
		}
		got := routed.take()
		if len(got) != len(row.Requests) {
			t.Fatalf("%d requests, Python sent %d", len(got), len(row.Requests))
		}
		for i := range got {
			compareRequest(t, "routed", got[i], row.Requests[i])
		}
	}
}

func TestCapturesHealthcheck(t *testing.T) {
	c := loadCaptures(t)
	rec := newRecorder(t, "default")
	p := newTestPool(t, Config{URL: rec.srv.URL, APIKey: settings.NewHidden(c.APIKey)})
	if err := p.Healthcheck(context.Background()); err != nil {
		t.Fatal(err)
	}
	compareRequest(t, "health", one(t, rec), c.Healthcheck[0])
}

func TestCapturesPointIDs(t *testing.T) {
	c := loadCaptures(t)
	if len(c.PointIDs) < 20 {
		t.Fatalf("only %d point id rows", len(c.PointIDs))
	}
	for _, row := range c.PointIDs {
		if got := PointID(row.ChunkID, row.Tenant); got != row.ID {
			t.Errorf("PointID(%q, %q) = %s, Python %s", row.ChunkID, row.Tenant, got, row.ID)
		}
	}
}
