package generate

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/modelreg"
)

const (
	sanMarker = "SAN-MARKER-4417"
	sanKey    = "sk-sanitize-fake-key"
)

// rawEcho answers every request with status, a reason phrase, a header and
// a body that all echo the marker, the Authorization header and the URL.
func rawEcho(t *testing.T, status int) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				req, err := http.ReadRequest(bufio.NewReader(c))
				if err != nil {
					return
				}
				_, _ = io.Copy(io.Discard, req.Body)
				echo := sanMarker + " " + req.Header.Get("Authorization") + " http://" + ln.Addr().String() + req.URL.String()
				body := `{"error":"` + echo + `"}`
				fmt.Fprintf(c, "HTTP/1.1 %d %s\r\nX-Echo: %s\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
					status, echo, echo, len(body), body)
			}()
		}
	}()
	return "http://" + ln.Addr().String()
}

func assertClean(t *testing.T, what, s, base string) {
	t.Helper()
	for _, bad := range []string{sanMarker, sanKey, "Bearer", strings.TrimPrefix(base, "http://"), "/pfx"} {
		if strings.Contains(s, bad) {
			t.Errorf("%s carries %q: %q", what, bad, s)
		}
	}
}

func TestStatusReasonIsGoText(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   string
	}{
		{502, "HTTPStatusError: Server error '502 Bad Gateway'"},
		{401, "HTTPStatusError: Client error '401 Unauthorized'"},
		{599, "HTTPStatusError: Server error '599'"},
		{302, "HTTPStatusError: Redirect response '302 Found'"},
	} {
		base := rawEcho(t, tc.status)
		c, err := NewClient(ClientConfig{BaseURL: base + "/pfx", Model: "m", APIKey: settings.NewHidden(sanKey)})
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = c.CompleteDetailed(context.Background(), []Message{{"user", "q"}}, 5)
		r := DegradedReason(err)
		if r != tc.want {
			t.Errorf("%d: reason %q, want %q", tc.status, r, tc.want)
		}
		assertClean(t, "reason", r, base)
		assertClean(t, "error", err.Error(), base)
		assertClean(t, "client", fmt.Sprintf("%v %+v %#v", c, c, c), base)
	}
}

func TestFinishReasonIsClosedSet(t *testing.T) {
	for fr, want := range map[string]string{"stop": "stop", "length": "length", "": "unset",
		sanMarker + " " + sanKey: "other", "Stop": "other"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `{"choices":[{"message":{"content":""},"finish_reason":%q}]}`, fr)
		}))
		c, _ := NewClient(ClientConfig{BaseURL: srv.URL, Model: "m"})
		_, _, err := c.CompleteDetailed(context.Background(), []Message{{"user", "q"}}, 5)
		srv.Close()
		if got := DegradedReason(err); got != "ValueError: LLM returned an empty answer (finish_reason="+want+")" {
			t.Errorf("%q: %q", fr, got)
		}
	}
}

