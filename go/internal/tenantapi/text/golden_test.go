package text

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/filters"
)

// fakeKey is the generator's API_KEY: not a credential.
const fakeKey = "fake-test-key"

type captured struct {
	Method        string  `json:"method"`
	Path          string  `json:"path"`
	Query         string  `json:"query"`
	ContentType   *string `json:"content_type"`
	Accept        *string `json:"accept"`
	Authorization *string `json:"authorization"`
	Body          string  `json:"body"`
}

type pyGolden struct {
	Search []struct {
		Name    string   `json:"name"`
		Filters string   `json:"filters"`
		Exclude bool     `json:"exclude_boilerplate"`
		Tenant  string   `json:"tenant"`
		Extra   []string `json:"extra"`
		Query   string   `json:"query"`
		TopK    int      `json:"top_k"`
		Boost   *string  `json:"boost"`
		Request captured `json:"request"`
	} `json:"search"`
	Count []struct {
		Name    string   `json:"name"`
		Tenants []string `json:"tenants"`
		Request captured `json:"request"`
	} `json:"count"`
	List []struct {
		Name    string   `json:"name"`
		Tenants []string `json:"tenants"`
		Limit   int      `json:"limit"`
		Cursor  *string  `json:"cursor"`
		Request captured `json:"request"`
	} `json:"list"`
	Glossary []struct {
		Name    string   `json:"name"`
		IDs     []string `json:"ids"`
		Tenants []string `json:"tenants"`
		Timeout *float64 `json:"timeout"`
		Request captured `json:"request"`
	} `json:"glossary"`
	Index []struct {
		Name     string     `json:"name"`
		Index    string     `json:"index"`
		APIKey   bool       `json:"api_key"`
		Requests []captured `json:"requests"`
	} `json:"index"`
	Cursor []struct {
		Token  string  `json:"token"`
		OK     *bool   `json:"ok"`
		DocID  string  `json:"doc_id"`
		Encode *string `json:"encode"`
	} `json:"cursor"`
}

func loadGolden(t *testing.T) pyGolden {
	t.Helper()
	b, err := os.ReadFile("testdata/python_requests.json")
	if err != nil {
		t.Fatal(err)
	}
	var g pyGolden
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	return g
}

// tset is the tests' filters.Readable; production code gets one from the
// tenancy package only.
type tset []string

func (t tset) ReadableTenants() []string { return t }
func (t tset) CollectionID() string      { return testEntry }

// testEntry is the registry entry id of the tests' Stores and scopes. It is
// deliberately not an index name used anywhere in the tests.
const testEntry = "entry-1"

// readableTenants is tenancy.readable_tenants.
func readableTenants(tenant string, extra []string) tset {
	base := tset{tenant, "public"}
	if tenant == "public" {
		base = tset{"public"}
	}
	for _, e := range extra {
		dup := false
		for _, b := range base {
			dup = dup || b == e
		}
		if e != "" && !dup {
			base = append(base, e)
		}
	}
	return base
}

