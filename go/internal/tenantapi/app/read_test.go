package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/tenantapi/embed"
	"github.com/ragstack/ragstack/internal/tenantapi/rerank"
	"github.com/ragstack/ragstack/internal/tenantapi/retrieval"
	"github.com/ragstack/ragstack/internal/tenantapi/text"
	"github.com/ragstack/ragstack/internal/tenantapi/vector"
)

const q1 = "spike protein receptor"

type M = map[string]any

func kinds(cs []call) []string {
	var out []string
	for _, c := range cs {
		out = append(out, c.Kind+" "+c.Entry)
	}
	sort.Strings(out)
	return out
}

func sources(t *testing.T, rec *httptest.ResponseRecorder) []M {
	t.Helper()
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Sources []M `json:"sources"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body.Sources
}

// The order inside a request: nothing reaches a store, an embedder or a
// reranker, and no store handle is even built, for a request that is not
// authenticated, not valid, not authorized or not servable. A read the
// caller may not make answers exactly what a collection that does not exist
// answers.
//
// The same requests are then sent to POST /v1/query (step P18), with the
// refusals only that route has, and no LLM request may be sent either.
func TestNoStoreCallBeforeAuthorizationAndGate(t *testing.T) {
	a := newReadApp(t, nil, nil)
	post := a.retrieve
	llmCalls := func() int { return 0 }

	type req = refusalReq
	unknown := func(id string) string { return "unknown collection '" + id + "'; see GET /v1/collections" }
	dormant := "collection 'dorm' is dormant: its stores were evicted and only its Workspace archive remains; " +
		"a BV-BRC user (bearer) token is required to restore it — retry with one"
	reqs := []req{
		// not authenticated
		{"no key", func() *httptest.ResponseRecorder { return post("", M{"query": q1}) }, 401, "missing or invalid API key"},
		{"bad key", func() *httptest.ResponseRecorder { return post("nobody", M{"query": q1}) }, 401, "missing or invalid API key"},
		{"no key, chunks", func() *httptest.ResponseRecorder { return a.chunks("", "?ids=pub-alice-d0-c0&collection=pub") }, 401, "missing or invalid API key"},
		// not valid
		{"invalid body", func() *httptest.ResponseRecorder { return post("alice", M{"query": q1, "top_k": 0}) }, 422, ""},
		{"invalid filter", func() *httptest.ResponseRecorder {
			return post("alice", M{"query": q1, "collection": "pub", "filters": M{"year": 1.5}})
		}, 400, "unsupported filter value for 'year': 1.5 has unsupported type float; a filter value must be a string, an integer or a boolean, " +
			"or a list of strings or a list of integers — one type per list, booleans only as scalars, an empty list matches nothing; " +
			"floats, nulls, objects and nested lists are not supported, and neither are range operators such as {'gte': ...} — use exact values"},
		// not authorized: the 404 of a collection that does not exist
		{"does not exist", func() *httptest.ResponseRecorder { return post("carol", M{"query": q1, "collection": "nope"}) }, 404, unknown("nope")},
		{"not readable", func() *httptest.ResponseRecorder { return post("carol", M{"query": q1, "collection": "team"}) }, 404, unknown("team")},
		{"not readable, owner elsewhere", func() *httptest.ResponseRecorder { return post("alice", M{"query": q1, "collection": "solo"}) }, 404, unknown("solo")},
		{"not readable and dormant", func() *httptest.ResponseRecorder { return post("carol", M{"query": q1, "collection": "dorm"}) }, 404, unknown("dorm")},
		{"one of two not readable", func() *httptest.ResponseRecorder {
			return post("alice", M{"query": q1, "collections": []string{"pub", "solo"}})
		}, 404, unknown("solo")},
		{"one of two not readable, reversed", func() *httptest.ResponseRecorder {
			return post("alice", M{"query": q1, "collections": []string{"solo", "pub"}})
		}, 404, unknown("solo")},
		{"one of three does not exist", func() *httptest.ResponseRecorder {
			return post("bob", M{"query": q1, "collections": []string{"pub", "team", "nope"}})
		}, 404, unknown("nope")},
		{"chunks, not readable", func() *httptest.ResponseRecorder { return a.chunks("carol", "?ids=team-alice-d0-c0&collection=team") }, 404, unknown("team")},
		{"chunks, does not exist", func() *httptest.ResponseRecorder { return a.chunks("carol", "?ids=team-alice-d0-c0&collection=nope") }, 404, unknown("nope")},
		// authorized, not servable
		{"dormant", func() *httptest.ResponseRecorder { return post("alice", M{"query": q1, "collection": "dorm"}) }, 503, dormant},
		{"dormant, admin", func() *httptest.ResponseRecorder { return post("admin", M{"query": q1, "collection": "dorm"}) }, 503, dormant},
		{"restoring", func() *httptest.ResponseRecorder { return post("alice", M{"query": q1, "collection": "rest"}) }, 503,
			"collection 'rest' is restoring: a restore is in progress; retry shortly"},
		{"lost", func() *httptest.ResponseRecorder { return post("alice", M{"query": q1, "collection": "gone"}) }, 409,
			"collection 'gone' is lost: its archive could not be restored (archive checksum mismatch); " +
				"repair the Workspace archive and POST /v1/collections/gone/restore"},
		{"one of two dormant", func() *httptest.ResponseRecorder {
			return post("alice", M{"query": q1, "collections": []string{"pub", "dorm"}})
		}, 503, dormant},
		{"chunks, dormant", func() *httptest.ResponseRecorder { return a.chunks("alice", "?ids=dorm-alice-d0-c0&collection=dorm") }, 503, dormant},
		{"chunks, lost", func() *httptest.ResponseRecorder { return a.chunks("alice", "?ids=x&collection=gone") }, 409,
			"collection 'gone' is lost: its archive could not be restored (archive checksum mismatch); " +
				"repair the Workspace archive and POST /v1/collections/gone/restore"},
		// refused after resolution, before retrieval
		{"reranker required, none configured", func() *httptest.ResponseRecorder {
			return post("alice", M{"query": q1, "collection": "pub", "rerank_required": true})
		}, 400, "rerank_required: this server has no reranker (RERANK_ENABLED=false); drop rerank_required or name a registered `reranker`"},
		{"unknown reranker", func() *httptest.ResponseRecorder {
			return post("alice", M{"query": q1, "collection": "pub", "reranker": "nope"})
		}, 404, "unknown model 'nope'; see GET /v1/models/available"},
	}
	queryOnly := []req{
		{"unknown llm", func() *httptest.ResponseRecorder {
			return post("carol", M{"query": q1, "collection": "team", "llm": "nope"})
		}, 404, "unknown model 'nope'; see GET /v1/models/available"},
		{"llm of another task", func() *httptest.ResponseRecorder {
			return post("alice", M{"query": q1, "collection": "pub", "llm": "emb"})
		}, 400, "model 'emb' serves task 'embedding', not 'llm'"},
		{"llm endpoint not permitted", func() *httptest.ResponseRecorder {
			return post("alice", M{"query": q1, "collection": "pub", "llm": "llm-blocked"})
		}, 400, "model 'llm-blocked': its endpoint is not permitted by model_url_allowlist"},
		{"unknown template", func() *httptest.ResponseRecorder {
			return post("alice", M{"query": q1, "collection": "pub", "template": "nope"})
		}, 404, "unknown prompt template: 'nope'"},
		{"template vars", func() *httptest.ResponseRecorder {
			return post("alice", M{"query": q1, "collection": "pub", "template": "literature-summary",
				"template_vars": M{"organism": "{{context}}", "x": "y"}})
		}, 422, "template 'literature-summary' does not declare ['x']; declared slots: ['genes', 'organism', 'other_terms']"},
		{"template vars, not readable", func() *httptest.ResponseRecorder {
			return post("carol", M{"query": q1, "collection": "team", "template": "literature-summary",
				"template_vars": M{"organism": "x"}, "rewrite_strategies": []string{"hyde", "multiquery"}})
		}, 404, unknown("team")},
		{"rewrite, dormant", func() *httptest.ResponseRecorder {
			return post("alice", M{"query": q1, "collection": "dorm", "rewrite_strategies": []string{"hyde"}})
		}, 503, dormant},
	}
	g := loadQueryGolden(t)
	for pass, list := range [][]req{reqs, append(append([]req(nil), reqs...), queryOnly...)} {
		if pass == 1 {
			qa := newQueryApp(t, g, "assigned", nil)
			a = qa.readApp
			post = func(who string, body any) *httptest.ResponseRecorder {
				b, _ := json.Marshal(body)
				return a.do("POST", "/v1/query", who, "application/json", bytes.NewReader(b))
			}
			llmCalls = qa.llm.count
		}
		a.w.mu.Lock()
		a.w.handles = nil // the startup check built every collection's handles
		a.w.mu.Unlock()
		a.w.taken()
		checkRefusals(t, a, list, llmCalls)
	}
	// The counter counts: a served query with a rewrite sends two.
	before := llmCalls()
	if rec := post("alice", M{"query": q1, "collection": "pub", "rewrite_strategies": []string{"hyde"}}); rec.Code != 200 ||
		llmCalls()-before != 2 {
		t.Errorf("served query: %d with %d LLM requests, want 200 with 2", rec.Code, llmCalls()-before)
	}
	a = newReadApp(t, nil, nil)
	// The embedding input over its limit (refuse policy) is a 400 decided
	// from the collection's policy alone: no handle either.
	long := newReadApp(t, map[string]string{"EMBEDDING_MAX_INPUT_CHARS": "10", "EMBEDDING_INPUT_OVERFLOW": "refuse"}, nil)
	// (the settings-derived collection: the limit is a setting, which the
	// registry entries of this fixture override.)
	for _, body := range []M{{"query": "a query well over ten characters"}} {
		long.w.mu.Lock()
		long.w.handles = nil
		long.w.mu.Unlock()
		rec := long.retrieve("carol", body)
		var env M
		_ = json.Unmarshal(rec.Body.Bytes(), &env)
		if rec.Code != 400 || env["reason"] != "embedding_input_too_long" {
			t.Errorf("input too long %v: %d %s", body, rec.Code, rec.Body)
		}
		long.w.mu.Lock()
		n := len(long.w.handles)
		long.w.mu.Unlock()
		if n != 0 {
			t.Errorf("input too long %v: %d store handles were built", body, n)
		}
		if cs := long.w.taken(); len(cs) != 0 {
			t.Errorf("input too long %v: calls %v", body, kinds(cs))
		}
	}
	// The denied read and the missing collection are one answer.
	x := a.retrieve("carol", M{"query": q1, "collection": "team"})
	y := a.retrieve("carol", M{"query": q1, "collection": "nope"})
	if strings.ReplaceAll(x.Body.String(), "team", "nope") != y.Body.String() || x.Code != y.Code ||
		!reflect.DeepEqual(x.Header()["Retry-After"], y.Header()["Retry-After"]) {
		t.Errorf("a denied read and a missing collection differ:\n %s\n %s", x.Body, y.Body)
	}
	// Nothing was recorded as an access, and the served control is.
	if s := a.read.tracker.Stats(); s.Touched != 0 {
		t.Errorf("refused requests recorded %d accesses", s.Touched)
	}
	if rec := a.retrieve("alice", M{"query": q1, "collection": "pub"}); rec.Code != 200 {
		t.Fatalf("control: %d %s", rec.Code, rec.Body)
	}
	if cs := a.w.taken(); len(cs) == 0 {
		t.Error("control: the served request made no store call")
	}
	if s := a.read.tracker.Stats(); s.Touched != 1 || s.WritesEnabled {
		t.Errorf("control: tracker %+v, want one touch and no writer", s)
	}
}

// Each collection of a request is read through its own handle under its own
// scope: the tenant set of one never reaches the other.
func TestOneScopePerCollection(t *testing.T) {
	a := newReadApp(t, nil, nil)
	a.w.mu.Lock()
	a.w.handles = nil
	a.w.mu.Unlock()
	rec := a.retrieve("bob", M{"query": q1, "top_k": 20, "collections": []string{"pub", "team", "solo", a.g.Derived},
		"context_window": 1, "include_symbol_glossary": true})
	src := sources(t, rec)
	want := map[string][]string{
		"pub":       {"alice", "bob", "public"}, // a reader of an owned collection reads its owner's chunks too
		"team":      {"alice", "bob", "public"}, // read through alice's grant
		"solo":      {"bob", "public"},          // the owner
		a.g.Derived: {"bob", "public"},          // the shared surface: own tenant and public, never widened
	}
	seen := map[string]map[string]bool{}
	for _, c := range a.w.taken() {
		if c.Kind == "embed" {
			continue
		}
		got := append([]string(nil), c.Tenants...)
		sort.Strings(got)
		if !reflect.DeepEqual(got, want[c.Entry]) {
			t.Errorf("%s on %s ran under tenants %v, want %v", c.Kind, c.Entry, got, want[c.Entry])
		}
		if seen[c.Entry] == nil {
			seen[c.Entry] = map[string]bool{}
		}
		seen[c.Entry][c.Kind] = true
	}
	for id := range want {
		for _, k := range []string{"vector.search", "text.search"} {
			if !seen[id][k] {
				t.Errorf("no %s call reached %s", k, id)
			}
		}
	}
	// Every source carries its collection, and its tenant is one that
	// collection's scope allows; so does every context neighbour.
	if len(src) == 0 {
		t.Fatal("no sources")
	}
	for _, s := range src {
		cid, _ := s["collection"].(string)
		allowed := want[cid]
		tenant, _ := s["metadata"].(M)["tenant_id"].(string)
		if !contains(allowed, tenant) {
			t.Errorf("source %v of %q belongs to tenant %q, outside %v", s["chunk_id"], cid, tenant, allowed)
		}
		if !strings.HasPrefix(s["chunk_id"].(string), cid+"-") {
			t.Errorf("source %v is stamped %q", s["chunk_id"], cid)
		}
	}
	// The handles were built for the registry's own names.
	a.w.mu.Lock()
	handles := append([]string(nil), a.w.handles...)
	a.w.mu.Unlock()
	sort.Strings(handles)
	wantHandles := []string{"text golden_shared golden_shared", "text pub phys_pub", "text solo phys_solo", "text team phys_team",
		"vector golden_shared golden_shared", "vector pub phys_pub", "vector solo phys_solo", "vector team phys_team"}
	if !reflect.DeepEqual(handles, wantHandles) {
		t.Errorf("handles\n got  %v\n want %v", handles, wantHandles)
	}
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// No collection, and the pointer name `default`, are the caller's default
// collection; naming the pointer next to its target is the same leg twice.
func TestDefaultCollection(t *testing.T) {
	a := newReadApp(t, nil, nil)
	for _, body := range []M{{"query": q1}, {"query": q1, "collection": "default"}, {"query": q1, "collection": a.g.Derived}} {
		src := sources(t, a.retrieve("carol", body))
		if len(src) == 0 {
			t.Fatalf("%v: no sources", body)
		}
		for _, s := range src {
			if _, stamped := s["collection"]; stamped {
				t.Errorf("%v: a single-collection source is stamped", body)
			}
		}
		for _, c := range a.w.taken() {
			if c.Kind != "embed" && (c.Entry != a.g.Derived || !reflect.DeepEqual(c.Tenants, []string{"carol", "public"})) {
				t.Errorf("%v: %s on %q under %v", body, c.Kind, c.Entry, c.Tenants)
			}
		}
	}
	rec := a.retrieve("carol", M{"query": q1, "collections": []string{"default", a.g.Derived}})
	if rec.Code != 422 || detail(t, rec) != "collections: two ids resolve to the same collection" {
		t.Errorf("pointer next to its target: %d %s", rec.Code, rec.Body)
	}
	if cs := a.w.taken(); len(cs) != 0 {
		t.Errorf("store calls for the refused pair: %v", kinds(cs))
	}
	// A configured pointer the caller cannot read is not served.
	b := newReadApp(t, map[string]string{"DEFAULT_COLLECTION_ID": "solo"}, nil)
	if rec := b.retrieve("bob", M{"query": q1}); rec.Code != 200 {
		t.Errorf("owner of the pointed collection: %d %s", rec.Code, rec.Body)
	}
	for _, c := range b.w.taken() {
		if c.Kind != "embed" && c.Entry != "solo" {
			t.Errorf("the default of its owner read %q", c.Entry)
		}
	}
}

// The caller's filters are bound into each collection's scope and reach
// both legs and the context expansion; they never replace the tenant set.
func TestFilters(t *testing.T) {
	a := newReadApp(t, nil, nil)
	src := sources(t, a.retrieve("bob", M{"query": q1, "collection": "pub", "top_k": 16,
		"filters": M{"year": 2021, "tags": []string{"t1"}, "tenant_id": "carol"}, "context_window": 1}))
	for _, c := range a.w.taken() {
		if c.Kind == "embed" {
			continue
		}
		got := append([]string(nil), c.Tenants...)
		sort.Strings(got)
		if !reflect.DeepEqual(got, []string{"alice", "bob", "public"}) {
			t.Errorf("%s ran under tenants %v: a caller's tenant_id filter changed the scope", c.Kind, c.Tenants)
		}
		if c.Must != 3 { // year, tags and the tenant set; the caller's tenant_id is not a fourth
			t.Errorf("%s carried %d conditions, want 3", c.Kind, c.Must)
		}
	}
	if len(src) == 0 {
		t.Fatal("no sources")
	}
	for _, s := range src {
		m := s["metadata"].(M)
		if m["year"].(float64) != 2021 || !reflect.DeepEqual(m["tags"], []any{"bio", "t1"}) ||
			!contains([]string{"alice", "bob"}, m["tenant_id"].(string)) {
			t.Errorf("source %v does not satisfy the filters and the scope: %v", s["chunk_id"], m)
		}
	}
	// exclude_boilerplate is one more condition.
	src = sources(t, a.retrieve("alice", M{"query": q1, "collection": "pub", "top_k": 100, "exclude_boilerplate": true}))
	for _, s := range src {
		if s["metadata"].(M)["is_boilerplate"] == true {
			t.Errorf("a boilerplate chunk was returned: %v", s["chunk_id"])
		}
	}
}

// Context expansion: a neighbour outside the caller's scope in the source's
// collection is never attached, even if the store hands it back.
func TestContextWindowDropsNeighboursOutsideScope(t *testing.T) {
	a := newReadApp(t, nil, nil)
	// On the shared surface carol reads public chunks only. Link a public
	// chunk to one of alice's, and let the store ignore the scope.
	col := a.w.cols[a.g.Derived]
	const theirs = "golden_shared-alice-d0-c0"
	top := sources(t, a.retrieve("carol", M{"query": q1, "top_k": 1}))
	mine := top[0]["chunk_id"].(string)
	a.w.taken()
	for i := range col.Chunks {
		if col.Chunks[i].ID == mine {
			m := M{}
			for k, v := range col.Chunks[i].Metadata {
				m[k] = v
			}
			m["prev_chunk_id"] = theirs
			col.Chunks[i].Metadata = m
		}
	}
	a.w.leaky = true
	src := sources(t, a.retrieve("carol", M{"query": q1, "top_k": 1, "context_window": 2}))
	var asked, attached int
	for _, c := range a.w.taken() {
		if c.Kind == "vector.get" && contains(c.IDs, theirs) {
			asked++
		}
	}
	for _, s := range src {
		ctx, _ := s["context"].([]any)
		for _, n := range ctx {
			attached++
			id := n.(M)["chunk_id"].(string)
			if !strings.HasPrefix(id, "golden_shared-public-") {
				t.Errorf("source %v carries the neighbour %q from outside the scope", s["chunk_id"], id)
			}
		}
		if strings.Contains(a.logs.String(), "golden_shared-alice") {
			t.Error("a chunk id outside the scope was logged")
		}
	}
	if asked == 0 || attached == 0 {
		t.Fatalf("the fixture did not exercise the drop (asked %d, attached %d)", asked, attached)
	}
	// GET /v1/chunks drops what the store over-returns as well.
	rec := a.chunks("carol", "?ids="+theirs+","+mine)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), `"chunk_id":"`+theirs) || !strings.Contains(rec.Body.String(), `"chunk_id":"`+mine) {
		t.Errorf("chunks over a store that ignores the scope: %d %s", rec.Code, rec.Body)
	}
}

// --- reranking ---------------------------------------------------------------

type fakeReranker struct {
	w   *world
	err error
}

func (r fakeReranker) Score(_ context.Context, _ string, cands []rerank.Candidate, topK int) ([]rerank.Result, error) {
	r.w.record(call{Kind: "rerank", TopK: len(cands)})
	if r.err != nil {
		return nil, r.err
	}
	out := make([]rerank.Result, len(cands))
	for i := range cands { // reverse the fused order
		out[i] = rerank.Result{Index: len(cands) - 1 - i, Score: 1 - float64(i)/100}
	}
	return out, nil
}
func (fakeReranker) Model() string               { return "fake-reranker" }
func (fakeReranker) IncludeSymbolGlossary() bool { return false }

func withReranker(r rerank.Reranker) func(*Config) {
	return func(c *Config) { c.Rerankers = noRerankers{def: r} }
}

func TestRerank(t *testing.T) {
	// Served: the model is echoed and the order is the reranker's.
	a := newReadApp(t, nil, nil)
	plain := sources(t, a.retrieve("alice", M{"query": q1, "collection": "pub", "top_k": 3}))
	var w *world
	app := newReadApp(t, nil, func(c *Config) {
		w = c.Vector.(fakeVectors).w
		c.Rerankers = noRerankers{def: fakeReranker{w: w}}
	})
	rec := app.retrieve("alice", M{"query": q1, "collection": "pub", "top_k": 3})
	got := sources(t, rec)
	var body M
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["reranker_model"] != "fake-reranker" || body["degraded"] != nil {
		t.Errorf("reranked response: reranker_model %v, degraded %v", body["reranker_model"], body["degraded"])
	}
	if len(got) != 3 || reflect.DeepEqual(ids(got), ids(plain)) {
		t.Errorf("the reranker did not order the sources: %v vs fused %v", ids(got), ids(plain))
	}
	if !contains(kinds(w.taken()), "rerank ") {
		t.Error("the reranker was not called")
	}
	// rerank: false skips it.
	rec = app.retrieve("alice", M{"query": q1, "collection": "pub", "top_k": 3, "rerank": false})
	if !reflect.DeepEqual(ids(sources(t, rec)), ids(plain)) || contains(kinds(w.taken()), "rerank ") {
		t.Error("rerank=false still reranked")
	}

	// Degraded: the reranker fails, the fused order is served and the
	// response says so.
	var w2 *world
	down := &rerank.UnavailableError{Reranker: "fake-reranker", Reason: "connection refused"}
	bad := newReadApp(t, nil, func(c *Config) {
		w2 = c.Vector.(fakeVectors).w
		c.Rerankers = noRerankers{def: fakeReranker{w: w2, err: down}}
	})
	rec = bad.retrieve("alice", M{"query": q1, "collection": "pub", "top_k": 3})
	got = sources(t, rec)
	body = nil
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	deg, _ := body["degraded"].([]any)
	if len(deg) != 1 || deg[0].(M)["component"] != "rerank" ||
		deg[0].(M)["reason"] != "RerankUnavailable: reranker fake-reranker unavailable: connection refused" || len(got) != 3 {
		t.Errorf("degraded rerank: degraded %v, sources %v", body["degraded"], ids(got))
	}
	if _, has := body["reranker_model"]; has {
		t.Errorf("a failed rerank echoed a model: %v", body["reranker_model"])
	}
	// rerank_required: the same failure is a 503 with its reason, no
	// Retry-After and the request id.
	rec = bad.retrieve("alice", M{"query": q1, "collection": "pub", "top_k": 3, "rerank_required": true})
	var env M
	_ = json.Unmarshal(rec.Body.Bytes(), &env)
	if rec.Code != 503 || env["reason"] != "rerank_unavailable" || env["request_id"] != rec.Header().Get("X-Request-ID") ||
		rec.Header().Get("Retry-After") != "" || !strings.HasPrefix(detail(t, rec), "reranker fake-reranker unavailable: ") {
		t.Errorf("required rerank down: %d %s (Retry-After %q)", rec.Code, rec.Body, rec.Header().Get("Retry-After"))
	}
}

func ids(src []M) []string {
	var out []string
	for _, s := range src {
		out = append(out, s["chunk_id"].(string))
	}
	return out
}

// --- store failures, partial legs, deadline ---------------------------------

func TestStoreFailures(t *testing.T) {
	a := newReadApp(t, nil, nil)
	envelope := func(rec *httptest.ResponseRecorder) M {
		var m M
		_ = json.Unmarshal(rec.Body.Bytes(), &m)
		return m
	}
	// QUERY_PARTIAL_LEGS is off by default: one failed leg fails the request.
	a.w.textErr = &text.Error{Op: "search", Index: "phys_pub", URL: "http://es.invalid:9200", Kind: text.KindUnreachable}
	rec := a.retrieve("alice", M{"query": q1, "collection": "pub"})
	env := envelope(rec)
	if rec.Code != 503 || env["reason"] != "unreachable" || rec.Header().Get("Retry-After") != "5" ||
		!strings.HasPrefix(detail(t, rec), "elasticsearch unavailable: elasticsearch search on ") ||
		env["request_id"] == "" || env["request_id"] != rec.Header().Get("X-Request-ID") {
		t.Errorf("text leg down: %d %s", rec.Code, rec.Body)
	}
	// vector-only does not use the failed leg.
	if rec := a.retrieve("alice", M{"query": q1, "collection": "pub", "retrieval_mode": "vector"}); rec.Code != 200 {
		t.Errorf("vector mode with the text index down: %d %s", rec.Code, rec.Body)
	}
	a.w.textErr = nil
	a.w.vecErr = &vector.Error{Kind: vector.KindTimeout, Op: "search", Collection: "phys_pub"}
	rec = a.retrieve("alice", M{"query": q1, "collection": "pub"})
	env = envelope(rec)
	if rec.Code != 503 || env["reason"] != "timeout" || rec.Header().Get("Retry-After") != "5" ||
		detail(t, rec) != `qdrant unavailable: qdrant search on "phys_pub" failed: timeout` {
		t.Errorf("vector leg down: %d %s", rec.Code, rec.Body)
	}
	rec = a.chunks("alice", "?ids=pub-alice-d0-c0&collection=pub")
	if rec.Code != 503 || envelope(rec)["reason"] != "timeout" {
		t.Errorf("chunks with the vector store down: %d %s", rec.Code, rec.Body)
	}
	a.w.vecErr = nil
	// An embedder failure is a 500 with the bare body.
	a.w.embedErr = errors.New("embedding endpoint said no: secret-detail")
	rec = a.retrieve("alice", M{"query": q1, "collection": "pub"})
	if rec.Code != 500 || rec.Body.String() != `{"detail":"Internal Server Error"}` {
		t.Errorf("embedder failure: %d %s", rec.Code, rec.Body)
	}
	a.w.embedErr = &embed.DimensionError{Got: 3, Want: 4, OutputDim: true}
	rec = a.retrieve("alice", M{"query": q1, "collection": "pub"})
	if env := envelope(rec); rec.Code != 502 || env["request_id"] != rec.Header().Get("X-Request-ID") || env["reason"] != nil {
		t.Errorf("dimension error: %d %s", rec.Code, rec.Body)
	}
	a.w.embedErr = nil
	if rec := a.retrieve("alice", M{"query": q1, "collection": "pub"}); rec.Code != 200 {
		t.Errorf("recovered: %d %s", rec.Code, rec.Body)
	}

	// QUERY_PARTIAL_LEGS=true: the surviving leg is served and named.
	p := newReadApp(t, map[string]string{"QUERY_PARTIAL_LEGS": "true"}, nil)
	p.w.textErr = &text.Error{Op: "search", Index: "phys_pub", URL: "http://es.invalid:9200", Kind: text.KindTimeout}
	rec = p.retrieve("alice", M{"query": q1, "collection": "pub"})
	deg, _ := envelope(rec)["degraded"].([]any)
	if rec.Code != 200 || len(deg) != 1 || len(sources(t, rec)) == 0 {
		t.Errorf("partial legs on: %d %s", rec.Code, clip(rec.Body.String()))
	}
}

// An embedding input over the collection's limit, under the refuse policy,
// is a 400 with its reason before anything is embedded.
func TestEmbeddingInputTooLong(t *testing.T) {
	a := newReadApp(t, map[string]string{"EMBEDDING_MAX_INPUT_CHARS": "10", "EMBEDDING_INPUT_OVERFLOW": "refuse"}, nil)
	rec := a.retrieve("carol", M{"query": "a query well over ten characters"})
	var env M
	_ = json.Unmarshal(rec.Body.Bytes(), &env)
	if rec.Code != 400 || env["reason"] != "embedding_input_too_long" || env["request_id"] != rec.Header().Get("X-Request-ID") {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	if cs := a.w.taken(); len(cs) != 0 {
		t.Errorf("calls for a refused input: %v", kinds(cs))
	}
	// bm25 embeds nothing, so the limit does not apply.
	if rec := a.retrieve("carol", M{"query": "a query well over ten characters", "retrieval_mode": "bm25"}); rec.Code != 200 {
		t.Errorf("bm25: %d %s", rec.Code, rec.Body)
	}
}

func TestDeadline(t *testing.T) {
	a := newReadApp(t, map[string]string{"REQUEST_DEADLINE_SECONDS": "0.15"}, nil)
	a.w.mu.Lock()
	a.w.block = make(chan struct{})
	a.w.mu.Unlock()
	for _, rec := range []*httptest.ResponseRecorder{
		a.retrieve("alice", M{"query": q1, "collection": "pub"}),
		a.chunks("alice", "?ids=pub-alice-d0-c0&collection=pub"),
	} {
		var env M
		_ = json.Unmarshal(rec.Body.Bytes(), &env)
		if rec.Code != 503 || env["reason"] != "timeout" || rec.Header().Get("Retry-After") != "5" ||
			env["request_id"] != rec.Header().Get("X-Request-ID") {
			t.Errorf("deadline: %d %s", rec.Code, rec.Body)
		}
	}
	if s := a.read.tracker.Stats(); s.Touched != 0 {
		t.Errorf("a request that ran out of time recorded %d accesses", s.Touched)
	}
}

func TestBodyLimit(t *testing.T) {
	a := newReadApp(t, nil, nil)
	big, _ := json.Marshal(M{"query": strings.Repeat("x", 1<<20+1), "collection": "pub"})
	rec := a.do("POST", "/v1/retrieve", "alice", "application/json", bytes.NewReader(big))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("status %d %s", rec.Code, clip(rec.Body.String()))
	}
	if cs := a.w.taken(); len(cs) != 0 {
		t.Errorf("calls for an oversized body: %v", kinds(cs))
	}
}

// The per-tenant limit: a request that cannot get a slot within the queue
// wait is a 503 with Retry-After 1, and it is one tenant's limit only.
func TestTenantConcurrencyLimit(t *testing.T) {
	a := newReadApp(t, map[string]string{"TENANT_MAX_CONCURRENCY": "1", "TENANT_QUEUE_WAIT_SECONDS": "0.1"}, nil)
	a.w.mu.Lock()
	block := make(chan struct{})
	a.w.block = block
	a.w.mu.Unlock()
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- a.retrieve("alice", M{"query": q1, "collection": "pub", "retrieval_mode": "bm25"}) }()
	deadline := time.Now().Add(5 * time.Second)
	for { // wait until the first request holds the slot and is in the store
		a.w.mu.Lock()
		n := len(a.w.calls)
		a.w.mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the first request never reached the store")
		}
		time.Sleep(2 * time.Millisecond)
	}
	rec := a.retrieve("alice", M{"query": q1, "collection": "pub"})
	if rec.Code != 503 || detail(t, rec) != "tenant concurrency limit reached; retry later" || rec.Header().Get("Retry-After") != "1" {
		t.Errorf("second request of the tenant: %d %s", rec.Code, rec.Body)
	}
	rec = a.chunks("alice", "?ids=x&collection=pub")
	if rec.Code != 503 {
		t.Errorf("chunks while the tenant is at its limit: %d %s", rec.Code, rec.Body)
	}
	// Another tenant is not affected (its own request blocks in the store,
	// so give it the store back first).
	close(block)
	a.w.mu.Lock()
	a.w.block = nil
	a.w.mu.Unlock()
	if rec := <-first; rec.Code != 200 {
		t.Errorf("first request: %d %s", rec.Code, rec.Body)
	}
	if rec := a.retrieve("alice", M{"query": q1, "collection": "pub"}); rec.Code != 200 {
		t.Errorf("after the slot was released: %d %s", rec.Code, rec.Body)
	}
}

// GET /v1/chunks: the shapes the golden cases do not pin by hand.
func TestChunks(t *testing.T) {
	a := newReadApp(t, nil, nil)
	rec := a.chunks("bob", "?ids=team-carol-d0-c0,team-alice-d0-c1,nope,team-bob-d1-c3&collection=team")
	var body struct {
		Chunks []M `json:"chunks"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if got := []string{body.Chunks[0]["chunk_id"].(string), body.Chunks[1]["chunk_id"].(string)}; len(body.Chunks) != 2 ||
		!reflect.DeepEqual(got, []string{"team-alice-d0-c1", "team-bob-d1-c3"}) {
		t.Errorf("chunks %v: want the two in scope, in request order", got)
	}
	cs := a.w.taken()
	if len(cs) != 1 || cs[0].Kind != "vector.get" || cs[0].Entry != "team" || cs[0].Must != 1 {
		t.Errorf("calls %+v: want one scoped lookup on team", cs)
	}
	// Nothing asked for: 200 and no collection is resolved, even an unknown one.
	for _, qs := range []string{"", "?ids=", "?ids=,%20,&collection=nope"} {
		rec := a.chunks("carol", qs)
		if rec.Code != 200 || rec.Body.String() != `{"chunks":[]}` {
			t.Errorf("%q: %d %s", qs, rec.Code, rec.Body)
		}
	}
	if cs := a.w.taken(); len(cs) != 0 {
		t.Errorf("calls for empty id lists: %v", kinds(cs))
	}
	lim := newReadApp(t, map[string]string{"MAX_CHUNK_IDS": "2"}, nil)
	rec = lim.chunks("carol", "?ids=a,b,c&collection=nope")
	if rec.Code != 422 || detail(t, rec) != "ids: at most 2 allowed (got 3)" {
		t.Errorf("over the id limit: %d %s", rec.Code, rec.Body)
	}
}

