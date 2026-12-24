package compare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

const testKey = "rk-e2e-secret-0123456789"

type scored struct {
	id    string
	score float64
}

func sources(rs ...scored) wire.RetrieveResponse {
	out := wire.RetrieveResponse{Sources: []wire.Source{}}
	for _, r := range rs {
		out.Sources = append(out.Sources, wire.Source{DocID: "doc-" + r.id, ChunkID: r.id,
			Content: "text " + r.id, Score: r.score, Metadata: map[string]any{"start_char": 0, "end_char": 9}})
	}
	return out
}

var (
	sA = scored{"a", .9}
	sB = scored{"b", .5}
	sC = scored{"c", .5}
	sD = scored{"d", .3}
)

// fakeAPI serves canned responses. retrieve decides the answer from the
// query text, the requested top_k and how often this text was asked before.
type fakeAPI struct {
	t           *testing.T
	collections []string
	config      map[string]any
	retrieve    func(query string, topK, call int) (int, any)
	mu          sync.Mutex
	calls       map[string]int
	badKey      bool
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-API-Key") != testKey {
		f.mu.Lock()
		f.badKey = true
		f.mu.Unlock()
		w.WriteHeader(401)
		return
	}
	write := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		b, _ := wire.Marshal(v)
		_, _ = w.Write(b)
	}
	switch r.URL.Path {
	case "/v1/collections":
		resp := wire.CollectionsResponse{Default: f.collections[0]}
		for _, c := range f.collections {
			resp.Collections = append(resp.Collections, wire.CollectionInfo{ID: c})
		}
		write(200, resp)
	case "/v1/config":
		write(200, f.config)
	case "/v1/chunks":
		ids := strings.Split(r.URL.Query().Get("ids"), ",")
		resp := wire.ChunksResponse{}
		for _, id := range ids {
			resp.Chunks = append(resp.Chunks, wire.ChunkOut{DocID: "doc-" + id, ChunkID: id, Content: "text " + id})
		}
		write(200, resp)
	case "/v1/retrieve":
		req, err := wire.DecodeRetrieveRequest(mustRead(r), wire.DecodeOptions{AllowUnknown: true})
		if err != nil {
			write(422, wire.Error{Detail: err.Error()})
			return
		}
		f.mu.Lock()
		call := f.calls[fmt.Sprint(req.Query, req.TopK)]
		f.calls[fmt.Sprint(req.Query, req.TopK)]++
		f.mu.Unlock()
		status, body := f.retrieve(req.Query, req.TopK, call)
		write(status, body)
	default:
		write(404, wire.Error{Detail: "Not Found"})
	}
}

func mustRead(r *http.Request) []byte {
	var b bytes.Buffer
	_, _ = b.ReadFrom(r.Body)
	return b.Bytes()
}

func pythonRetrieve(q string, topK, call int) (int, any) {
	switch q {
	case "cut":
		if topK > 3 {
			return 200, sources(sA, sB, sC, scored{"d", .5}, scored{"e", .3}, scored{"f", .2})
		}
		return 200, sources(sA, sB, sC)
	case "cut-wrong":
		return 200, sources(sA, sB, sC)
	case "unstable":
		if call%2 == 1 {
			return 200, sources(scored{"b", .9}, scored{"a", .8})
		}
		return 200, sources(scored{"a", .9}, scored{"b", .8})
	case "not-found":
		return 404, wire.Error{Detail: "Collection not found"}
	}
	return 200, sources(sA, sB, sC, sD)
}

func goRetrieve(q string, topK, call int) (int, any) {
	switch q {
	case "tie":
		return 200, sources(sA, sC, sB, sD)
	case "across":
		return 200, sources(sB, sA, sC, sD)
	case "missing":
		return 200, sources(sA, sB, sC)
	case "error":
		return 500, wire.Error{Detail: "Internal Server Error"}
	case "cut":
		if topK > 3 {
			return 200, sources(sA, scored{"d", .5}, sC, sB, scored{"e", .3}, scored{"f", .2})
		}
		return 200, sources(sA, sB, scored{"d", .5})
	case "cut-wrong":
		return 200, sources(sA, sB, scored{"z", .5})
	case "unstable":
		return 200, sources(scored{"a", .9}, scored{"b", .8})
	}
	return pythonRetrieve(q, topK, call)
}

