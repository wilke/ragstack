package app

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/ragstack/ragstack/internal/tenantapi/filters"
	"github.com/ragstack/ragstack/internal/tenantapi/httpapi"
	"github.com/ragstack/ragstack/internal/tenantapi/text"
	"github.com/ragstack/ragstack/internal/tenantapi/vector"
)

// A refused listing reaches no store: no count, no listing call.
func TestListingRefusalsMakeNoStoreCall(t *testing.T) {
	a := newListApp(t, nil)
	for _, c := range []struct {
		who, path string
		status    int
	}{
		{"", "/v1/collections", 401}, {"nobody", "/v1/collections", 401}, {"svcoff", "/v1/collections", 401},
		{"", "/v1/documents", 401}, {"svcoff", "/v1/documents?limit=1", 401},
		{"hank", "/v1/documents", 404},            // nothing visible
		{"frank", "/v1/documents", 503},           // default is dormant
		{"ivan", "/v1/documents", 503},            // default is restoring
		{"gina", "/v1/documents", 409},            // default is lost
		{"alice", "/v1/documents?limit=0", 422},   // validation first
		{"hank", "/v1/documents?limit=abc", 422},  // validation before resolution
		{"gina", "/v1/documents?cursor=!!!", 409}, // the gate before the cursor
		{"frank", "/v1/documents?cursor=%C3%A9", 503},
		{"alice", "/v1/jobs", 403}, {"", "/v1/jobs", 401}, {"", "/v1/ingest/x", 401},
	} {
		rec := a.get(c.path, c.who)
		if rec.Code != c.status {
			t.Errorf("%s %s: %d, want %d: %s", c.who, c.path, rec.Code, c.status, rec.Body.String())
		}
		if calls := a.w.taken(); len(calls) != 0 {
			t.Errorf("%s %s: store calls %v", c.who, c.path, calls)
		}
	}
	// hank sees nothing: an empty listing, and no count.
	rec := a.get("/v1/collections", "hank")
	if rec.Code != 200 || rec.Body.String() != `{"collections":[],"default":""}` {
		t.Errorf("hank: %d %s", rec.Code, rec.Body.String())
	}
	if calls := a.w.taken(); len(calls) != 0 {
		t.Errorf("hank: store calls %v", calls)
	}
}

// When authorization cannot decide (the ACL database is gone), the
// listings answer 503 and reach no store.
func TestListingACLOutageIsUnavailable(t *testing.T) {
	a := newListApp(t, nil)
	if err := os.Remove(filepath.Join(a.dir, "acl.db")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/v1/collections", "/v1/documents"} {
		rec := a.get(p, "alice")
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s: %d %s", p, rec.Code, rec.Body.String())
		}
		if calls := a.w.taken(); len(calls) != 0 {
			t.Errorf("%s: store calls %v", p, calls)
		}
	}
}

// Each count is read under its own entry's scope (the scope a query of that
// collection gets), and only visible entries are counted.
func TestCollectionCountScopes(t *testing.T) {
	a := newListApp(t, nil)
	for who, want := range map[string]map[string][]string{
		"bob": {
			"solo": {"bob", "public"}, "team": {"bob", "public", "alice"},
			"dorm": {"bob", "public", "alice"}, "pub": {"bob", "public", "alice"},
		},
		"carol": {
			"golden_shared": {"carol", "public"}, "pub": {"carol", "public", "alice"},
			"grp": {"carol", "public", "alice"},
		},
		"eve": {"pub": {"eve", "public", "alice"}},
		"admin": {
			"golden_shared": {"root", "public"}, "solo": {"root", "public", "bob"},
			"team": {"root", "public", "alice"}, "dorm": {"root", "public", "alice"},
			"pub": {"root", "public", "alice"}, "grp": {"root", "public", "alice"},
			"rest": {"root", "public", "alice"}, "gone": {"root", "public", "alice"},
			"flaky": {"root", "public", "alice"}, "orphan": {"root", "public"},
		},
	} {
		rec := a.get("/v1/collections", who)
		if rec.Code != 200 {
			t.Fatalf("%s: %d %s", who, rec.Code, rec.Body.String())
		}
		got := map[string]map[string][]string{}
		for _, c := range a.w.taken() {
			if got[c.Kind] == nil {
				got[c.Kind] = map[string][]string{}
			}
			if _, dup := got[c.Kind][c.Entry]; dup {
				t.Errorf("%s: %s %s counted twice", who, c.Kind, c.Entry)
			}
			got[c.Kind][c.Entry] = c.Tenants
		}
		for _, kind := range []string{"vector.count", "text.count"} {
			if !reflect.DeepEqual(got[kind], want) {
				t.Errorf("%s %s: %v, want %v", who, kind, got[kind], want)
			}
		}
	}
}