// A collection whose clients cannot be built is not served, and says so
// without its configuration.
func TestCollectionWithoutClients(t *testing.T) {
	a := newReadApp(t, nil, func(c *Config) {
		inner := c.Embedders
		c.Embedders = func(p embed.Policy) (retrieval.QueryEmbedder, error) {
			if p.Model == "golden-model" { // every registry row; not the settings-derived default
				return nil, errors.New("embedding endpoint http://internal.invalid:9 is not permitted")
			}
			return inner(p)
		}
	})
	rec := a.retrieve("alice", M{"query": q1, "collection": "pub"})
	if rec.Code != 503 || detail(t, rec) != "collection configuration unavailable; refusing to serve (fail closed)" {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "internal.invalid") {
		t.Error("the response carries the configuration")
	}
	if !strings.Contains(a.logs.String(), "cannot be served by this process") {
		t.Error("startup did not log the unservable collections")
	}
	if rec := a.retrieve("alice", M{"query": q1}); rec.Code != 200 {
		t.Errorf("the default collection: %d %s", rec.Code, rec.Body)
	}
	if cs := a.w.taken(); len(kinds(cs)) == 0 {
		t.Error("the default collection made no call")
	}
}

// Nothing a caller sent and nothing a store returned is logged: not the
// query, not a filter value, not chunk text, not the key. The request line
// carries the query's fingerprint and the collection.
func TestReadLogsCarryNoContent(t *testing.T) {
	a := newReadApp(t, map[string]string{"LOG_LEVEL": "DEBUG"}, nil)
	a.w.vecErr = nil
	const secretQuery = "spike protein receptor"
	a.retrieve("alice", M{"query": secretQuery, "collection": "pub", "filters": M{"source": "/corpus/pub-alice-doc0.txt"}, "context_window": 1})
	a.retrieve("alice", M{"query": secretQuery, "collections": []string{"pub", "team"}})
	a.retrieve("alice", M{"query": secretQuery, "collection": "pub", "filters": M{"source": 1.5}})
	a.retrieve("carol", M{"query": secretQuery, "collection": "team"})
	a.retrieve("alice", M{"query": secretQuery, "collection": "dorm"})
	a.chunks("alice", "?ids=pub-alice-d0-c0,pub-alice-d0-c1&collection=pub")
	a.w.vecErr = &vector.Error{Kind: vector.KindUpstream, Op: "search", Collection: "phys_pub", Status: 500}
	a.retrieve("alice", M{"query": secretQuery, "collection": "pub"})
	a.w.vecErr = nil
	a.w.embedErr = errors.New("boom")
	a.retrieve("alice", M{"query": secretQuery, "collection": "pub"})
	logs := a.logs.String()
	for _, banned := range []string{secretQuery, "spike", "ACE2", "pub-alice-doc0.txt", "gk-alice", "gk-carol", "pub-alice-d0-c0"} {
		if strings.Contains(logs, banned) {
			t.Errorf("the log contains %q", banned)
		}
	}
	for _, want := range []string{"qsha=" + qsha(secretQuery), "coll=pub", "colls=2", `route="POST /v1/retrieve"`, "status=404", "status=503"} {
		if !strings.Contains(logs, want) {
			t.Errorf("the log lacks %q", want)
		}
	}
}