func newPair(t *testing.T) (*fakeAPI, *fakeAPI, *httptest.Server, *httptest.Server) {
	py := &fakeAPI{t: t, collections: []string{"c1", "c2"}, retrieve: pythonRetrieve, calls: map[string]int{},
		config: map[string]any{"tenant_max_concurrency": 4}}
	gp := &fakeAPI{t: t, collections: []string{"c1", "c2"}, retrieve: goRetrieve, calls: map[string]int{},
		config: map[string]any{"tenant_max_concurrency": 0}}
	ps, gs := httptest.NewServer(py), httptest.NewServer(gp)
	t.Cleanup(ps.Close)
	t.Cleanup(gs.Close)
	return py, gp, ps, gs
}

func retrieveReq(id, text string, topK int) Request {
	b, _ := json.Marshal(map[string]any{"query": text, "top_k": topK, "collection": "c1"})
	return Request{ID: id, Op: OpRetrieve, Principal: "admin", Body: b}
}

func TestEndToEnd(t *testing.T) {
	py, gp, ps, gs := newPair(t)
	r, err := NewRunner(Config{PythonURL: ps.URL, GoURL: gs.URL + "/", AdminPrincipal: "admin",
		Keys: NewKeys(map[string]string{"admin": testKey}), Concurrency: 2, Repeat: 2,
		MaxUnstable: 0.5, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	reqs := []Request{
		retrieveReq("equal", "equal", 5),
		retrieveReq("tie", "tie", 5),
		retrieveReq("across", "across", 5),
		retrieveReq("missing", "missing", 5),
		retrieveReq("error", "error", 5),
		retrieveReq("cut", "cut", 3),
		retrieveReq("cut-wrong", "cut-wrong", 3),
		retrieveReq("unstable", "unstable", 5),
		retrieveReq("not-found", "not-found", 5),
		{ID: "chunks", Op: OpChunks, Principal: "admin", Body: json.RawMessage(`{"ids":"a,b","collection":"c2"}`)},
	}
	want := map[string]Verdict{
		"equal": VerdictEqual, "tie": VerdictTieReordered, "across": VerdictMismatch,
		"missing": VerdictMismatch, "error": VerdictError, "cut": VerdictTieAtCutoff,
		"cut-wrong": VerdictMismatch, "unstable": VerdictUnstable, "not-found": VerdictEqual,
		"chunks": VerdictEqual,
	}
	ctx := context.Background()
	pf, err := r.Preflight(ctx, Principals(reqs, r.cfg.Keys))
	if err != nil {
		t.Fatal(err)
	}
	recs := r.Run(ctx, reqs)
	for i, rec := range recs {
		if rec.ID != reqs[i].ID {
			t.Fatalf("records out of input order: %s at %d", rec.ID, i)
		}
		if rec.Verdict != want[rec.ID] {
			t.Errorf("%s: verdict %s (%s), want %s", rec.ID, rec.Verdict, rec.Detail, want[rec.ID])
		}
		if len(rec.PythonLatencyMS) != 2 || len(rec.GoStatus) != 2 {
			t.Errorf("%s: want two rounds recorded, got %+v", rec.ID, rec)
		}
	}
	byID := map[string]Record{}
	for _, rec := range recs {
		byID[rec.ID] = rec
	}
	if m := byID["across"]; m.FirstDiffRank == nil || *m.FirstDiffRank != 0 ||
		strings.Join(m.PythonIDs, ",") != "a,b,c,d" || strings.Join(m.GoIDs, ",") != "b,a,c,d" {
		t.Errorf("mismatch record must carry first rank and both id lists: %+v", m)
	}
	if m := byID["missing"]; m.FirstDiffRank == nil || *m.FirstDiffRank != 3 {
		t.Errorf("missing chunk first rank: %+v", m)
	}
	if c := byID["cut"]; c.ExtendedTopK != 13 {
		t.Errorf("cut must be re-requested at top_k 13 (3 + max(3, 10)): %+v", c)
	}
	if byID["equal"].KeyFingerprint != Fingerprint(testKey) {
		t.Errorf("fingerprint missing")
	}

	var out bytes.Buffer
	if err := WriteRecords(&out, recs); err != nil {
		t.Fatal(err)
	}
	sum := r.Summarize(reqs, recs, pf)
	sb, _ := json.Marshal(sum)
	text := FormatSummary(sum)
	for _, s := range []string{out.String(), string(sb), text} {
		if strings.Contains(s, testKey) {
			t.Fatal("key material in the report")
		}
	}
	if sum.Pass || sum.Counts[VerdictMismatch] != 3 || sum.Counts[VerdictError] != 1 ||
		sum.Counts[VerdictUnstable] != 1 || sum.GateEligible {
		t.Errorf("summary: %+v", sum)
	}
	if len(sum.CollectionsUncovered) != 0 {
		t.Errorf("c1 and c2 are both covered: %+v", sum.CollectionsUncovered)
	}
	if py.badKey || gp.badKey {
		t.Error("a server saw a request without the principal's key")
	}

	// The clean subset passes.
	clean := []Request{reqs[0], reqs[1], reqs[5], reqs[8], reqs[9]}
	recs = r.Run(ctx, clean)
	if s := r.Summarize(clean, recs, pf); !s.Pass {
		t.Errorf("clean subset must pass: %s", FormatSummary(s))
	}
}

// Python then Go on the first round, Go then Python on the repeat.
func TestCallOrderAlternates(t *testing.T) {
	var mu sync.Mutex
	var order []string
	rec := func(name string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			order = append(order, name)
			mu.Unlock()
			b, _ := wire.Marshal(sources(sA))
			_, _ = w.Write(b)
		})
	}
	ps, gs := httptest.NewServer(rec("py")), httptest.NewServer(rec("go"))
	defer ps.Close()
	defer gs.Close()
	r, _ := NewRunner(Config{PythonURL: ps.URL, GoURL: gs.URL, Keys: NewKeys(map[string]string{"admin": testKey}), Repeat: 3})
	if v := r.Evaluate(context.Background(), retrieveReq("x", "x", 5)).Verdict; v != VerdictEqual {
		t.Fatalf("verdict %s", v)
	}
	if got := strings.Join(order, ","); got != "py,go,go,py,py,go" {
		t.Fatalf("call order %s", got)
	}
}

