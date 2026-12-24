package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

const secret = "rk-main-test-secret-42"

// server answers /v1/collections, /v1/config and /v1/retrieve; order lists
// the chunk ids /v1/retrieve returns (distinct scores, so order is strict).
func server(t *testing.T, order ...string) *httptest.Server {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != secret {
			w.WriteHeader(401)
			return
		}
		var v any
		switch r.URL.Path {
		case "/v1/collections":
			v = wire.CollectionsResponse{Collections: []wire.CollectionInfo{{ID: "c1"}}, Default: "c1"}
		case "/v1/config":
			v = map[string]any{"tenant_max_concurrency": 0}
		default:
			resp := wire.RetrieveResponse{}
			for i, id := range order {
				resp.Sources = append(resp.Sources, wire.Source{ChunkID: id, DocID: "d", Content: id,
					Score: 1 - float64(i)/10})
			}
			v = resp
		}
		b, _ := wire.Marshal(v)
		_, _ = w.Write(b)
	}))
	t.Cleanup(s.Close)
	return s
}

func files(t *testing.T, keyMode os.FileMode) (dir, keys, queries string) {
	dir = t.TempDir()
	keys = filepath.Join(dir, "keys")
	if err := os.WriteFile(keys, []byte("admin="+secret+"\n"), keyMode); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(keys, keyMode)
	queries = filepath.Join(dir, "q.jsonl")
	q := `{"id":"q1","op":"retrieve","principal":"admin","body":{"query":"x","collection":"c1"}}` + "\n" +
		`{"id":"q2","op":"query","body":{"query":"y","llm":"m"}}` + "\n"
	if err := os.WriteFile(queries, []byte(q), 0o600); err != nil {
		t.Fatal(err)
	}
	return
}

func runMain(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := realMain(args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestRunExitCodes(t *testing.T) {
	dir, keys, queries := files(t, 0o600)
	same := server(t, "a", "b")
	results := filepath.Join(dir, "results.jsonl")
	summary := filepath.Join(dir, "summary.json")

	code, out, errs := runMain("run", "--python-url", same.URL, "--go-url", same.URL, "--key-file", keys,
		"--queries", queries, "--out", results, "--summary-json", summary)
	if code != exitOK || !strings.Contains(out, "result: PASS") {
		t.Fatalf("equal run: exit %d\n%s%s", code, out, errs)
	}

	other := server(t, "b", "a")
	code, out, errs = runMain("--python-url", same.URL, "--go-url", other.URL, "--key-file", keys,
		"--queries", queries, "--out", results, "--summary-json", summary)
	if code != exitFail || !strings.Contains(out, "mismatch 2") {
		t.Fatalf("mismatch run: exit %d\n%s%s", code, out, errs)
	}
	for _, p := range []string{results, summary} {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(b, []byte(secret)) || strings.Contains(out+errs, secret) {
			t.Fatalf("%s or output carries key material", p)
		}
	}
	b, _ := os.ReadFile(results)
	var rec map[string]any
	if err := json.Unmarshal(bytes.SplitN(b, []byte("\n"), 2)[0], &rec); err != nil ||
		rec["verdict"] != "mismatch" || rec["python_ids"] == nil {
		t.Fatalf("results record: %s", b)
	}
}

func TestRunRefusals(t *testing.T) {
	_, keys, queries := files(t, 0o600)
	s := server(t, "a")
	// A key on the command line is never accepted.
	if code, _, errs := runMain("--python-url", s.URL, "--go-url", s.URL, "--key-file", keys,
		"--queries", queries, secret); code != exitUsage || strings.Contains(errs, secret) {
		t.Fatalf("positional key: exit %d", code)
	}
	if code, _, _ := runMain("--key", secret); code != exitUsage {
		t.Fatalf("--key flag must not exist: exit %d", code)
	}
	_, loose, q2 := files(t, 0o644)
	if code, _, errs := runMain("--python-url", s.URL, "--go-url", s.URL, "--key-file", loose,
		"--queries", q2); code != exitUsage || !strings.Contains(errs, "0600") {
		t.Fatalf("0644 key file: exit %d %s", code, errs)
	}
	if code, _, _ := runMain("--python-url", s.URL); code != exitUsage {
		t.Fatalf("missing flags: exit %d", code)
	}
}

func TestGenerateCommand(t *testing.T) {
	dir := t.TempDir()
	texts := filepath.Join(dir, "texts")
	_ = os.WriteFile(texts, []byte("alpha\n\nbeta\n"), 0o600)
	code, out, errs := runMain("generate", "--texts", texts, "--collections", "c1,c2", "--multi", "c1,c2",
		"--principals", "admin", "--modes", "hybrid", "--top-k", "5", "--context-window", "0")
	if code != exitOK || !strings.Contains(errs, "generated 6 requests") || !strings.Contains(errs, "at least 200") {
		t.Fatalf("exit %d: %s", code, errs)
	}
	if n := strings.Count(out, "\n"); n != 6 {
		t.Fatalf("want 6 lines, got %d:\n%s", n, out)
	}
}
