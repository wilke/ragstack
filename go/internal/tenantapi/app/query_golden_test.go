package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/rerank"
)

// The generation routes' golden cases (testdata/gen_query_golden.py): the
// Python routes' answers and every chat request they sent, over the read
// fixture's collections, a deterministic fake LLM and crossencoder sidecar.
// The Go app gets the same settings per profile, the same files and the
// same two fakes (fakeLLMReply, fakeRerankReply below, the Python functions
// line for line), and every case is compared on status, headers, the
// normalised body AND the normalised list of chat requests.

type qCase struct {
	gCase
	Profile  string          `json:"profile"`
	LLMCalls json.RawMessage `json:"llm_calls"`
}

type qProfile struct {
	Env    map[string]string `json:"env"`
	Models json.RawMessage   `json:"models"`
}

type qGolden struct {
	golden
	Templates json.RawMessage     `json:"templates"`
	Profiles  map[string]qProfile `json:"profiles"`
	Cases     []qCase             `json:"cases"`
}

func loadQueryGolden(t testing.TB) *qGolden {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "query", "golden.json"))
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var g qGolden
	if err := dec.Decode(&g); err != nil {
		t.Fatal(err)
	}
	return &g
}

// --- the fake model service --------------------------------------------------

type llmCall struct {
	URL  string  `json:"url"`
	Auth *string `json:"auth"`
	Body any     `json:"body"`
}

// fakeModels is the http.RoundTripper both the LLM client and the reranker
// use in these tests: nothing leaves the process.
type fakeModels struct {
	mu    sync.Mutex
	calls []llmCall
	n     int // every chat request, recorded or not
}

func (f *fakeModels) take() []llmCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.calls
	f.calls = nil
	if c == nil {
		c = []llmCall{}
	}
	return c
}

func (f *fakeModels) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.n
}

func (f *fakeModels) RoundTrip(r *http.Request) (*http.Response, error) {
	raw, _ := io.ReadAll(r.Body)
	_ = r.Body.Close()
	var body any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&body) != nil {
		body = nil
	}
	var status int
	var out any
	switch {
	case strings.HasSuffix(r.URL.Path, "/v1/chat/completions"):
		var auth *string
		if a := r.Header.Get("Authorization"); a != "" {
			auth = &a
		}
		f.mu.Lock()
		f.calls = append(f.calls, llmCall{URL: r.URL.String(), Auth: auth, Body: body})
		f.n++
		f.mu.Unlock()
		status, out = fakeLLMReply(body)
	case strings.HasSuffix(r.URL.Path, "/rerank"):
		status, out = fakeRerankReply(body)
	default:
		status, out = 404, map[string]any{"detail": "Not Found"}
	}
	h := http.Header{}
	var b []byte
	if s, ok := out.(string); ok {
		b = []byte(s)
		h.Set("Content-Type", "text/plain")
	} else {
		b, _ = json.Marshal(out)
		h.Set("Content-Type", "application/json")
	}
	return &http.Response{StatusCode: status, Status: strconv.Itoa(status) + " " + http.StatusText(status),
		Header: h, Body: io.NopCloser(bytes.NewReader(b)), ContentLength: int64(len(b)), Request: r,
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1}, nil
}

// pyStr is Python's str() of a JSON value as the fake LLM formats it.
func pyStr(v any) string {
	switch t := v.(type) {
	case nil:
		return "None"
	case string:
		return t
	case json.Number:
		return t.String()
	case bool:
		if t {
			return "True"
		}
		return "False"
	}
	return fmt.Sprint(v)
}

func fakeDigest(body map[string]any) string {
	msgs, _ := body["messages"].([]any)
	parts := make([]string, len(msgs))
	for i, m := range msgs {
		mm, _ := m.(map[string]any)
		parts[i] = pyStr(mm["role"]) + "\x01" + pyStr(mm["content"])
	}
	key := pyStr(body["model"]) + "|" + pyStr(body["max_tokens"]) + "|" + strings.Join(parts, "\x00")
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])[:16]
}