func TestPreflightRefuses(t *testing.T) {
	cases := []struct {
		name  string
		setup func(py, gp *fakeAPI)
		want  string
	}{
		{"collection lists differ", func(py, gp *fakeAPI) { gp.collections = []string{"c1"} }, "collection lists differ"},
		{"go concurrency limit on", func(py, gp *fakeAPI) { gp.config["tenant_max_concurrency"] = 8 }, "TENANT_MAX_CONCURRENCY"},
		{"go partial legs on", func(py, gp *fakeAPI) { gp.config["query_partial_legs"] = true }, "QUERY_PARTIAL_LEGS"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			py, gp, ps, gs := newPair(t)
			c.setup(py, gp)
			r, _ := NewRunner(Config{PythonURL: ps.URL, GoURL: gs.URL, AdminPrincipal: "admin",
				Keys: NewKeys(map[string]string{"admin": testKey})})
			_, err := r.Preflight(context.Background(), []string{"admin"})
			if !errors.Is(err, ErrPrecondition) || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want refusal containing %q", err, c.want)
			}
		})
	}
	_, _, ps, gs := newPair(t)
	r, _ := NewRunner(Config{PythonURL: ps.URL, GoURL: gs.URL, AdminPrincipal: "root",
		Keys: NewKeys(map[string]string{"admin": testKey})})
	if _, err := r.Preflight(context.Background(), []string{"admin"}); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("missing admin principal must refuse, got %v", err)
	}
}

// A server slower than --timeout is an error, not a mismatch.
func TestTimeoutIsError(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
	}))
	defer slow.Close()
	fast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := wire.Marshal(sources(sA))
		_, _ = w.Write(b)
	}))
	defer fast.Close()
	r, _ := NewRunner(Config{PythonURL: fast.URL, GoURL: slow.URL, Keys: NewKeys(map[string]string{"admin": testKey}),
		Repeat: 1, Timeout: 50 * time.Millisecond})
	rec := r.Evaluate(context.Background(), retrieveReq("x", "x", 5))
	if rec.Verdict != VerdictError || strings.Contains(rec.Detail, testKey) {
		t.Fatalf("got %+v", rec)
	}
}