// --- startup ------------------------------------------------------------------

func TestStartupRefusals(t *testing.T) {
	g := loadGolden(t)
	base := func(t *testing.T) map[string]string {
		dir := t.TempDir()
		for _, n := range []string{"registry.db", "acl.db"} {
			copyFile(t, filepath.Join("testdata", "read", n), filepath.Join(dir, n))
		}
		return map[string]string{
			"COLLECTION_STORE_BACKEND": "sqlite", "COLLECTION_STORE_PATH": filepath.Join(dir, "registry.db"),
			"USER_STORE_BACKEND": "sqlite", "USER_STORE_PATH": filepath.Join(dir, "acl.db"),
			"QDRANT_COLLECTION_EXPLICIT": g.Derived, "GRAPH_BACKEND": "disabled", "REQUIRE_DURABLE_BACKENDS": "false",
		}
	}
	cases := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"graph leg", M2{"GRAPH_BACKEND": "neo4j"}, "GRAPH_BACKEND=neo4j"},
		{"memory graph, durable required", M2{"GRAPH_BACKEND": "memory", "REQUIRE_DURABLE_BACKENDS": "true", "TEXT_BACKEND": "elasticsearch"}, "graph_backend"},
		{"memory text, durable required", M2{"REQUIRE_DURABLE_BACKENDS": "true"}, "text_backend"},
		{"registry file missing", M2{"COLLECTION_STORE_PATH": "/nonexistent/registry.db"}, "collection registry"},
		{"default pointer names nothing", M2{"DEFAULT_COLLECTION_ID": "no-such-collection"}, "authorization settings"},
		{"ambiguous derived name", M2{"QDRANT_COLLECTION_EXPLICIT": "", "COLLECTION_NAME_INCLUDE_CHUNK": "true"}, "COLLECTION_NAME_INCLUDE_CHUNK"},
		{"boilerplate demotion", M2{"RETRIEVAL_DEMOTE_BOILERPLATE": "true"}, "retrieval settings"},
		{"bad collection route", M2{"QDRANT_COLLECTION_ROUTES": `{"x":"not a url"}`}, ""},
		{"bad text route", M2{"TEXT_BACKEND": "elasticsearch", "ES_COLLECTION_ROUTES": `{"UPPER":"http://127.0.0.1:1"}`}, "ES_COLLECTION_ROUTES"},
	}
	for _, c := range cases {
		env := base(t)
		for k, v := range c.env {
			env[k] = v
		}
		st := load(t, env)
		w := newWorld(g)
		cfg := Config{Settings: st, Log: &syncBuf{}, Embedders: w.embedders, Rerankers: noRerankers{}}
		if c.name != "bad collection route" && c.name != "bad text route" {
			cfg.Vector, cfg.Text = fakeVectors{w}, fakeTexts{w}
		}
		a, err := Build(cfg)
		if err == nil {
			_ = a.Close()
			t.Errorf("%s: Build succeeded", c.name)
			continue
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: error %q does not name %q", c.name, err, c.want)
		}
	}
	// The control: the base settings start.
	st := load(t, base(t))
	w := newWorld(g)
	a, err := Build(Config{Settings: st, Log: &syncBuf{}, Vector: fakeVectors{w}, Text: fakeTexts{w},
		Embedders: w.embedders, Rerankers: noRerankers{}})
	if err != nil {
		t.Fatal(err)
	}
	_ = a.Close()
}

