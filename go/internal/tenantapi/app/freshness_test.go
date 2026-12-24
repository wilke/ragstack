package app

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ragstack/ragstack/internal/tenantapi/embed"
	"github.com/ragstack/ragstack/internal/tenantapi/retrieval"
)

// The tests in this file run the Go API beside a PYTHON process that writes
// the registry, the ACL store and the job store with the Python API's own
// store classes (testdata/gen_freshness.py), on files under t.TempDir(). They
// check what a client of a split deployment (reads from Go, writes from
// Python) relies on: a write that returned is seen by the next read.

type freshPy struct {
	t     testing.TB
	stdin io.WriteCloser
	out   *bufio.Scanner
}

// startFreshPy starts the Python writer on the given store files, or skips
// the test LOUDLY when Python or the ragstack package is unavailable.
func startFreshPy(t testing.TB, registry, acl, jobs string) *freshPy {
	t.Helper()
	py := os.Getenv("RAGSTACK_PYTHON")
	if py == "" {
		const shared = "/rag/envs/ragstack/bin/python"
		if _, err := os.Stat(shared); err == nil {
			py = shared
		} else if p, err := exec.LookPath("python3"); err == nil {
			py = p
		}
	}
	root, err := filepath.Abs("../../../..")
	if err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(), "PYTHONPATH="+filepath.Join(root, "python"))
	if py != "" {
		probe := exec.Command(py, "-c", "import ragstack.collection_store, ragstack.group_store, ragstack.jobstore")
		probe.Env = env
		if out, err := probe.CombinedOutput(); err != nil {
			t.Logf("python probe failed: %v\n%s", err, out)
			py = ""
		}
	}
	if py == "" {
		t.Skip("SKIPPED — NO PYTHON: this test drives the PYTHON stores " +
			"(testdata/gen_freshness.py). Set RAGSTACK_PYTHON to an interpreter with " +
			"ragstack's dependencies to run it.")
	}
	gen, _ := filepath.Abs("testdata/gen_freshness.py")
	args := []string{gen, "--registry", registry, "--acl", acl}
	if jobs != "" {
		args = append(args, "--jobs", jobs)
	}
	cmd := exec.Command(py, args...)
	cmd.Env = env
	cmd.Dir = root
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	s := &freshPy{t: t, stdin: stdin, out: bufio.NewScanner(stdout)}
	s.out.Buffer(make([]byte, 1<<20), 16<<20)
	t.Cleanup(func() {
		stdin.Close()
		cmd.Process.Kill()
		cmd.Wait()
	})
	if !s.out.Scan() || s.out.Text() != "ready" {
		t.Fatalf("python writer did not start: %q", s.out.Text())
	}
	return s
}

// do runs one op and returns its result; it returns after Python committed.
func (s *freshPy) do(op string, kv ...any) string {
	s.t.Helper()
	m := map[string]any{"op": op}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i].(string)] = kv[i+1]
	}
	line, _ := json.Marshal(m)
	if _, err := s.stdin.Write(append(line, '\n')); err != nil {
		s.t.Fatalf("python %s: %v", op, err)
	}
	if !s.out.Scan() {
		s.t.Fatalf("python %s: writer ended: %v", op, s.out.Err())
	}
	var res struct {
		OK     bool   `json:"ok"`
		Error  string `json:"error"`
		Result any    `json:"result"`
	}
	if err := json.Unmarshal(s.out.Bytes(), &res); err != nil {
		s.t.Fatalf("python %s: %v: %s", op, err, s.out.Text())
	}
	if !res.OK {
		s.t.Fatalf("python %s: %s", op, res.Error)
	}
	str, _ := res.Result.(string)
	return str
}