// fakeLLMReply is gen_query_golden.llm_reply.
func fakeLLMReply(raw any) (int, any) {
	body, ok := raw.(map[string]any)
	if !ok {
		return 400, map[string]any{"error": "bad request"}
	}
	msgs, _ := body["messages"].([]any)
	texts := make([]string, len(msgs))
	for i, m := range msgs {
		mm, _ := m.(map[string]any)
		texts[i] = pyStr(mm["content"])
	}
	text := strings.Join(texts, "\n")
	d := fakeDigest(body)
	model := body["model"]
	answer := func(content any, finish string) (int, any) {
		return 200, map[string]any{"id": "x", "model": model, "choices": []any{map[string]any{"index": 0,
			"message": map[string]any{"role": "assistant", "content": content}, "finish_reason": finish}}}
	}
	if strings.Contains(text, "alternative phrasings of the following question") || strings.Contains(text, "Hypothetical answer:") {
		switch {
		case strings.Contains(text, "[rw:fail]"):
			return 500, map[string]any{"error": "rewrite failed"}
		case strings.Contains(text, "[rw:empty]"):
			return answer("", "stop")
		case strings.Contains(text, "Hypothetical answer:"):
			return answer("  hypothetical passage "+d[:8]+" about the receptor  \n", "stop")
		}
		return answer("  first variant "+d[:6]+"\n\nfirst variant "+d[:6]+"\r\nsecond variant "+d[6:12]+"\n"+
			"    third variant "+d[12:16]+"\n", "stop")
	}
	for _, code := range []string{"500", "503", "401"} {
		if strings.Contains(text, "[llm:"+code+"]") {
			n, _ := strconv.Atoi(code)
			return n, map[string]any{"error": map[string]any{"type": "upstream", "message": "fake failure"}}
		}
	}
	switch {
	case strings.Contains(text, "[llm:empty]"):
		return answer("", "stop")
	case strings.Contains(text, "[llm:null]"):
		return answer(nil, "length")
	case strings.Contains(text, "[llm:length]"):
		return answer(fmt.Sprintf("PARTIAL[%s] %s", pyStr(model), d), "length")
	case strings.Contains(text, "[llm:nochoices]"):
		return 200, map[string]any{"choices": []any{}}
	case strings.Contains(text, "[llm:notjson]"):
		return 200, "not json at all"
	case strings.Contains(text, "[llm:array]"):
		return 200, []any{}
	case strings.Contains(text, "[llm:space]"):
		return answer("   ", "stop")
	}
	return answer(fmt.Sprintf("ANS[%s] %s", pyStr(model), d), "stop")
}

func fakeRRScore(query, doc string) float64 {
	sum := sha256.Sum256([]byte(query + "\x00" + doc))
	n, _ := strconv.ParseUint(hex.EncodeToString(sum[:])[:6], 16, 32)
	return float64(n) / float64(1<<24)
}

// fakeRerankReply is gen_query_golden.rerank_reply.
func fakeRerankReply(raw any) (int, any) {
	body, _ := raw.(map[string]any)
	query, _ := body["query"].(string)
	docs, _ := body["documents"].([]any)
	topK, _ := strconv.Atoi(pyStr(body["top_k"]))
	if strings.Contains(query, "[rr:500]") {
		return 500, map[string]any{"detail": "rerank failed"}
	}
	type si struct {
		s float64
		i int
	}
	var sc []si
	for i, d := range docs {
		s, _ := d.(string)
		sc = append(sc, si{fakeRRScore(query, s), i})
	}
	sort.SliceStable(sc, func(a, b int) bool {
		if sc[a].s != sc[b].s {
			return sc[a].s > sc[b].s
		}
		return sc[a].i < sc[b].i
	})
	if topK < len(sc) {
		sc = sc[:topK]
	}
	scores, idx := []any{}, []any{}
	for _, x := range sc {
		scores = append(scores, x.s)
		idx = append(idx, x.i)
	}
	return 200, map[string]any{"scores": scores, "indices": idx}
}

// --- the app of a profile ------------------------------------------------------

type queryApp struct {
	*readApp
	llm *fakeModels
}

