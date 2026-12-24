package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/registry"
)

// testKey stands in for <KEY> in the goldens (the generator never commits
// the value it used).
const testKey = "sk-go-test-key-0000-DO-NOT-LOG"

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func pythonCmd() string {
	if p := os.Getenv("RAGSTACK_PYTHON"); p != "" {
		return p
	}
	const shared = "/rag/envs/ragstack/bin/python"
	if _, err := os.Stat(shared); err == nil {
		return shared
	}
	if p, err := exec.LookPath("python3"); err == nil {
		return p
	}
	return ""
}

var (
	freshOnce sync.Once
	freshPath string
	freshErr  string
)

// goldenSets returns the committed golden file and, when Python is
// available, one the generator writes now from the CURRENT Python code.
func goldenSets(t *testing.T) map[string]string {
	t.Helper()
	sets := map[string]string{"committed": "testdata/golden.json"}
	freshOnce.Do(func() {
		py := pythonCmd()
		if py == "" {
			freshErr = "no python"
			return
		}
		root, _ := filepath.Abs("../../../..")
		dir, err := os.MkdirTemp("", "embed-golden-")
		if err != nil {
			freshErr = err.Error()
			return
		}
		out := filepath.Join(dir, "golden.json")
		cmd := exec.Command(py, "testdata/gen_golden.py", "embed", out)
		cmd.Env = append(os.Environ(), "PYTHONPATH="+filepath.Join(root, "python"))
		if b, err := cmd.CombinedOutput(); err != nil {
			freshErr = err.Error() + "\n" + string(b)
			return
		}
		freshPath = out
	})
	if freshPath != "" {
		sets["fresh"] = freshPath
	} else {
		t.Logf("NOTE: fresh goldens not generated (%s); testing the committed set only", firstLine(freshErr))
	}
	return sets
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func loadJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

// expand replaces {base} and <KEY> in every string of v.
func expand(v any, base string) any {
	switch t := v.(type) {
	case string:
		return strings.ReplaceAll(strings.ReplaceAll(t, "{base}", base), "<KEY>", testKey)
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = expand(e, base)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			out[k] = expand(e, base)
		}
		return out
	}
	return v
}

func loadSettings(t *testing.T, env map[string]any, base string) *settings.Settings {
	t.Helper()
	m := map[string]string{}
	for k, v := range env {
		m[k] = expand(v, base).(string)
	}
	// The goldens are Python's verdicts: replay them under Python's port
	// rule (the recording server listens on a random port of 127.0.0.1,
	// which Python's default portless allowlist entries permit).
	if _, ok := m["MODEL_URL_ALLOWLIST_PORTLESS_ANY"]; !ok {
		m["MODEL_URL_ALLOWLIST_PORTLESS_ANY"] = "true"
	}
	st, probs := settings.Load(m)
	if len(probs) > 0 {
		t.Fatalf("settings.Load: %v", probs)
	}
	return st
}

// loadEntry reads one spec through the Go registry reader (json backend,
// inline COLLECTIONS_JSON), so the Entry is what the real reader yields.
func loadEntry(t *testing.T, spec map[string]any, base string) *registry.Entry {
	t.Helper()
	b, err := json.Marshal([]any{expand(spec, base)})
	if err != nil {
		t.Fatal(err)
	}
	s, err := registry.Open(context.Background(), registry.Config{Backend: "json", CollectionsJSON: string(b), Logger: quietLog()})
	if err != nil {
		t.Fatalf("registry.Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	snap, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	e, ok := snap.Get(spec["id"].(string))
	if !ok {
		t.Fatalf("spec %v not loaded", spec["id"])
	}
	return e
}

// recorded is one request the stub server saw.
type recorded struct {
	Method  string
	Path    string
	Headers map[string]string
	Body    string
}

type canned struct {
	Status  int
	Headers map[string]string
	Body    []byte
}

// recorder is an httptest server that answers canned responses in order
// and records every request.
type recorder struct {
	srv  *httptest.Server
	mu   sync.Mutex
	reqs []recorded
	resp []canned
}

var keptHeaders = []string{"Content-Type", "Authorization", "X-Model-Router-Fallback"}

func newRecorder(t *testing.T) *recorder {
	r := &recorder{}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		h := map[string]string{}
		for _, k := range keptHeaders {
			if v := req.Header.Get(k); v != "" {
				h[strings.ToLower(k)] = strings.ReplaceAll(v, testKey, "<KEY>")
			}
		}
		r.mu.Lock()
		r.reqs = append(r.reqs, recorded{req.Method, req.URL.RequestURI(), h, string(body)})
		c := canned{Status: 599, Body: []byte(`{"error":"no canned response"}`)}
		if len(r.resp) > 0 {
			c, r.resp = r.resp[0], r.resp[1:]
		}
		r.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		for k, v := range c.Headers {
			w.Header().Set(k, v)
		}
		w.WriteHeader(c.Status)
		w.Write(c.Body)
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *recorder) reset(resp []canned) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reqs, r.resp = nil, resp
}

func (r *recorder) requests() []recorded {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recorded(nil), r.reqs...)
}

// cannedFrom converts the golden's [{status, headers, body}].
func cannedFrom(t *testing.T, v any) []canned {
	t.Helper()
	var out []canned
	for _, x := range v.([]any) {
		m := x.(map[string]any)
		st, _ := m["status"].(json.Number).Int64()
		hd := map[string]string{}
		if h, ok := m["headers"].(map[string]any); ok {
			for k, v := range h {
				hd[k] = v.(string)
			}
		}
		var body []byte
		if s, ok := m["body"].(string); ok {
			body = []byte(s)
		} else {
			body, _ = json.Marshal(m["body"])
		}
		out = append(out, canned{int(st), hd, body})
	}
	return out
}

// canonicalJSON re-encodes JSON with sorted keys (for key-order-only cases).
func canonicalJSON(t *testing.T, s string) string {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("not JSON: %q", s)
	}
	b, err := appendPyValue(nil, v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
