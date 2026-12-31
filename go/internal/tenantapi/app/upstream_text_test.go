package app

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ragstack/ragstack/internal/settings"
)

// Upstream text never reaches a caller or a log: a model service (LLM,
// reranker sidecar, embedder) that answers with a marker, the request's
// Authorization header and its URL in the status line, the headers and the
// body yields responses and log lines carrying none of them, nor the
// service's host:port or path prefix. Caller-visible reasons are Go's own
// (generate/sanitize.go).

const (
	upMarker = "UPSTREAM-MARKER-7731"
	upKey    = "sk-upstream-fake-key"
)

// echoServer is a raw HTTP/1.1 server on 127.0.0.1 port 0 (a raw socket, so
// the status line's reason phrase can carry the echo). mode selects the
// answer: "status" a 502 whose reason phrase, headers and body echo the
// request; "garbage" a 200 whose body is the echo (not JSON); "empty" a 200
// chat answer without content whose finish_reason is the echo.
type echoServer struct {
	ln    net.Listener
	mode  atomic.Value
	calls atomic.Int32
	wg    sync.WaitGroup
}

func newEchoServer(t *testing.T) *echoServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &echoServer{ln: ln}
	s.mode.Store("status")
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s.wg.Add(1)
			go func() { defer s.wg.Done(); s.serve(c) }()
		}
	}()
	t.Cleanup(func() { ln.Close(); s.wg.Wait() })
	return s
}

func (s *echoServer) addr() string { return s.ln.Addr().String() }

func (s *echoServer) serve(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	for {
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, req.Body)
		req.Body.Close()
		s.calls.Add(1)
		echo := upMarker + " auth=" + req.Header.Get("Authorization") + " url=http://" + s.addr() + req.URL.String()
		jecho, _ := json.Marshal(echo)
		status, phrase, body := 502, echo, fmt.Sprintf(`{"error":{"type":%s,"message":%s},"detail":%s}`, jecho, jecho, jecho)
		switch s.mode.Load().(string) {
		case "garbage":
			status, phrase, body = 200, "OK", echo
		case "empty":
			status, phrase = 200, "OK"
			body = fmt.Sprintf(`{"choices":[{"message":{"content":""},"finish_reason":%s}]}`, jecho)
		}
		fmt.Fprintf(c, "HTTP/1.1 %d %s\r\nContent-Type: application/json\r\nX-Echo: %s\r\n"+
			"X-Model-Router-Request-Id: %s\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
			status, phrase, echo, echo, len(body), body)
		return
	}
}

// newUpstreamApp is newQueryApp's "llm" profile with every model service
// at srv (each under its own path prefix) and the real clients: the LLM
// client, the crossencoder sidecar client and, with realEmbed, the
// embedding client, all over the network to srv.
func newUpstreamApp(t *testing.T, g *qGolden, srv *echoServer, realEmbed bool) *readApp {
	t.Helper()
	prof := g.Profiles["llm"]
	dir := t.TempDir()
	for _, n := range []string{"registry.db", "acl.db"} {
		copyFile(t, filepath.Join("testdata", "query", n), filepath.Join(dir, n))
	}
	if err := os.WriteFile(filepath.Join(dir, "templates.json"), g.Templates, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "models.json"), prof.Models, 0o600); err != nil {
		t.Fatal(err)
	}
	keys, _ := json.Marshal(mapKeys(g.Tenants))
	tenants, _ := json.Marshal(g.Tenants)
	roles, _ := json.Marshal(g.Roles)
	base := "http://" + srv.addr()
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
	env["LLM_ENDPOINT"] = base + "/llm-pfx"
	env["OPENAI_API_KEY"] = upKey
	env["CROSSENCODER_SIDECAR_URL"] = base + "/rr-pfx"
	env["EMBEDDING_SIDECAR_URL"] = base + "/emb-pfx"
	st, probs := settings.Load(env)
	if len(probs) > 0 {
		t.Fatal(probs)
	}
	w := newWorld(&g.golden)
	logs := &syncBuf{}
	cfg := Config{Settings: st, Log: logs, Vector: fakeVectors{w}, Text: fakeTexts{w}}
	if !realEmbed {
		cfg.Embedders = w.embedders
	}
	a, err := Build(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return &readApp{App: a, w: w, g: &g.golden, logs: logs, st: st}
}