// Each rewriter's degraded entry and log line carry Go's text only.
func TestRewriterReasonsAreGoText(t *testing.T) {
	base := rawEcho(t, 503)
	c, _ := NewClient(ClientConfig{BaseURL: base + "/pfx", Model: "m", APIKey: settings.NewHidden(sanKey)})
	var logs strings.Builder
	_, deg, err := Expand(context.Background(), "q", []string{"multiquery", "hyde"}, NewRewriters(c, 3),
		slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil || len(deg) != 2 {
		t.Fatalf("%v %+v", err, deg)
	}
	for i, name := range []string{"multiquery", "hyde"} {
		if want := name + ": HTTPStatusError: Server error '503 Service Unavailable'"; deg[i].Reason != want {
			t.Errorf("%q, want %q", deg[i].Reason, want)
		}
	}
	assertClean(t, "logs", logs.String(), base)
}

// --- a refused persisted assignment fails closed -------------------------

type countRT struct{ n atomic.Int32 }

func (c *countRT) RoundTrip(*http.Request) (*http.Response, error) {
	c.n.Add(1)
	return nil, errors.New("no request may be sent")
}

func assignmentRegistry(t *testing.T, path, assigned string) {
	t.Helper()
	body := `{"models":[
 {"id":"ok","task":"llm","base_urls":["http://llm.invalid:18080"],"model":"m-ok"},
 {"id":"far","task":"llm","base_urls":["http://other.invalid:18081"],"model":"m-far"}],
 "assignments":` + assigned + `}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	// A distinct mtime, so the reader sees the change.
	future := time.Now().Add(time.Duration(len(assigned)) * time.Second)
	_ = os.Chtimes(path, future, future)
}

func assignmentSetup(t *testing.T, assigned string) (*settings.Settings, *modelreg.Reader, string) {
	t.Helper()
	st, probs := settings.Load(map[string]string{"LLM_ENDPOINT": "http://llm.invalid:18080", "LLM_MODEL": "default",
		"OPENAI_API_KEY": sanKey, "MODEL_URL_ALLOWLIST": `["http://llm.invalid:18080"]`})
	if len(probs) > 0 {
		t.Fatal(probs)
	}
	path := filepath.Join(t.TempDir(), "models.json")
	assignmentRegistry(t, path, assigned)
	return st, modelreg.Open(modelreg.Config{Path: path, Gate: st.ModelURLAllowed, Logger: quiet()}), path
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestRefusedAssignmentRefusesToStart(t *testing.T) {
	st, models, _ := assignmentSetup(t, `{"llm":"far"}`)
	rt := &countRT{}
	_, err := NewGenerators(GeneratorsConfig{Settings: st, Models: models, Transport: rt, Logger: quiet()})
	if err == nil || !strings.Contains(err.Error(), "model 'far': its endpoint is not permitted by model_url_allowlist") {
		t.Fatalf("start: %v", err)
	}
	if strings.Contains(err.Error(), "other.invalid") {
		t.Errorf("the error names the URL: %v", err)
	}
	// An assignment naming no entry keeps LLM_ENDPOINT.
	st, models, _ = assignmentSetup(t, `{"llm":"nope"}`)
	if _, err := NewGenerators(GeneratorsConfig{Settings: st, Models: models, Transport: rt, Logger: quiet()}); err != nil {
		t.Fatal(err)
	}
}

// The assignment changes to a refused entry while the server runs: every
// request needing the server's LLM gets the override's 400, nothing is
// sent; an `llm` override still works for generation.
func TestRefusedAssignmentAtRequestTime(t *testing.T) {
	st, models, path := assignmentSetup(t, `{}`)
	rt := &countRT{}
	g, err := NewGenerators(GeneratorsConfig{Settings: st, Models: models, Transport: rt, Logger: quiet()})
	if err != nil {
		t.Fatal(err)
	}
	assignmentRegistry(t, path, `{"llm":"far"}`)

	_, err = g.ForRequest("")
	var re *modelreg.RequestError
	var ae *AssignmentError
	if !errors.As(err, &ae) || !errors.As(err, &re) || re.Status != 400 ||
		re.Detail != "model 'far': its endpoint is not permitted by model_url_allowlist" {
		t.Fatalf("ForRequest(\"\"): %v", err)
	}
	_, rws := g.Current()
	for _, s := range [][]string{{"hyde"}, {"multiquery"}, {"passthrough", "hyde"}} {
		_, _, err := Expand(context.Background(), "q", s, rws, quiet())
		if !errors.As(err, &re) || re.Status != 400 {
			t.Errorf("%v: %v", s, err)
		}
	}
	if v, d, err := Expand(context.Background(), "q", []string{"passthrough"}, rws, quiet()); err != nil || len(v) != 1 || d != nil {
		t.Errorf("passthrough: %v %v %v", v, d, err)
	}
	if gen, err := g.ForRequest("ok"); err != nil || gen.Model() != "m-ok" {
		t.Errorf("override: %v", err)
	}
	if n := rt.n.Load(); n != 0 {
		t.Fatalf("%d requests sent", n)
	}
	// Back to a usable assignment: served again.
	assignmentRegistry(t, path, `{"llm":"ok"} `)
	if gen, err := g.ForRequest(""); err != nil || gen.Model() != "m-ok" {
		t.Errorf("after the fix: %v", err)
	}
}