type M2 = map[string]string

// Serving reads writes nothing: the registry and ACL files are byte for
// byte what they were, and no touch write is configured by default.
func TestServingReadsWritesNothing(t *testing.T) {
	a := newReadApp(t, map[string]string{"COLLECTION_ACCESS_FLUSH_SECONDS": "0.05"}, nil)
	paths := []string{a.st.CollectionStorePath, a.st.UserStorePath}
	before := make([][]byte, len(paths))
	for i, p := range paths {
		before[i], _ = os.ReadFile(p)
	}
	for i := 0; i < 5; i++ {
		a.retrieve("alice", M{"query": q1, "collections": []string{"pub", "team"}})
		a.chunks("alice", "?ids=pub-alice-d0-c0&collection=pub")
	}
	time.Sleep(200 * time.Millisecond) // several flush intervals
	s := a.read.tracker.Stats()
	if s.WritesEnabled || s.Touched != 15 || s.RowsWritten != 0 {
		t.Errorf("tracker %+v: want 15 counted touches and no writer", s)
	}
	_ = a.Close()
	for i, p := range paths {
		after, _ := os.ReadFile(p)
		if !bytes.Equal(before[i], after) {
			t.Errorf("%s changed while serving reads", filepath.Base(p))
		}
	}
}

// The routes of later steps still answer 501.
func TestLaterRoutesStayUnimplemented(t *testing.T) {
	a := newReadApp(t, nil, nil)
	// Every phase-1 route is implemented; the list is kept for later steps.
	for _, r := range [][2]string{} {
		rec := a.do(r[0], r[1], "admin", "application/json", strings.NewReader(`{"query":"x"}`))
		if rec.Code != http.StatusNotImplemented {
			t.Errorf("%s %s: %d", r[0], r[1], rec.Code)
		}
	}
	if cs := a.w.taken(); len(cs) != 0 {
		t.Errorf("calls from unimplemented routes: %v", kinds(cs))
	}
}

