package app

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/embed"
	"github.com/ragstack/ragstack/internal/tenantapi/filters"
	"github.com/ragstack/ragstack/internal/tenantapi/retrieval"
	"github.com/ragstack/ragstack/internal/tenantapi/text"
	"github.com/ragstack/ragstack/internal/tenantapi/vector"
)

// The admin and statistics routes against the Python answers of
// testdata/gen_admin_golden.py.

type adminCase struct {
	Name     string  `json:"name"`
	Path     string  `json:"path"`
	Who      *string `json:"who"`
	Config   string  `json:"config"`
	Status   int     `json:"status"`
	Response string  `json:"response"`
}

type adminGolden struct {
	Derived  string                       `json:"derived"`
	Keys     map[string]string            `json:"keys"`
	StubPort int                          `json:"stub_port"`
	Corpus   map[string]map[string][2]int `json:"corpus"`
	Physical map[string]string            `json:"physical"`
	Configs  map[string]map[string]string `json:"configs"`
	Cases    []adminCase                  `json:"cases"`
}

func loadAdminGolden(t testing.TB) *adminGolden {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "admin", "golden.json"))
	if err != nil {
		t.Fatal(err)
	}
	var g adminGolden
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	return &g
}

// stubDeps is the generator's stub dependency server, path for path.
func stubDeps() *httptest.Server {
	table := map[string]struct {
		code int
		body string
	}{
		"/emb/health":         {200, `{"status": "ok"}`},
		"/emb/v1/models":      {503, `{"status": "loading"}`},
		"/llm/v1/models":      {503, `{}`},
		"/rr/setup":           {200, `{"models": [{"backends": [{"name": "gpu-a", "state": "running"}, {"name": "gpu-b", "state": "starting"}]}]}`},
		"/ce/health":          {200, `{"status": "ok"}`},
		"/ce/ready":           {200, `{"status": "ready"}`},
		"/gowe/api/v1/health": {200, `{"status": "ok"}`},
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a, ok := table[r.URL.Path]
		if !ok {
			a.code, a.body = 404, `{"detail": "Not Found"}`
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(a.code)
		_, _ = w.Write([]byte(a.body))
	}))
}

// countWorld answers tenant-filtered counts from the generator's corpus.
type countWorld struct {
	corpus map[string]map[string][2]int // entry id -> tenant -> (vector, text)
	failV  bool
	panicT bool          // every text count panics
	delay  time.Duration // every count waits this long (or for its context)

	mu       sync.Mutex
	cur, max int
	calls    int
}

func (w *countWorld) count(entry string, s filters.Scoped, leg int) (int64, error) {
	w.mu.Lock()
	w.cur++
	w.calls++
	if w.cur > w.max {
		w.max = w.cur
	}
	w.mu.Unlock()
	defer func() { w.mu.Lock(); w.cur--; w.mu.Unlock() }()
	if w.delay > 0 {
		time.Sleep(w.delay)
	}
	if leg == 1 && w.panicT {
		panic("a store client bug")
	}
	if err := s.For(entry); err != nil {
		return 0, err
	}
	tenants, err := s.Tenants()
	if err != nil {
		return 0, err
	}
	var n int64
	for _, t := range tenants {
		n += int64(w.corpus[entry][t][leg])
	}
	return n, nil
}

type countVectors struct{ w *countWorld }

func (v countVectors) Collection(entryID, physical string) (vector.Collection, error) {
	return countCollection{w: v.w, id: entryID, name: physical}, nil
}
func (countVectors) Healthcheck(context.Context) error { return nil }
func (countVectors) Close()                            {}

type countCollection struct {
	vector.Collection
	w        *countWorld
	id, name string
}

func (c countCollection) CountTenants(_ context.Context, s filters.Scoped) (int64, error) {
	if c.w.failV {
		return 0, &vector.Error{Kind: vector.KindUnreachable, Op: "count", Collection: c.name}
	}
	return c.w.count(c.id, s, 0)
}

type countTexts struct{ w *countWorld }

func (x countTexts) Store(entryID, index string) (text.Store, error) {
	return countIndex{w: x.w, id: entryID}, nil
}

type countIndex struct {
	text.Store
	w  *countWorld
	id string
}

