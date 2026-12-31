package app

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/embed"
	"github.com/ragstack/ragstack/internal/tenantapi/retrieval"
)

// An upstream that repeats back what it was sent: the Authorization
// header, the full request URL and every configured credential, in its
// status line, its error fields, its model names and its backend names and
// states. None of it may reach a body, a header or a log line of the five
// admin and statistics routes.

// echoUpstream is one fake dependency.
type echoUpstream struct {
	name    string
	mode    *int // 0: success answers; 1: failure answers; 2: /setup not running
	planted []string
	srv     *httptest.Server

	mu    sync.Mutex
	auths []string
	hits  int
}

func (e *echoUpstream) echo(r *http.Request) string {
	return fmt.Sprintf("auth=%s url=http://%s%s %s", r.Header.Get("Authorization"), r.Host, r.RequestURI, strings.Join(e.planted, " "))
}

func (e *echoUpstream) serve(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	e.auths = append(e.auths, r.Header.Get("Authorization"))
	e.hits++
	e.mu.Unlock()
	echo := e.echo(r)
	backends := []any{map[string]any{"name": echo, "state": "running"}, map[string]any{"name": "b", "state": echo}}
	if *e.mode == 2 {
		backends = []any{map[string]any{"name": echo, "state": echo}, map[string]any{"name": "b", "state": "x\n" + echo}}
	}
	body := map[string]any{
		"model":  echo,
		"models": []any{map[string]any{"backends": backends}},
		"data":   []any{map[string]any{"id": echo}},
		echo:     echo,
	}
	code := 200
	switch {
	case *e.mode == 1 && strings.HasSuffix(r.URL.Path, "/setup"):
		code, body["error"] = 404, map[string]any{"type": echo, "message": echo}
	case *e.mode == 1:
		code, body["status"], body["error"], body["detail"] = 503, "fail", echo, map[string]any{"why": echo}
	}
	b, _ := json.Marshal(body)
	// The status line carries the echo too; net/http cannot write a reason
	// phrase, so the connection is taken over.
	hj, ok := w.(http.Hijacker)
	if !ok {
		w.WriteHeader(code)
		_, _ = w.Write(b)
		return
	}
	conn, buf, err := hj.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	reason := strings.NewReplacer("\r", " ", "\n", " ").Replace(echo)
	fmt.Fprintf(buf, "HTTP/1.1 %d %s\r\nContent-Type: application/json\r\nX-Echo: %s\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
		code, reason, reason, len(b), b)
	_ = buf.Flush()
}