// A count that fails in the store is null; anything that is not a store
// state fails the listing.
func TestCollectionCountFailures(t *testing.T) {
	for name, c := range map[string]struct {
		ve, te          error
		status          int
		nullVec, nullTx bool
		errorLog        bool
	}{
		"vector timeout":      {ve: &vector.Error{Kind: vector.KindTimeout, Op: "count"}, status: 200, nullVec: true},
		"vector not found":    {ve: &vector.Error{Kind: vector.KindNotFound, Op: "count"}, status: 200, nullVec: true},
		"text unreachable":    {te: &text.Error{Kind: text.KindUnreachable, Op: "count"}, status: 200, nullTx: true},
		"text rejected":       {te: &text.Error{Kind: text.KindRejected, Op: "count", Status: 403}, status: 200, nullTx: true, errorLog: true},
		"vector other error":  {ve: errors.New("not a store state"), status: 500},
		"text scope refused":  {te: filters.ErrWrongCollection, status: 500},
		"vector scope absent": {ve: filters.ErrUnscoped, status: 500},
	} {
		t.Run(name, func(t *testing.T) {
			a := newListApp(t, nil)
			a.w.countVE, a.w.countTE = c.ve, c.te
			rec := a.get("/v1/collections", "bob")
			if rec.Code != c.status {
				t.Fatalf("%d %s", rec.Code, rec.Body.String())
			}
			if c.status != 200 {
				if rec.Body.String() != `{"detail":"Internal Server Error"}` {
					t.Errorf("body %s", rec.Body.String())
				}
				return
			}
			var body struct {
				Collections []struct {
					ID        string `json:"id"`
					Count     *int   `json:"count"`
					TextCount *int   `json:"text_count"`
				} `json:"collections"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || len(body.Collections) != 4 {
				t.Fatalf("%v %s", err, rec.Body.String())
			}
			for _, e := range body.Collections {
				if (e.Count == nil) != c.nullVec || (e.TextCount == nil) != c.nullTx {
					t.Errorf("%s: count %v text_count %v", e.ID, e.Count, e.TextCount)
				}
			}
			if has := strings.Contains(a.logs.String(), " ERROR "); has != c.errorLog {
				t.Errorf("ERROR logged = %v:\n%s", has, a.logs.String())
			}
		})
	}
}

type docPage struct {
	docs   []map[string]any
	cursor string
}

func (a *listApp) documents(t *testing.T, who, query string) docPage {
	t.Helper()
	rec := a.get("/v1/documents"+query, who)
	if rec.Code != 200 {
		t.Fatalf("%s %s: %d %s", who, query, rec.Code, rec.Body.String())
	}
	var docs []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &docs); err != nil {
		t.Fatal(err)
	}
	return docPage{docs: docs, cursor: rec.Header().Get(httpapi.HeaderNextCursor)}
}

func tenantsOf(docs []map[string]any) []string {
	seen := map[string]bool{}
	for _, d := range docs {
		m, _ := d["metadata"].(map[string]any)
		seen[m["tenant_id"].(string)] = true
	}
	var out []string
	for t := range seen {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// Every page of a document listing is read under the scope of the caller
// who asks for it; a cursor moves the position and nothing else.
func TestDocumentPagesReapplyTheScope(t *testing.T) {
	a := newListApp(t, nil)
	var all []map[string]any
	q := "?limit=1"
	pages := 0
	for {
		p := a.documents(t, "alice", q)
		all = append(all, p.docs...)
		calls := a.w.taken()
		if len(calls) != 1 || calls[0].Kind != "text.list" || calls[0].Entry != "team" ||
			!reflect.DeepEqual(calls[0].Tenants, []string{"alice", "public"}) || calls[0].Limit != 1 {
			t.Fatalf("page %d: calls %v", pages, calls)
		}
		pages++
		if p.cursor == "" {
			break
		}
		// Replay the same cursor as other callers: each reads its own
		// default under its own scope.
		for who, want := range map[string]lCall{
			"bob":   {Entry: "solo", Tenants: []string{"bob", "public"}},
			"carol": {Entry: "golden_shared", Tenants: []string{"carol", "public"}},
			"admin": {Entry: "golden_shared", Tenants: []string{"root", "public"}},
		} {
			o := a.documents(t, who, "?limit=50&cursor="+url.QueryEscape(p.cursor))
			c := a.w.taken()
			if len(c) != 1 || c[0].Entry != want.Entry || !reflect.DeepEqual(c[0].Tenants, want.Tenants) {
				t.Errorf("%s with alice's cursor: calls %v", who, c)
			}
			for _, tn := range tenantsOf(o.docs) {
				if tn != want.Tenants[0] && tn != "public" {
					t.Errorf("%s with alice's cursor listed a document of %q", who, tn)
				}
			}
		}
		q = "?limit=1&cursor=" + url.QueryEscape(p.cursor)
	}
	if pages != 6 || len(all) != 6 || !reflect.DeepEqual(tenantsOf(all), []string{"alice", "public"}) {
		t.Errorf("alice: %d pages, %d documents of %v", pages, len(all), tenantsOf(all))
	}
	// A cursor naming another tenant's document is only a position.
	p := a.documents(t, "alice", "?cursor="+url.QueryEscape(text.EncodeCursor("team-bob-doc1")))
	if got := tenantsOf(p.docs); !reflect.DeepEqual(got, []string{"public"}) {
		t.Errorf("foreign anchor: tenants %v", got)
	}
}

// A store that returns documents outside the scope fails the request: no
// document, no cursor and no page size from that reply reaches the caller.
func TestDocumentsOutsideTheScopeFailTheRequest(t *testing.T) {
	a := newListApp(t, nil)
	a.w.leaky = true
	rec := a.get("/v1/documents?limit=500", "alice")
	if rec.Code != 500 {
		t.Fatalf("status %d %s", rec.Code, rec.Body.String())
	}
	if c := rec.Header().Get(httpapi.HeaderNextCursor); c != "" {
		t.Errorf("cursor %q sent with a failed listing", c)
	}
	if strings.Contains(rec.Body.String(), "bob") || strings.Contains(rec.Body.String(), "doc") {
		t.Errorf("body %s", rec.Body.String())
	}
	if !strings.Contains(a.logs.String(), "outside the request's scope") {
		t.Errorf("no ERROR logged:\n%s", a.logs.String())
	}
}

// Only an outage and a missing index become an empty listing; every other
// failure surfaces.
func TestDocumentListFailures(t *testing.T) {
	for name, c := range map[string]struct {
		err    error
		status int
		body   string
	}{
		"timeout":            {&text.Error{Kind: text.KindTimeout}, 200, `[]`},
		"unreachable":        {&text.Error{Kind: text.KindUnreachable}, 200, `[]`},
		"5xx":                {&text.Error{Kind: text.KindStore, Status: 502}, 200, `[]`},
		"index not found":    {&text.Error{Kind: text.KindIndexNotFound, Status: 404}, 200, `[]`},
		"login refused":      {&text.Error{Kind: text.KindRejected, Status: 401}, 503, `{"detail":"` + httpapi.DetailListingRejected + `"}`},
		"forbidden":          {&text.Error{Kind: text.KindRejected, Status: 403}, 503, `{"detail":"` + httpapi.DetailListingRejected + `"}`},
		"malformed reply":    {&text.Error{Kind: text.KindBadResponse}, 500, `{"detail":"Internal Server Error"}`},
		"reply too large":    {&text.Error{Kind: text.KindTooLarge}, 500, `{"detail":"Internal Server Error"}`},
		"bad request":        {&text.Error{Kind: text.KindBadRequest, Status: 400}, 500, `{"detail":"Internal Server Error"}`},
		"too many clauses":   {&text.Error{Kind: text.KindTooManyClauses, Status: 400}, 500, `{"detail":"Internal Server Error"}`},
		"malformed cursor":   {text.ErrMalformedCursor, 400, `{"detail":"malformed pagination cursor"}`},
		"wrong collection":   {filters.ErrWrongCollection, 500, `{"detail":"Internal Server Error"}`},
		"anything else":      {errors.New("boom"), 500, `{"detail":"Internal Server Error"}`},
		"index name refused": {&text.IndexNameError{}, 500, `{"detail":"Internal Server Error"}`},
	} {
		t.Run(name, func(t *testing.T) {
			a := newListApp(t, nil)
			a.w.listErr = c.err
			rec := a.get("/v1/documents?limit=500", "alice")
			if rec.Code != c.status || rec.Body.String() != c.body || rec.Header().Get(httpapi.HeaderNextCursor) != "" {
				t.Errorf("%d %q %s", rec.Code, rec.Header().Get(httpapi.HeaderNextCursor), rec.Body.String())
			}
		})
	}
}

// The job routes are not served when the job store is the Python process's
// memory store; the other listings are.
func TestJobRoutesNeedAReadableJobStore(t *testing.T) {
	a := newListApp(t, map[string]string{"JOB_STORE_BACKEND": "memory", "JOB_STORE_PATH": ""})
	for _, p := range []string{"/v1/jobs", "/v1/ingest/" + a.g.Jobs["alice-done"]} {
		if rec := a.get(p, "admin"); rec.Code != http.StatusNotImplemented {
			t.Errorf("%s: %d", p, rec.Code)
		}
	}
	if rec := a.get("/v1/collections", "alice"); rec.Code != 200 {
		t.Errorf("collections: %d", rec.Code)
	}
	if !strings.Contains(a.logs.String(), "JOB_STORE_BACKEND=memory") {
		t.Errorf("no warning logged:\n%s", a.logs.String())
	}
	for _, backend := range []string{"postgres", "nonsense"} {
		if _, err := newListAppErr(t, map[string]string{"JOB_STORE_BACKEND": backend}); err == nil {
			t.Errorf("JOB_STORE_BACKEND=%s: started", backend)
		}
	}
}

// decodeManifest against CollectionManifest.model_validate_json (pydantic
// 2.13, recorded): which files validate and what dim they give.
func TestDecodeManifestMatchesPydantic(t *testing.T) {
	base := `"collection":"c","model":"m"`
	dims := map[string]int{`5`: 5, `5.0`: 5, `"5"`: 5, `" 5"`: 5, `true`: 1, `"5.0"`: 5, `1e1`: 10,
		`-3`: -3, `"5_0"`: 50}
	for in, want := range dims {
		p, err := decodeManifest([]byte(`{` + base + `,"dim":` + in + `}`))
		if err != nil || p.Dim == nil || *p.Dim != want {
			t.Errorf("dim %s: %v %v, want %d", in, p, err, want)
		}
	}
	for _, in := range []string{`5.5`, `null`} {
		if _, err := decodeManifest([]byte(`{` + base + `,"dim":` + in + `}`)); err == nil {
			t.Errorf("dim %s accepted", in)
		}
	}
	good := []string{`"chunk_size":null`, `"chunk_size":"7"`, `"x":1`, `"collection":"d"`, `"chunk_params":{"a":1.5}`}
	for _, in := range good {
		if _, err := decodeManifest([]byte(`{` + base + `,"dim":1,` + in + `}`)); err != nil {
			t.Errorf("%s refused: %v", in, err)
		}
	}
	bad := []string{`"chunk_method":5`, `"chunk_method":null`, `"chunk_params":[]`, `"chunk_params":null`,
		`"source":null`, `"embedding_endpoints":"x"`}
	for _, in := range bad {
		if _, err := decodeManifest([]byte(`{` + base + `,"dim":1,` + in + `}`)); err == nil {
			t.Errorf("%s accepted", in)
		}
	}
	for _, raw := range []string{`[]`, `{}`, `{"collection":"c","model":"m","dim":1} x`,
		"\ufeff" + `{"collection":"c","model":"m","dim":1}`, `{"collection":"c","model":"m","dim":NaN}`} {
		if _, err := decodeManifest([]byte(raw)); err == nil {
			t.Errorf("%q accepted", raw)
		}
	}
	p, err := decodeManifest([]byte(`{"collection":"c","collection":"z","model":"m","dim":1}`))
	if err != nil || p.Collection != "z" {
		t.Errorf("duplicate key: %v %v", p, err)
	}
}