func scoped(t *testing.T, raw string, exclude bool, r filters.Readable) filters.Scoped {
	t.Helper()
	e, err := filters.Parse(json.RawMessage(raw))
	if err != nil {
		t.Fatalf("parse %s: %v", raw, err)
	}
	if exclude {
		e = e.WithExcludeBoilerplate()
	}
	s, err := e.Scope(r)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// recorder is an httptest server that records requests and answers with
// canned bodies.
type recorder struct {
	*httptest.Server
	mu   sync.Mutex
	reqs []captured
	// respond, when set, writes the answer; default an empty search/count.
	respond func(w http.ResponseWriter, r *http.Request, body []byte)
}

func newRecorder(t *testing.T) *recorder {
	rec := &recorder{}
	rec.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		c := captured{Method: r.Method, Path: r.URL.EscapedPath(), Query: r.URL.RawQuery, Body: string(body)}
		hdr := func(k string) *string {
			if v, ok := r.Header[http.CanonicalHeaderKey(k)]; ok {
				return &v[0]
			}
			return nil
		}
		c.ContentType, c.Accept, c.Authorization = hdr("content-type"), hdr("accept"), hdr("authorization")
		rec.mu.Lock()
		rec.reqs = append(rec.reqs, c)
		respond := rec.respond
		rec.mu.Unlock()
		if respond != nil {
			respond(w, r, body)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"count":0,"hits":{"total":{"value":0,"relation":"eq"},"hits":[]},"aggregations":{"docs":{"buckets":[]}}}`)
	}))
	t.Cleanup(rec.Close)
	return rec
}

func (r *recorder) take(t *testing.T) []captured {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.reqs
	r.reqs = nil
	return out
}

func (r *recorder) one(t *testing.T) captured {
	t.Helper()
	got := r.take(t)
	if len(got) != 1 {
		t.Fatalf("want one request, got %d", len(got))
	}
	return got[0]
}

func storeAt(t *testing.T, url, index string, boost float64, key bool) Store {
	t.Helper()
	timeout := 30.0
	o := Options{Backend: BackendElasticsearch, URL: NewEndpoint(url), Timeout: &timeout, GlossaryBoost: boost}
	if key {
		o.APIKey = settings.NewHidden(fakeKey)
	}
	p, err := NewPool(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	s, err := p.Store(testEntry, index)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func sameRequest(t *testing.T, name string, got, want captured) {
	t.Helper()
	str := func(p *string) string {
		if p == nil {
			return "<absent>"
		}
		return *p
	}
	if got.Method != want.Method || got.Path != want.Path || got.Query != want.Query {
		t.Errorf("%s: request line\n got %s %s ?%s\nwant %s %s ?%s", name,
			got.Method, got.Path, got.Query, want.Method, want.Path, want.Query)
	}
	if str(got.ContentType) != str(want.ContentType) || str(got.Accept) != str(want.Accept) {
		t.Errorf("%s: media types got %q/%q want %q/%q", name,
			str(got.ContentType), str(got.Accept), str(want.ContentType), str(want.Accept))
	}
	if str(got.Authorization) != str(want.Authorization) {
		t.Errorf("%s: authorization header differs (presence or scheme)", name)
	}
	if got.Body != want.Body {
		t.Errorf("%s: body\n got %s\nwant %s", name, got.Body, want.Body)
	}
}

func parseBoost(t *testing.T, s *string) float64 {
	if s == nil {
		return 0
	}
	if *s == "nan" {
		return math.NaN()
	}
	f, err := strconv.ParseFloat(*s, 64)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestGoldenSearch(t *testing.T) {
	g := loadGolden(t)
	if len(g.Search) < 100 {
		t.Fatalf("only %d search rows", len(g.Search))
	}
	rec := newRecorder(t)
	ctx := context.Background()
	for _, row := range g.Search {
		st := storeAt(t, rec.URL, "ragstack", parseBoost(t, row.Boost), true)
		s := scoped(t, row.Filters, row.Exclude, readableTenants(row.Tenant, row.Extra))
		if _, err := st.Search(ctx, row.Query, row.TopK, s); err != nil {
			t.Fatalf("%s: %v", row.Name, err)
		}
		sameRequest(t, row.Name, rec.one(t), row.Request)
	}
}

func TestGoldenCountListGlossary(t *testing.T) {
	g := loadGolden(t)
	rec := newRecorder(t)
	ctx := context.Background()
	st := storeAt(t, rec.URL, "ragstack", 0, true)
	for _, row := range g.Count {
		if _, err := st.CountTenants(ctx, scoped(t, "{}", false, tset(row.Tenants))); err != nil {
			t.Fatal(err)
		}
		sameRequest(t, "count/"+row.Name, rec.one(t), row.Request)
	}
	for _, row := range g.List {
		cursor := ""
		if row.Cursor != nil {
			cursor = *row.Cursor
		}
		if _, err := st.ListDocuments(ctx, scoped(t, "{}", false, tset(row.Tenants)), row.Limit, cursor); err != nil {
			t.Fatalf("list/%s: %v", row.Name, err)
		}
		sameRequest(t, "list/"+row.Name, rec.one(t), row.Request)
	}
	for _, row := range g.Glossary {
		var d time.Duration
		if row.Timeout != nil {
			d = time.Duration(*row.Timeout * float64(time.Second))
		}
		if _, err := st.SymbolGlossaries(ctx, row.IDs, scoped(t, "{}", false, tset(row.Tenants)), d); err != nil {
			t.Fatal(err)
		}
		sameRequest(t, "glossary/"+row.Name, rec.one(t), row.Request)
	}
}

func TestGoldenIndexNames(t *testing.T) {
	g := loadGolden(t)
	rec := newRecorder(t)
	ctx := context.Background()
	for _, row := range g.Index {
		var st Store
		if ValidateIndexName(row.Index) == nil {
			st = storeAt(t, rec.URL, row.Index, 0, row.APIKey)
		} else {
			// A name Pool.Store refuses (the quoting row) is still replayed
			// on an esIndex built directly, so the path quoting stays pinned
			// to Python's as a second line of defence.
			def := storeAt(t, rec.URL, "ragstack", 0, row.APIKey).(*esIndex)
			st = &esIndex{cl: def.cl, id: testEntry, name: row.Index}
		}
		if _, err := st.Search(ctx, "x", 3, scoped(t, "{}", false, readableTenants("acme", nil))); err != nil {
			t.Fatal(err)
		}
		if _, err := st.CountTenants(ctx, scoped(t, "{}", false, tset{"acme"})); err != nil {
			t.Fatal(err)
		}
		if _, err := st.ListDocuments(ctx, scoped(t, "{}", false, tset{"acme"}), 2, ""); err != nil {
			t.Fatal(err)
		}
		got := rec.take(t)
		if len(got) != len(row.Requests) {
			t.Fatalf("%s: %d requests, want %d", row.Name, len(got), len(row.Requests))
		}
		for i := range got {
			sameRequest(t, row.Name+"/"+strconv.Itoa(i), got[i], row.Requests[i])
		}
	}
}

func TestGoldenCursor(t *testing.T) {
	g := loadGolden(t)
	n := 0
	for _, row := range g.Cursor {
		if row.Encode != nil {
			if got := EncodeCursor(*row.Encode); got != row.Token {
				t.Errorf("EncodeCursor(%q) = %q, want %q", *row.Encode, got, row.Token)
			}
			if back, err := DecodeCursor(row.Token); err != nil || back != *row.Encode {
				t.Errorf("round trip %q: %q %v", *row.Encode, back, err)
			}
			n++
			continue
		}
		got, err := DecodeCursor(row.Token)
		if *row.OK {
			if err != nil || got != row.DocID {
				t.Errorf("DecodeCursor(%q) = %q, %v; want %q", row.Token, got, err, row.DocID)
			}
		} else if err != ErrMalformedCursor {
			t.Errorf("DecodeCursor(%q) = %q, %v; want ErrMalformedCursor", row.Token, got, err)
		}
		n++
	}
	if n < 30 {
		t.Fatalf("only %d cursor rows", n)
	}
}

// TestCursorFuzzDifferential replays testdata/cursor_fuzz.json, Python's
// decode_cursor verdict on thousands of seeded fuzzed tokens
// ([token, doc_id] accepted, [token] refused): Go must agree on every row.
func TestCursorFuzzDifferential(t *testing.T) {
	raw, err := os.ReadFile("testdata/cursor_fuzz.json")
	if err != nil {
		t.Fatal(err)
	}
	var rows [][]string
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) < 2000 {
		t.Fatalf("only %d fuzz rows", len(rows))
	}
	accepted, afterPad := 0, 0
	for _, r := range rows {
		got, err := DecodeCursor(r[0])
		switch len(r) {
		case 2:
			accepted++
			if err != nil || got != r[1] {
				t.Errorf("DecodeCursor(%q) = %q, %v; Python accepts it as %q", r[0], got, err, r[1])
			}
		case 1:
			if i := strings.IndexByte(r[0], '='); i >= 0 && !isASCII(r[0][i:]) {
				afterPad++
			}
			if err != ErrMalformedCursor {
				t.Errorf("DecodeCursor(%q) = %q, %v; Python refuses it", r[0], got, err)
			}
		default:
			t.Fatalf("bad row %q", r)
		}
	}
	if accepted < 200 || afterPad < 20 {
		t.Fatalf("corpus too thin: %d accepted, %d with non-ASCII after a pad", accepted, afterPad)
	}
}

// TestCursorNonASCIIAfterPad is the review's example: a2b_base64 stops at
// the pad and never reads "é", but str.encode("ascii") already refused it.
func TestCursorNonASCIIAfterPad(t *testing.T) {
	for _, tok := range []string{"ShK=éC72", "ZG9j=é", "ZG9jLTAwNDI=é", "ZG==\x80"} {
		if got, err := DecodeCursor(tok); err != ErrMalformedCursor {
			t.Errorf("DecodeCursor(%q) = %q, %v; want ErrMalformedCursor", tok, got, err)
		}
	}
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}