func TestUpstreamTextNeverReachesCallerOrLog(t *testing.T) {
	g := loadQueryGolden(t)
	srv := newEchoServer(t)
	forbidden := []string{upMarker, upKey, srv.addr(), "llm-pfx", "rr-pfx", "emb-pfx", "auth=", "url="}
	check := func(t *testing.T, where, text string) {
		t.Helper()
		for _, f := range forbidden {
			if strings.Contains(text, f) {
				t.Errorf("%s carries %q:\n%s", where, f, text)
			}
		}
	}
	type rq struct{ path, body string }
	const q = `"query":"spike protein receptor","collection":"pub","top_k":3`
	cases := map[string]rq{
		"query":             {"/v1/query", "{" + q + "}"},
		"query-template":    {"/v1/query", "{" + q + `,"template":"nested","template_vars":{"c":"1"}}`},
		"query-hyde":        {"/v1/query", "{" + q + `,"rewrite_strategies":["hyde"]}`},
		"query-multiquery":  {"/v1/query", "{" + q + `,"rewrite_strategies":["multiquery"]}`},
		"query-required":    {"/v1/query", "{" + q + `,"rerank_required":true}`},
		"retrieve-hyde":     {"/v1/retrieve", "{" + q + `,"rewrite_strategies":["hyde","multiquery"]}`},
		"retrieve-required": {"/v1/retrieve", "{" + q + `,"rerank_required":true}`},
	}
	for _, mode := range []string{"status", "garbage", "empty"} {
		srv.mode.Store(mode)
		a := newUpstreamApp(t, g, srv, false)
		before := len(a.logs.String())
		for name, c := range cases {
			n0 := srv.calls.Load()
			rec := a.do("POST", c.path, "alice", "application/json", strings.NewReader(c.body))
			if srv.calls.Load() == n0 {
				t.Errorf("%s/%s: no upstream call", mode, name)
			}
			if rec.Code != 200 && rec.Code != 503 {
				t.Errorf("%s/%s: %d %s", mode, name, rec.Code, rec.Body.String())
			}
			check(t, mode+"/"+name+" response", rec.Body.String())
		}
		check(t, mode+" logs", a.logs.String()[before:])
	}

	// The status mode's reasons are Go's own text.
	srv.mode.Store("status")
	a := newUpstreamApp(t, g, srv, false)
	rec := a.do("POST", "/v1/query", "alice", "application/json", strings.NewReader(cases["query-hyde"].body))
	var out struct {
		Degraded []struct{ Component, Reason string } `json:"degraded"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"generation": "HTTPStatusError: Server error '502 Bad Gateway'",
		"rewrite":    "hyde: HTTPStatusError: Server error '502 Bad Gateway'",
		"rerank":     "HTTPStatusError: Server error '502 Bad Gateway'",
	}
	if len(out.Degraded) != len(want) {
		t.Fatalf("degraded %+v", out.Degraded)
	}
	for _, d := range out.Degraded {
		if want[d.Component] != d.Reason {
			t.Errorf("%s: reason %q, want %q", d.Component, d.Reason, want[d.Component])
		}
	}

	// The embedder: a failed query embedding fails the read (500) with a
	// generic body; the log names the failure class only.
	for _, mode := range []string{"status", "garbage"} {
		srv.mode.Store(mode)
		a := newUpstreamApp(t, g, srv, true)
		before := len(a.logs.String())
		for _, path := range []string{"/v1/query", "/v1/retrieve"} {
			for _, rm := range []string{"vector", "hybrid"} {
				n0 := srv.calls.Load()
				rec := a.do("POST", path, "alice", "application/json",
					strings.NewReader("{"+q+`,"retrieval_mode":"`+rm+`"}`))
				if srv.calls.Load() == n0 || rec.Code == 200 {
					t.Errorf("embed %s %s %s: %d, calls %d", mode, path, rm, rec.Code, srv.calls.Load()-n0)
				}
				check(t, "embed "+mode+" "+path+" response", rec.Body.String())
			}
		}
		check(t, "embed "+mode+" logs", a.logs.String()[before:])
	}
}