// newQueryApp is the whole app of one golden profile: the generator's
// registry and ACL databases, the read fakes, the profile's settings, the
// templates and model registry files, and fakeModels behind every model
// call.
func newQueryApp(t testing.TB, g *qGolden, profile string, extra map[string]string) *queryApp {
	t.Helper()
	prof, ok := g.Profiles[profile]
	if !ok {
		t.Fatalf("no profile %q", profile)
	}
	dir := t.TempDir()
	for _, n := range []string{"registry.db", "acl.db"} {
		copyFile(t, filepath.Join("testdata", "query", n), filepath.Join(dir, n))
	}
	if err := os.WriteFile(filepath.Join(dir, "templates.json"), g.Templates, 0o600); err != nil {
		t.Fatal(err)
	}
	if len(prof.Models) > 0 && string(prof.Models) != "null" {
		if err := os.WriteFile(filepath.Join(dir, "models.json"), prof.Models, 0o600); err != nil {
			t.Fatal(err)
		}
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
		"RERANKER_PROVIDER": "sidecar",
	}
	for k, v := range prof.Env {
		env[k] = strings.ReplaceAll(v, "{dir}", dir)
	}
	for k, v := range extra {
		env[k] = v
	}
	st, probs := settings.Load(env)
	if len(probs) > 0 {
		t.Fatal(probs)
	}
	fm := &fakeModels{}
	w := newWorld(&g.golden)
	logs := &syncBuf{}
	rr, err := newRerankers(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	rr.env.Transport = fm
	if rr.def, err = rerank.NewDefault(st, rr.cur, rr.env); err != nil {
		t.Fatal(err)
	}
	a, err := Build(Config{Settings: st, Log: logs, Vector: fakeVectors{w}, Text: fakeTexts{w},
		Embedders: w.embedders, Rerankers: rr, LLMTransport: fm})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	w.taken()
	return &queryApp{readApp: &readApp{App: a, w: w, g: &g.golden, logs: logs, st: st}, llm: fm}
}

// --- the comparison ------------------------------------------------------------

// queryDifferences are the cases where Go deliberately answers otherwise.
// The direction is in each reason; none is a Go 200 with data where Python
// refuses.
var queryDifferences = func() map[string]string {
	const (
		gate     = "gate: Go refuses an endpoint MODEL_URL_ALLOWLIST does not permit (400), sending nothing; the reference answers 200"
		creds    = "params: Go refuses params with a credential-like key (400), sending nothing; the reference answers 200"
		reserved = "params: Go refuses params setting a reserved chat field (model, messages, stream, tools, n, user, ...; any case) (400), sending nothing; the reference answers 200"
		listing  = "listing: Go omits the entries it would refuse (gate, no base_urls, params); the reference lists every entry"
	)
	m := map[string]string{
		"llm/llm-fail/blocked-host":            gate,
		"llm/override/llm-rewrite/llm-blocked": gate,
		"llm/raw/garbage":                      diffValidationText,
		"llm/validate/stream-str":              diffValidationText,
	}
	for _, name := range ownReasonCases {
		m[name] = ownReason
	}
	for _, p := range []string{"llm", "nollm", "assigned"} {
		m[p+"/override/llm/llm-blocked"] = gate
		m[p+"/override/llm/llm-cred"] = creds
		m[p+"/override/llm/llm-modelparam"] = reserved
		for _, who := range []string{"admin", "alice", "carol"} {
			m[p+"/models/"+who] = listing
		}
	}
	return m
}()

// ownReason: a degraded reason (or a rerank_unavailable detail) is built
// from Go's closed set of texts (generate/sanitize.go, rerank/errors.go),
// which never names an endpoint URL. These cases must agree once the
// reference's " for url '...'" part is removed from its body.
const ownReason = "Go returns its own reason text"

var ownReasonCases = []string{
	"assigned/rewrite/s1/q1",
	"assigned/rewrite/s2/q1",
	"assigned/rewrite/s3/q1",
	"assigned/rewrite/s4/q1",
	"assigned/rewrite/s8/q1",
	"assigned/template-req/llm-500",
	"llm/fallback-repr/0",
	"llm/fallback-repr/1",
	"llm/fallback-repr/2",
	"llm/fallback-repr/3",
	"llm/fallback-repr/4",
	"llm/fallback-repr/5",
	"llm/fallback-repr/6",
	"llm/fallback-repr/7",
	"llm/llm-fail/401",
	"llm/llm-fail/401/no-sources",
	"llm/llm-fail/401/override",
	"llm/llm-fail/500",
	"llm/llm-fail/500/no-sources",
	"llm/llm-fail/500/override",
	"llm/llm-fail/503",
	"llm/llm-fail/503/no-sources",
	"llm/llm-fail/503/override",
	"llm/rerank/fail",
	"llm/rerank/fail-required",
	"llm/rerank/override-fail",
	"llm/retrieve-rewrite/s1/q1",
	"llm/retrieve-rewrite/s2/q1",
	"llm/retrieve-rewrite/s3/q1",
	"llm/retrieve-rewrite/s4/q1",
	"llm/retrieve-rewrite/s8/q1",
	"llm/rewrite/s1/q1",
	"llm/rewrite/s2/q1",
	"llm/rewrite/s3/q1",
	"llm/rewrite/s4/q1",
	"llm/rewrite/s8/q1",
	"llm/template-req/llm-500",
	"nollm/rerank/override-fail",
	"tight/llm-fail/401",
	"tight/llm-fail/500",
	"tight/llm-fail/503",
	"tight/rewrite/s1/q1",
	"tight/rewrite/s2/q1",
	"tight/rewrite/s3/q1",
	"tight/rewrite/s4/q1",
	"tight/rewrite/s8/q1",
}

var forURLRE = regexp.MustCompile(` for url '[^']*'`)

func TestQueryGolden(t *testing.T) {
	g := loadQueryGolden(t)
	apps := map[string]*queryApp{}
	var exact, echo, listed int
	var unexpected []string
	seen := map[string]bool{}
	byStatus := map[int]int{}
	for _, c := range g.Cases {
		a := apps[c.Profile]
		if a == nil {
			a = newQueryApp(t, g, c.Profile, nil)
			apps[c.Profile] = a
		}
		who := ""
		if c.Who != nil {
			who = *c.Who
		}
		var body io.Reader
		if c.Body != nil {
			body = strings.NewReader(*c.Body)
		}
		a.llm.take()
		rec := a.do(c.Method, c.Path, who, c.ContentType, body)
		calls, _ := json.Marshal(a.llm.take())
		got := normalise(t, rec.Body.Bytes())
		gotCalls := normalise(t, calls)
		wantCalls := normalise(t, c.LLMCalls)
		same := func(want string) []string {
			var d []string
			if rec.Code != c.Status {
				d = append(d, "status")
			}
			if rec.Header().Get("Retry-After") != c.Headers["retry-after"] {
				d = append(d, "retry-after")
			}
			if rec.Header().Get("Content-Type") != c.Headers["content-type"] {
				d = append(d, "content-type")
			}
			if got != want {
				d = append(d, "body")
			}
			if gotCalls != wantCalls {
				d = append(d, "llm-calls")
			}
			return d
		}
		want := normalise(t, c.Response)
		diffs := same(want)
		viaEcho := false
		if len(diffs) > 0 && c.Status == 422 {
			if d := same(stripEcho(t, c.Response)); len(d) == 0 {
				diffs, viaEcho = nil, true
			}
		}
		// Go must never serve data where Python refuses.
		if c.Status >= 400 && rec.Code == 200 {
			t.Errorf("%s: Python %d, Go 200", c.Name, c.Status)
		}
		why, known := queryDifferences[c.Name]
		seen[c.Name] = true
		if known && why == ownReason {
			// Only the URL may differ.
			if d := same(normalise(t, forURLRE.ReplaceAll(c.Response, nil))); len(d) > 0 {
				t.Errorf("%s: differs beyond the reason's URL %v\n   python %s\n   go     %s", c.Name, d, clip(want), clip(got))
			}
		}
		switch {
		case len(diffs) == 0 && known:
			t.Errorf("%s: listed as a known difference and agrees", c.Name)
		case len(diffs) == 0 && viaEcho:
			echo++
		case len(diffs) == 0:
			exact++
			byStatus[c.Status]++
		case known:
			listed++
		default:
			msg := fmt.Sprintf("%s %v\n   python %d %s\n   go     %d %s", c.Name, diffs, c.Status, clip(want), rec.Code, clip(got))
			if gotCalls != wantCalls {
				msg += fmt.Sprintf("\n   python calls %s\n   go calls     %s", clip(wantCalls), clip(gotCalls))
			}
			unexpected = append(unexpected, msg)
		}
	}
	for name := range queryDifferences {
		if !seen[name] {
			t.Errorf("known difference %q names no case", name)
		}
	}
	sort.Strings(unexpected)
	for i, u := range unexpected {
		if i == 40 {
			t.Errorf("... and %d more", len(unexpected)-i)
			break
		}
		t.Error(u)
	}
	// No key, query, prompt, answer or template value in any log line.
	for name, a := range apps {
		logs := a.logs.String()
		for _, secret := range []string{"sk-golden-not-a-real-key", "not-a-real-secret", "spike protein", "Context:",
			"ANS[", "hypothetical passage", "E. coli", "Question:"} {
			if strings.Contains(logs, secret) {
				t.Errorf("profile %s: the logs carry %q", name, secret)
			}
		}
	}
	t.Logf("query golden: %d cases; %d identical %v; %d identical but for the 422 input/ctx echo; %d listed differences; %d unexpected",
		len(g.Cases), exact, byStatus, echo, listed, len(unexpected))
}