func (x countIndex) CountTenants(_ context.Context, s filters.Scoped) (int64, error) {
	return x.w.count(x.id, s, 1)
}
func (countIndex) Probe(context.Context) error { return nil }

type nullEmbedder struct{}

func (nullEmbedder) EmbedQuery(context.Context, string) ([]float64, error) { return []float64{0}, nil }

type adminApp struct {
	*App
	g    *adminGolden
	stub *httptest.Server
	env  map[string]string
	w    *countWorld
}

// newAdminApp builds the whole app for one generator configuration over
// copies of its databases; extra overrides settings.
func newAdminApp(t testing.TB, g *adminGolden, config string, extra map[string]string) *adminApp {
	t.Helper()
	stub := stubDeps()
	t.Cleanup(stub.Close)
	host := strings.TrimPrefix(stub.URL, "http://127.0.0.1:")
	dir := t.TempDir()
	for _, n := range []string{"registry.db", "acl.db", "jobs.db"} {
		copyFile(t, filepath.Join("testdata", "admin", n), filepath.Join(dir, n))
	}
	env := map[string]string{
		"COLLECTION_STORE_PATH": filepath.Join(dir, "registry.db"),
		"USER_STORE_PATH":       filepath.Join(dir, "acl.db"),
	}
	for k, v := range g.Configs[config] {
		env[k] = strings.ReplaceAll(strings.ReplaceAll(v, "{stub}", host), "{dir}", dir)
	}
	for k, v := range extra {
		env[k] = strings.ReplaceAll(v, "{stub}", host)
	}
	plainLLMEndpoint(env)
	st, probs := settings.Load(env)
	if len(probs) > 0 {
		t.Fatal(probs)
	}
	w := &countWorld{corpus: g.Corpus}
	a, err := Build(Config{Settings: st, Log: &syncBuf{}, Vector: countVectors{w}, Text: countTexts{w},
		Embedders: func(embed.Policy) (retrieval.QueryEmbedder, error) { return nullEmbedder{}, nil }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return &adminApp{App: a, g: g, stub: stub, env: env, w: w}
}

func (a *adminApp) get(path, who string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if who != "" {
		key, ok := a.g.Keys[who]
		if !ok {
			key = "gk-not-a-key"
		}
		req.Header.Set("X-API-Key", key)
	}
	rec := httptest.NewRecorder()
	a.Handler.ServeHTTP(rec, req)
	return rec
}

var (
	stubAddr = regexp.MustCompile(`127\.0\.0\.1:\d+`)
	userinfo = regexp.MustCompile(`([a-z][a-z0-9+.-]*://)[^/\s@]*@`)
)

// adminNormalise parses raw and re-encodes it with sorted keys, every
// latency_ms number replaced, every stub address replaced, and (pyRedact)
// URL userinfo removed from every string, which is the one rule by which a
// Go body differs from Python's throughout (Go never returns userinfo).
func adminNormalise(t testing.TB, raw []byte, pyRedact bool) string {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return "not JSON: " + string(raw)
	}
	var walk func(k string, x any) any
	walk = func(k string, x any) any {
		switch m := x.(type) {
		case map[string]any:
			for kk, e := range m {
				m[kk] = walk(kk, e)
			}
			if k == "detail-item" {
				delete(m, "input")
				delete(m, "ctx")
			}
		case []any:
			for i := range m {
				item := k
				if k == "detail" {
					item = "detail-item"
				}
				m[i] = walk(item, m[i])
			}
		case float64:
			if k == "latency_ms" {
				return "<ms>"
			}
		case string:
			s := stubAddr.ReplaceAllString(m, "127.0.0.1:<stub>")
			if pyRedact {
				s = userinfo.ReplaceAllString(s, "$1")
			}
			return s
		}
		return x
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(walk("", v)); err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(buf.String())
}

// The reasons a golden case differs from Python beyond the userinfo rule.
const (
	diffESQuery = "config: Go removes the query of elasticsearch_url (it may carry a credential); Python keeps it"
	diffDOI     = "health: doi_resolver is disabled in Go (this process does not ingest); Python reports ok"
)

var adminKnownDifferences = map[string]string{
	"full/config/admin": diffESQuery,
	"full/health/admin": diffDOI,
}

// TestAdminGolden replays every case the Python routes answered against the
// Go handlers over the same databases, settings and dependency answers.
func TestAdminGolden(t *testing.T) {
	g := loadAdminGolden(t)
	apps := map[string]*adminApp{}
	var exact, redacted, listed int
	var unexpected []string
	seen := map[string]bool{}
	for _, c := range g.Cases {
		a := apps[c.Config]
		if a == nil {
			a = newAdminApp(t, g, c.Config, nil)
			apps[c.Config] = a
		}
		who := ""
		if c.Who != nil {
			who = *c.Who
		}
		name := c.Config + "/" + c.Name
		seen[name] = true
		rec := a.get(c.Path, who)
		got := adminNormalise(t, rec.Body.Bytes(), false)
		same := rec.Code == c.Status && got == adminNormalise(t, []byte(c.Response), false)
		sameRedacted := rec.Code == c.Status && got == adminNormalise(t, []byte(c.Response), true)
		_, known := adminKnownDifferences[name]
		switch {
		case (same || sameRedacted) && known:
			t.Errorf("%s: listed as a known difference and agrees", name)
		case same:
			exact++
		case sameRedacted:
			redacted++
		case known:
			listed++
		default:
			unexpected = append(unexpected, name+"\n   python "+itoa(c.Status)+" "+adminNormalise(t, []byte(c.Response), true)+
				"\n   go     "+itoa(rec.Code)+" "+got)
		}
		// Never answer where Python refuses, never refuse where Python answers.
		if (rec.Code >= 400) != (c.Status >= 400) {
			t.Errorf("%s: Python %d, Go %d", name, c.Status, rec.Code)
		}
	}
	for name := range adminKnownDifferences {
		if !seen[name] {
			t.Errorf("known difference %q names no case", name)
		}
	}
	sort.Strings(unexpected)
	for _, u := range unexpected {
		t.Error(u)
	}
	t.Logf("admin golden: %d cases; %d identical; %d identical once Python's URL userinfo is removed; %d listed differences",
		len(g.Cases), exact, redacted, listed)
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

// TestAdminGoldenListedDifferences pins what the listed differences are, so
// a listed case cannot hide another difference.
func TestAdminGoldenListedDifferences(t *testing.T) {
	g := loadAdminGolden(t)
	a := newAdminApp(t, g, "full", nil)
	find := func(name string) adminCase {
		for _, c := range g.Cases {
			if c.Config+"/"+c.Name == name {
				return c
			}
		}
		t.Fatalf("no case %s", name)
		return adminCase{}
	}
	decode := func(s string) map[string]any {
		var m map[string]any
		if err := json.Unmarshal([]byte(adminNormalise(t, []byte(s), true)), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	// config: equal once elasticsearch_url loses its query.
	py := decode(find("full/config/admin").Response)
	py["elasticsearch_url"] = strings.SplitN(py["elasticsearch_url"].(string), "?", 2)[0]
	gobody := decode(a.get("/v1/config", "admin").Body.String())
	if pj, gj := mustJSON(t, py), mustJSON(t, gobody); pj != gj {
		t.Errorf("config differs beyond the query:\npython %s\ngo     %s", pj, gj)
	}
	// health: equal once doi_resolver is replaced.
	py = decode(find("full/health/admin").Response)
	gobody = decode(a.get("/v1/health/deep", "admin").Body.String())
	pc, gc := py["checks"].([]any), gobody["checks"].([]any)
	if len(pc) != 9 || len(gc) != 9 {
		t.Fatalf("checks: %d, %d", len(pc), len(gc))
	}
	if gd := gc[8].(map[string]any); gd["name"] != "doi_resolver" || gd["state"] != "disabled" || gd["ok"] != true {
		t.Errorf("doi_resolver: %v", gd)
	}
	pc[8], gc[8] = nil, nil
	if pj, gj := mustJSON(t, py), mustJSON(t, gobody); pj != gj {
		t.Errorf("health differs beyond doi_resolver:\npython %s\ngo     %s", pj, gj)
	}
}

func mustJSON(t testing.TB, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestConfigKeyOrderMatchesPython: /v1/config's keys are Python's, in
// Python's order.
func TestConfigKeyOrderMatchesPython(t *testing.T) {
	g := loadAdminGolden(t)
	for _, cfg := range []string{"full", "minimal"} {
		a := newAdminApp(t, g, cfg, nil)
		var py string
		for _, c := range g.Cases {
			if c.Config == cfg && c.Name == "config/admin" {
				py = c.Response
			}
		}
		want, got := topKeys(t, []byte(py)), topKeys(t, a.get("/v1/config", "admin").Body.Bytes())
		if strings.Join(want, ",") != strings.Join(got, ",") {
			t.Errorf("%s: key order\npython %v\ngo     %v", cfg, want, got)
		}
	}
}

func topKeys(t testing.TB, raw []byte) []string {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		t.Fatalf("not an object: %s", raw)
	}
	var keys []string
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, tok.(string))
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			t.Fatal(err)
		}
	}
	return keys
}

var fakeSecret = regexp.MustCompile(`FAKE-[A-Za-z0-9-]+`)

// TestAdminBodiesCarryNoSecret plants every credential of the fully
// populated configuration (keys, passwords inside URLs and DSNs, the key
// maps) plus the Go-only keys, calls the five routes as every principal,
// and scans each body for every planted value. It also records which
// Python bodies carry one (the golden), for the report.
func TestAdminBodiesCarryNoSecret(t *testing.T) {
	g := loadAdminGolden(t)
	// The numeric values carry six decimals so that no latency (rounded to
	// one or two decimals) or count in a body can contain one by chance.
	goOnly := map[string]string{
		"REQUEST_DEADLINE_SECONDS": "61.250173", "QUERY_PARTIAL_LEGS": "false", "TENANT_QUEUE_WAIT_SECONDS": "9.750291",
		"REGISTRY_RELOAD_SECONDS": "4.500387", "MODEL_URL_ALLOWLIST_PORTLESS_ANY": "false", "GO_REGISTRY_TOUCH_ENABLED": "false",
	}
	a := newAdminApp(t, g, "full", goOnly)
	secrets := map[string]bool{}
	for k, v := range g.Configs["full"] {
		for _, m := range fakeSecret.FindAllString(v, -1) {
			secrets[m] = true
		}
		if f, ok := settings.Lookup(k); ok && f.Class == settings.Secret && v != "" {
			secrets[v] = true
		}
	}
	for _, k := range g.Keys {
		secrets[k] = true
	}
	if len(secrets) < 20 {
		t.Fatalf("only %d planted secrets", len(secrets))
	}
	paths := []string{"/v1/config", "/v1/stats/stores", "/v1/stats/tenants", "/v1/stats/tenants?counts=false",
		"/v1/stats/models", "/v1/health/deep"}
	for _, who := range []string{"admin", "alice", "carol", "svc", "nobody", ""} {
		for _, p := range paths {
			body := a.get(p, who).Body.String()
			for s := range secrets {
				if strings.Contains(body, s) {
					t.Errorf("%s as %q: the body carries a planted secret (%d bytes)", p, who, len(s))
				}
			}
			for k, v := range goOnly {
				if strings.Contains(body, k) || strings.Contains(strings.ToLower(body), strings.ToLower(k)) ||
					(strings.Contains(v, ".") && strings.Contains(body, v)) {
					t.Errorf("%s as %q: the body names Go-only key %s or its value", p, who, k)
				}
			}
		}
	}
	// The Python bodies of the same configuration, for the report.
	refCounts := map[string]int{}
	for _, c := range g.Cases {
		for s := range secrets {
			if strings.Contains(c.Response, s) {
				refCounts[c.Config+"/"+c.Name]++
			}
		}
	}
	names := make([]string, 0, len(refCounts))
	for n := range refCounts {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		t.Logf("reference body %s: %d planted value(s) (admin-only routes)", n, refCounts[n])
	}
}

// plainLLMEndpoint removes userinfo, query and fragment from LLM_ENDPOINT:
// the generation client refuses such an endpoint when the app is built, so
// a fixture that plants them there could not start.
func plainLLMEndpoint(env map[string]string) {
	u, err := url.Parse(env["LLM_ENDPOINT"])
	if err != nil || env["LLM_ENDPOINT"] == "" {
		return
	}
	u.User, u.RawQuery, u.Fragment = nil, "", ""
	env["LLM_ENDPOINT"] = u.String()
}