// listedIDs is GET /v1/collections for who: the status and the ids listed.
func listedIDs(t testing.TB, rec *httptest.ResponseRecorder) (map[string]map[string]any, []string) {
	t.Helper()
	var body struct {
		Collections []map[string]any `json:"collections"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("listing is not JSON: %s", rec.Body)
	}
	byID := map[string]map[string]any{}
	var order []string
	for _, c := range body.Collections {
		id, _ := c["id"].(string)
		byID[id] = c
		order = append(order, id)
	}
	return byID, order
}

// TestListingReadYourWrites is defect D1: GET /v1/collections shows a
// collection the Python API created a moment ago and no longer shows one it
// purged, on the very next request, for the owner and for an administrator.
// It also covers the ACL store (a grant and a revoke are seen by the next
// listing) and the job store (a job is seen by the next status request).
func TestListingReadYourWrites(t *testing.T) {
	a := newListApp(t, nil)
	py := startFreshPy(t, filepath.Join(a.dir, "registry.db"), filepath.Join(a.dir, "acl.db"),
		filepath.Join(a.dir, "jobs.db"))
	has := func(who, id string) bool {
		t.Helper()
		rec := a.get("/v1/collections", who)
		if rec.Code != 200 {
			t.Fatalf("listing as %s: %d %s", who, rec.Code, rec.Body)
		}
		byID, _ := listedIDs(t, rec)
		_, ok := byID[id]
		return ok
	}
	const n = 150
	var notListed, stillListed int
	prev := ""
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("fresh%03d", i)
		py.do("create", "id", id, "owner", "bob")
		who := []string{"bob", "admin"}[i%2]
		if !has(who, id) {
			notListed++
		}
		if prev != "" {
			py.do("delete", "id", prev)
			if has(who, prev) {
				stillListed++
			}
		}
		prev = id
	}
	t.Logf("%d creates: %d not in the next listing; %d purges: %d still in the next listing",
		n, notListed, n-1, stillListed)
	if notListed+stillListed != 0 {
		t.Error("GET /v1/collections is not read-your-writes")
	}

	// The ACL store: a grant and its revocation, each seen by the next request.
	if has("dave", prev) {
		t.Fatal("dave sees bob's collection before any grant")
	}
	for i := 0; i < 20; i++ {
		share := py.do("grant", "id", prev, "subject", "dave", "perm", "read", "by", "bob")
		if !has("dave", prev) {
			t.Fatalf("round %d: a grant Python wrote is not in dave's next listing", i)
		}
		py.do("revoke", "share", share, "by", "bob")
		if has("dave", prev) {
			t.Fatalf("round %d: a revoked grant still shows the collection to dave", i)
		}
	}

	// The job store: a job Python just created is not "unknown".
	for i := 0; i < 20; i++ {
		job := py.do("job", "source", "/ingest/dave/x.txt", "tenant", "dave", "collection", prev)
		rec := a.get("/v1/ingest/"+job, "dave")
		var st struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil || rec.Code != 200 || st.Status == "unknown" || st.Status == "" {
			t.Fatalf("round %d: a job Python just created: %d %s", i, rec.Code, rec.Body)
		}
	}
}

// TestReadsFollowTheRegistry is defect D2 and the derived caches: retrieve
// on a collection created a moment ago works although the same id was asked
// for (and answered 404) just before; a purge, a lifecycle change and its
// reversal take effect on the next request; a purged id created again with
// other stores and other embedding settings is served with new clients.
func TestReadsFollowTheRegistry(t *testing.T) {
	var mu sync.Mutex
	var built []embed.Policy
	a := newReadApp(t, nil, func(c *Config) {
		inner := c.Embedders
		c.Embedders = func(p embed.Policy) (retrieval.QueryEmbedder, error) {
			mu.Lock()
			built = append(built, p)
			mu.Unlock()
			return inner(p)
		}
	})
	py := startFreshPy(t, a.st.CollectionStorePath, a.st.UserStorePath, "")
	get := func(id string) *httptest.ResponseRecorder {
		return a.retrieve("alice", M{"query": q1, "collection": id})
	}

	// D2: unknown-id lookups right before the create must not cost the
	// created collection a 404.
	const n = 150
	var false404, ghosts int
	prev := ""
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("fresh%03d", i)
		if rec := get(id); rec.Code != 404 {
			t.Fatalf("%s before it exists: %d %s", id, rec.Code, rec.Body)
		}
		get("no-such-collection") // another caller's miss, in the same instant
		py.do("create", "id", id, "owner", "alice")
		if rec := get(id); rec.Code != 200 {
			false404++
			if false404 == 1 {
				t.Logf("first failure: %d %s", rec.Code, rec.Body)
			}
		}
		if prev != "" {
			py.do("delete", "id", prev)
			if rec := get(prev); rec.Code != 404 {
				ghosts++
			}
		}
		prev = id
	}
	t.Logf("%d creates: %d not served by the next retrieve; %d purges: %d still served",
		n, false404, n-1, ghosts)
	if false404+ghosts != 0 {
		t.Error("retrieve does not follow the registry")
	}

	// The lifecycle gate: no 5 s of stale state in either direction.
	id := prev
	for i := 0; i < 10; i++ {
		py.do("set_state", "id", id, "state", "dormant")
		if rec := get(id); rec.Code != 503 || rec.Header().Get("Retry-After") == "" ||
			!strings.Contains(detail(t, rec), "is dormant") {
			t.Fatalf("round %d: a collection Python just marked dormant: %d %s", i, rec.Code, rec.Body)
		}
		py.do("set_state", "id", id, "state", "restoring")
		if rec := get(id); rec.Code != 503 || !strings.Contains(detail(t, rec), "is restoring") {
			t.Fatalf("round %d: restoring: %d %s", i, rec.Code, rec.Body)
		}
		py.do("set_state", "id", id, "state", "active")
		if rec := get(id); rec.Code != 200 {
			t.Fatalf("round %d: a collection Python just restored: %d %s", i, rec.Code, rec.Body)
		}
		py.do("set_state", "id", id, "state", "lost")
		if rec := get(id); rec.Code != 409 {
			t.Fatalf("round %d: lost: %d %s", i, rec.Code, rec.Body)
		}
		py.do("set_state", "id", id, "state", "active")
		if rec := get(id); rec.Code != 200 {
			t.Fatalf("round %d: active again: %d %s", i, rec.Code, rec.Body)
		}
	}

	// The client cache. Same id, purged and created again with other stores
	// and another embedding model: new handles, new embedder.
	lastBuilt := func() (embed.Policy, int) {
		mu.Lock()
		defer mu.Unlock()
		return built[len(built)-1], len(built)
	}
	handlesOf := func(id string) []string {
		a.w.mu.Lock()
		defer a.w.mu.Unlock()
		var out []string
		for _, h := range a.w.handles {
			if strings.Contains(h, " "+id+" ") {
				out = append(out, h)
			}
		}
		a.w.handles = nil
		return out
	}
	py.do("create", "id", "reborn", "owner", "alice", "collection", "phys_one", "model", "model-one")
	handlesOf("reborn")
	if rec := get("reborn"); rec.Code != 200 {
		t.Fatalf("reborn, first life: %d %s", rec.Code, rec.Body)
	}
	p1, n1 := lastBuilt()
	if h := handlesOf("reborn"); p1.Model != "model-one" || !hasHandle(h, "vector reborn phys_one") || !hasHandle(h, "text reborn phys_one") {
		t.Fatalf("first life: embedder %q, handles %v", p1.Model, h)
	}
	if rec := get("reborn"); rec.Code != 200 {
		t.Fatal(rec.Code)
	}
	if _, n := lastBuilt(); n != n1 {
		t.Error("an unchanged row built its embedder again")
	}
	// A column that is not part of the embedder's input keeps the embedder.
	py.do("set_state", "id", "reborn", "state", "archiving")
	if rec := get("reborn"); rec.Code != 200 {
		t.Fatal(rec.Code)
	}
	if _, n := lastBuilt(); n != n1 {
		t.Error("a lifecycle change rebuilt the embedder")
	}
	handlesOf("reborn")
	py.do("delete", "id", "reborn")
	py.do("create", "id", "reborn", "owner", "alice", "collection", "phys_two", "model", "model-two",
		"keep_acl", true) // the owner row of the first life is still there
	if rec := get("reborn"); rec.Code != 200 {
		t.Fatalf("reborn, second life: %d %s", rec.Code, rec.Body)
	}
	p2, n2 := lastBuilt()
	if h := handlesOf("reborn"); n2 != n1+1 || p2.Model != "model-two" ||
		!hasHandle(h, "vector reborn phys_two") || !hasHandle(h, "text reborn phys_two") || hasHandle(h, "vector reborn phys_one") {
		t.Errorf("second life: %d embedders built (was %d), model %q, handles %v", n2, n1, p2.Model, h)
	}
	// The row changes in place (same id, another model): a new embedder.
	py.do("put", "id", "reborn", "owner", "alice", "collection", "phys_two", "model", "model-three")
	if rec := get("reborn"); rec.Code != 200 {
		t.Fatalf("reborn, changed row: %d %s", rec.Code, rec.Body)
	}
	if p3, n3 := lastBuilt(); n3 != n2+1 || p3.Model != "model-three" {
		t.Errorf("a changed row kept its embedder: %d built, model %q", n3, p3.Model)
	}
	// Purged ids do not stay in the cache.
	before := a.read.stores.cached()
	py.do("delete", "id", "reborn")
	py.do("delete", "id", id)
	if rec := get("pub"); rec.Code != 200 {
		t.Fatal(rec.Code)
	}
	if after := a.read.stores.cached(); after > before-2 {
		t.Errorf("embedders kept for purged ids: %d before, %d after", before, after)
	}
}

func hasHandle(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// TestOneUnservableEntryAffectsOnlyItself is defect D3. Ten collections are
// created while the server runs; one of them names an embedding endpoint
// MODEL_URL_ALLOWLIST refuses. Three callers: its owner, a stranger who
// owns others, and an administrator.
//
//	listing   200 for all three. The owner and the administrator see the
//	          entry, described from its row as the Python API describes it
//	          (the listing reaches no embedder), with its counts; the
//	          stranger does not see it; everyone sees exactly their other
//	          entries.
//	reads     the unservable entry answers 503 to the two who may read it
//	          and 404 to the stranger (as for any collection he cannot read);
//	          the other entries are served.
//	startup   a server started with the row present starts, and logs it.
func TestOneUnservableEntryAffectsOnlyItself(t *testing.T) {
	const badEndpoint = "http://198.51.100.7:9999/v1"
	const configDetail = "collection configuration unavailable; refusing to serve (fail closed)"
	create := func(py *freshPy, ownerOf func(i int) string) {
		for i := 0; i < 9; i++ {
			py.do("create", "id", fmt.Sprintf("ok%d", i), "owner", ownerOf(i))
		}
		py.do("create", "id", "bad", "owner", "bob", "api", "openai", "model", "bad-model",
			"endpoints", []string{badEndpoint}, "label", "The bad one")
	}

	t.Run("listing", func(t *testing.T) {
		a := newListApp(t, nil)
		baseline := map[string][]string{}
		for _, who := range []string{"bob", "dave", "admin"} {
			_, baseline[who] = listedIDs(t, a.get("/v1/collections", who))
		}
		py := startFreshPy(t, filepath.Join(a.dir, "registry.db"), filepath.Join(a.dir, "acl.db"), "")
		// ok0..ok4 belong to bob, ok5..ok8 to dave.
		create(py, func(i int) string {
			if i < 5 {
				return "bob"
			}
			return "dave"
		})
		want := map[string][]string{
			"bob":   {"ok0", "ok1", "ok2", "ok3", "ok4", "bad"},
			"dave":  {"ok5", "ok6", "ok7", "ok8"},
			"admin": {"ok0", "ok1", "ok2", "ok3", "ok4", "ok5", "ok6", "ok7", "ok8", "bad"},
		}
		for _, who := range []string{"bob", "dave", "admin"} {
			rec := a.get("/v1/collections", who)
			if rec.Code != 200 {
				t.Errorf("%s: the listing answers %d %s", who, rec.Code, rec.Body)
				continue
			}
			byID, order := listedIDs(t, rec)
			if got, exp := strings.Join(order, ","), strings.Join(append(append([]string{}, baseline[who]...), want[who]...), ","); got != exp {
				t.Errorf("%s lists\n  %s\nwant\n  %s", who, got, exp)
			}
			bad, listed := byID["bad"]
			if who == "dave" {
				if listed {
					t.Error("the stranger sees the unservable entry")
				}
				continue
			}
			if !listed {
				continue
			}
			// As the Python API lists it: the row's fields, and its counts.
			if bad["label"] != "The bad one" || bad["model"] != "bad-model" || bad["state"] != "active" ||
				bad["count"] == nil || bad["text_count"] == nil {
				t.Errorf("%s: the unservable entry is listed as %v", who, bad)
			}
			if strings.Contains(rec.Body.String(), "198.51.100.7") {
				t.Errorf("%s: the listing carries the endpoint", who)
			}
			if ok0 := byID["ok0"]; ok0 == nil || ok0["count"] == nil || ok0["model"] != "fresh-model" {
				t.Errorf("%s: a healthy entry beside it is listed as %v", who, ok0)
			}
		}
	})

	t.Run("reads", func(t *testing.T) {
		a := newReadApp(t, nil, nil)
		py := startFreshPy(t, a.st.CollectionStorePath, a.st.UserStorePath, "")
		// ok0..ok4 belong to bob, ok5..ok8 to carol (the stranger here).
		create(py, func(i int) string {
			if i < 5 {
				return "bob"
			}
			return "carol"
		})
		for _, c := range []struct {
			who, id string
			status  int
			detail  string
		}{
			{"bob", "bad", 503, configDetail},
			{"admin", "bad", 503, configDetail},
			{"carol", "bad", 404, "unknown collection 'bad'; see GET /v1/collections"},
			{"bob", "ok0", 200, ""},
			{"bob", "ok4", 200, ""},
			{"carol", "ok5", 200, ""},
			{"carol", "ok0", 404, "unknown collection 'ok0'; see GET /v1/collections"},
			{"admin", "ok8", 200, ""},
			{"bob", "solo", 200, ""},
		} {
			rec := a.retrieve(c.who, M{"query": q1, "collection": c.id})
			if rec.Code != c.status || (c.detail != "" && detail(t, rec) != c.detail) {
				t.Errorf("%s reads %s: %d %s, want %d %s", c.who, c.id, rec.Code, rec.Body, c.status, c.detail)
			}
			if strings.Contains(rec.Body.String(), "198.51.100.7") {
				t.Errorf("%s reads %s: the response carries the endpoint", c.who, c.id)
			}
		}
		// One request over a healthy and the unservable collection is a read
		// of the unservable one.
		if rec := a.retrieve("bob", M{"query": q1, "collections": []string{"ok0", "bad"}}); rec.Code != 503 {
			t.Errorf("ok0 + bad: %d %s", rec.Code, rec.Body)
		}
		if rec := a.retrieve("bob", M{"query": q1}); rec.Code != 200 {
			t.Errorf("the default collection: %d %s", rec.Code, rec.Body)
		}
	})

	t.Run("startup", func(t *testing.T) {
		// The row is already there when the server starts: it starts, logs
		// the row, and serves the listing.
		a, err := newListAppPrep(t, nil, func(dir string) {
			py := startFreshPy(t, filepath.Join(dir, "registry.db"), filepath.Join(dir, "acl.db"), "")
			create(py, func(int) string { return "bob" })
		})
		if err != nil {
			t.Fatalf("a server with one unservable row refused to start: %v", err)
		}
		if logs := a.logs.String(); !strings.Contains(logs, "cannot be served by this process") ||
			!strings.Contains(logs, "bad") {
			t.Errorf("startup did not log the unservable row:\n%s", a.logs.String())
		}
		rec := a.get("/v1/collections", "bob")
		byID, _ := listedIDs(t, rec)
		if rec.Code != 200 || byID["bad"] == nil || byID["ok3"] == nil {
			t.Errorf("listing after such a start: %d %s", rec.Code, rec.Body)
		}
	})
}