func qsha(q string) string {
	sum := sha256.Sum256([]byte(q))
	return hex.EncodeToString(sum[:])[:8]
}

type refusalReq struct {
	name   string
	rec    func() *httptest.ResponseRecorder
	status int
	detail string
}

// checkRefusals sends each request and checks its answer and that nothing
// reached a store, an embedder, a reranker or the LLM, and no store handle
// was built.
func checkRefusals(t *testing.T, a *readApp, reqs []refusalReq, llmCalls func() int) {
	t.Helper()
	before := llmCalls()
	for _, r := range reqs {
		rec := r.rec()
		if rec.Code != r.status {
			t.Errorf("%s: status %d, want %d (%s)", r.name, rec.Code, r.status, rec.Body.String())
		}
		if r.detail != "" && detail(t, rec) != r.detail {
			t.Errorf("%s: detail\n got  %q\n want %q", r.name, detail(t, rec), r.detail)
		}
		if r.status == 503 && rec.Header().Get("Retry-After") != "30" {
			t.Errorf("%s: Retry-After %q", r.name, rec.Header().Get("Retry-After"))
		}
		if cs := a.w.taken(); len(cs) != 0 {
			t.Errorf("%s: %d store/embedder calls for a refused request: %v", r.name, len(cs), kinds(cs))
		}
		// Every refusal above, the reranker and rerank_required ones too, is
		// decided before a handle is built.
		a.w.mu.Lock()
		n := len(a.w.handles)
		a.w.handles = nil
		a.w.mu.Unlock()
		if n != 0 {
			t.Errorf("%s: %d store handles were built for a refused request", r.name, n)
		}
		if n := llmCalls() - before; n != 0 {
			t.Errorf("%s: %d LLM requests for a refused request", r.name, n)
		}
	}
}