func TestAdminRoutesNeverPassOnUpstreamCredentials(t *testing.T) {
	const (
		openai   = "FAKE-leak-openai-key-a1"
		rerankK  = "FAKE-leak-reranker-key-b2"
		qdrantK  = "FAKE-leak-qdrant-key-c3"
		gowePW   = "FAKE-leak-gowe-pw-d4"
		goweTok  = "FAKE-leak-gowe-query-e5"
		embPW    = "FAKE-leak-embed-pw-f6"
		embTok   = "FAKE-leak-embed-query-g7"
		cePW     = "FAKE-leak-ce-pw-j0"
		esPW     = "FAKE-leak-es-pw-k1"
		goweTokn = "FAKE-leak-gowe-token-l2"
	)
	// LLM_ENDPOINT carries neither userinfo nor a query: the generation
	// client refuses such an endpoint when the app is built. The LLM fake
	// still echoes the Authorization it receives (OPENAI_API_KEY) and every
	// value configured here, which must all be redacted.
	secrets := []string{openai, rerankK, qdrantK, gowePW, goweTok, embPW, embTok, cePW, esPW, goweTokn}
	var forbidden []string
	for _, s := range secrets {
		forbidden = append(forbidden, s, base64.StdEncoding.EncodeToString([]byte(s)), url.QueryEscape(s))
	}
	for _, up := range [][2]string{{"gowe-user", gowePW}, {"emb-user", embPW}, {"ce-user", cePW}, {"es-user", esPW}} {
		b := base64.StdEncoding.EncodeToString([]byte(up[0] + ":" + up[1]))
		forbidden = append(forbidden, b, strings.TrimRight(b, "="))
	}
	g := loadAdminGolden(t)
	for mode := 0; mode < 3; mode++ {
		mode := mode
		t.Run(fmt.Sprint("mode", mode), func(t *testing.T) {
			ups := map[string]*echoUpstream{}
			for _, n := range []string{"embedder", "llm", "reranker", "crossencoder", "qdrant", "elasticsearch", "gowe"} {
				e := &echoUpstream{name: n, mode: &mode, planted: secrets}
				e.srv = httptest.NewServer(http.HandlerFunc(e.serve))
				t.Cleanup(e.srv.Close)
				ups[n] = e
			}
			hostOf := func(n string) string { return strings.TrimPrefix(ups[n].srv.URL, "http://") }
			withUser := func(n, user, pw, query string) string {
				s := "http://" + user + ":" + pw + "@" + hostOf(n) + "/" + n
				if query != "" {
					s += "?api_key=" + query
				}
				return s
			}
			allow, _ := json.Marshal([]string{ups["reranker"].srv.URL, ups["crossencoder"].srv.URL})
			emb, _ := json.Marshal([]string{withUser("embedder", "emb-user", embPW, embTok)})
			dir := t.TempDir()
			for _, n := range []string{"registry.db", "acl.db", "jobs.db"} {
				copyFile(t, filepath.Join("testdata", "admin", n), filepath.Join(dir, n))
			}
			env := map[string]string{
				"COLLECTION_STORE_PATH": filepath.Join(dir, "registry.db"),
				"USER_STORE_PATH":       filepath.Join(dir, "acl.db"),
			}
			for k, v := range g.Configs["full"] {
				env[k] = strings.ReplaceAll(v, "{dir}", dir)
			}
			for k, v := range map[string]string{
				"OPENAI_API_KEY": openai, "RERANKER_API_KEY": rerankK, "QDRANT_API_KEY": qdrantK, "GOWE_TOKEN": goweTokn,
				"ELASTICSEARCH_API_KEY":    "",
				"MODEL_URL_ALLOWLIST":      string(allow),
				"QDRANT_URL":               ups["qdrant"].srv.URL,
				"ELASTICSEARCH_URL":        withUser("elasticsearch", "es-user", esPW, ""),
				"EMBEDDING_API":            "openai",
				"EMBEDDING_ENDPOINTS":      string(emb),
				"LLM_ENDPOINT":             ups["llm"].srv.URL + "/llm",
				"RERANKER_BASE_URL":        ups["reranker"].srv.URL + "/rr",
				"CROSSENCODER_SIDECAR_URL": withUser("crossencoder", "ce-user", cePW, ""),
				"GOWE_URL":                 withUser("gowe", "gowe-user", gowePW, goweTok),
				"LOG_LEVEL":                "DEBUG",
			} {
				env[k] = v
			}
			st, probs := settings.Load(env)
			if len(probs) > 0 {
				t.Fatal(probs)
			}
			logs := &syncBuf{}
			// Real store and reranker clients (against the fakes); only the
			// query embedder, which no admin route uses, is replaced.
			a, err := Build(Config{Settings: st, Log: logs,
				Embedders: func(embed.Policy) (retrieval.QueryEmbedder, error) { return nullEmbedder{}, nil }})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = a.Close() })
			app := &adminApp{App: a, g: g}

			// A caller without the admin role is refused before any probe.
			for _, p := range []string{"/v1/config", "/v1/health/deep", "/v1/stats/models"} {
				for _, who := range []string{"alice", "carol", "svc"} {
					if rec := app.get(p, who); rec.Code != 403 {
						t.Errorf("%s as %s: %d", p, who, rec.Code)
					}
				}
			}
			for n, e := range ups {
				if e.hits != 0 {
					t.Errorf("%s: %d requests before any admin call", n, e.hits)
				}
			}

			scan := func(where, text string) {
				for _, f := range forbidden {
					if strings.Contains(text, f) {
						i := strings.Index(text, f)
						t.Errorf("%s carries a planted credential: ...%s...", where, text[max(0, i-120):min(len(text), i+len(f)+20)])
					}
				}
			}
			for _, p := range []string{"/v1/config", "/v1/health/deep", "/v1/stats/models", "/v1/stats/stores", "/v1/stats/tenants"} {
				rec := app.get(p, "admin")
				if rec.Code != 200 {
					t.Errorf("%s: %d %s", p, rec.Code, rec.Body.String())
				}
				scan(p+" body", rec.Body.String())
				for k, vs := range rec.Header() {
					scan(p+" header "+k, strings.Join(vs, " "))
				}
				if p == "/v1/health/deep" || p == "/v1/stats/models" {
					if !strings.Contains(rec.Body.String(), settings.Redacted) && mode != 2 {
						t.Errorf("%s: no credential was replaced; the fakes' echo did not arrive: %s", p, rec.Body.String())
					}
				}
			}
			scan("the log", logs.String())

			// Every probed component was asked; none received a Basic
			// credential derived from URL userinfo, and the probes that
			// carry no configured key sent no Authorization at all.
			for n, e := range ups {
				e.mu.Lock()
				hits, auths := e.hits, append([]string(nil), e.auths...)
				e.mu.Unlock()
				if hits == 0 {
					t.Errorf("%s was never probed", n)
				}
				for _, h := range auths {
					if n == "elasticsearch" {
						continue // the store client's own, configured basic auth
					}
					if strings.HasPrefix(h, "Basic ") {
						t.Errorf("%s received a Basic credential derived from URL userinfo", n)
					}
					if n == "gowe" && h != "" {
						t.Errorf("gowe health probe sent Authorization %q", h[:min(len(h), 7)])
					}
				}
			}
		})
	}
}
