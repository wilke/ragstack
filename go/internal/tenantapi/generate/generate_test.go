package generate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

func chatOK(content string) string {
	b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{
		"message": map[string]any{"role": "assistant", "content": content}, "finish_reason": "stop"}}})
	return string(b)
}

func newClient(t *testing.T, base, key string, extra map[string]any) *Client {
	t.Helper()
	c, err := NewClient(ClientConfig{BaseURL: base, Model: "m", APIKey: settings.NewHidden(key), ExtraBody: extra})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestClientBodyAndKey(t *testing.T) {
	var got []byte
	var auth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/pfx/v1/chat/completions" {
			t.Errorf("path %s", r.URL.Path)
		}
		got, _ = io.ReadAll(r.Body)
		auth = r.Header.Values("Authorization")
		_, _ = io.WriteString(w, chatOK("hi"))
	}))
	defer srv.Close()

	c := newClient(t, srv.URL+"/pfx/", "sk-x", map[string]any{"temperature": 0.5, "chat_template_kwargs": map[string]any{"a": true}})
	if _, err := c.CompleteText(context.Background(), "q"); err != nil {
		t.Fatal(err)
	}
	want := `{"model":"m","messages":[{"role":"user","content":"q"}],"max_tokens":512,"temperature":0.5,"chat_template_kwargs":{"a":true}}`
	if string(got) != want {
		t.Errorf("body\n got  %s\n want %s", got, want)
	}
	if len(auth) != 1 || auth[0] != "Bearer sk-x" {
		t.Errorf("auth %v", auth)
	}
	// No key: no header at all.
	c = newClient(t, srv.URL+"/pfx", "", nil)
	if _, err := c.CompleteText(context.Background(), "q"); err != nil {
		t.Fatal(err)
	}
	if len(auth) != 0 {
		t.Errorf("auth sent without a key: %v", auth)
	}
	if s := strings.ReplaceAll(strings.TrimSpace(sprint(c)), " ", ""); strings.Contains(s, "sk-") {
		t.Errorf("client formats its key: %s", s)
	}
}

func sprint(c *Client) string { return fmt.Sprintf("%v %+v %s", c, c, c) }

func TestClientRefusesBadBaseURLs(t *testing.T) {
	for _, u := range []string{"", "llm:8000", "ftp://h/x", "http://user:pw@h:1", "http://h:1/?q=1", "http://h:1/#f", "http:///x"} {
		if _, err := NewClient(ClientConfig{BaseURL: u}); err == nil {
			t.Errorf("%q accepted", u)
		}
	}
}

func TestClientNoRedirect(t *testing.T) {
	var hit atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit.Add(1)
		_, _ = io.WriteString(w, chatOK("x"))
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/v1/chat/completions", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	_, err := newClient(t, srv.URL, "sk-x", nil).CompleteText(context.Background(), "q")
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindStatus || !strings.HasPrefix(DegradedReason(err), "HTTPStatusError: Redirect response '307 Temporary Redirect'") {
		t.Errorf("err %v", err)
	}
	if hit.Load() != 0 {
		t.Error("the redirect was followed")
	}
}

func TestClientResponseCapAndTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("slow") != "" {
			select {
			case <-r.Context().Done():
			case <-time.After(time.Second):
			}
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"`+strings.Repeat("a", MaxResponseBytes)+`"}}]}`)
	}))
	defer srv.Close()
	_, err := newClient(t, srv.URL, "", nil).CompleteText(context.Background(), "q")
	if err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("oversized answer: %v", err)
	}
	c, _ := NewClient(ClientConfig{BaseURL: srv.URL, Timeout: 50 * time.Millisecond, Transport: rewriteQuery{"slow=1"}})
	start := time.Now()
	_, err = c.CompleteText(context.Background(), "q")
	if err == nil || DegradedReason(err) != "ReadTimeout:" || time.Since(start) > 3*time.Second {
		t.Errorf("timeout: %v (%q) after %v", err, DegradedReason(err), time.Since(start))
	}
}

type rewriteQuery struct{ q string }

func (r rewriteQuery) RoundTrip(req *http.Request) (*http.Response, error) {
	req.URL.RawQuery = r.q
	return http.DefaultTransport.RoundTrip(req)
}

func TestParseChat(t *testing.T) {
	for body, want := range map[string]string{
		`[]`:             "ValueError: LLM response is not a JSON object",
		`{"choices":[]}`: "ValueError: LLM response contained no choices",
		`not json`:       "JSONDecodeError: Expecting value: line 1 column 1 (char 0)",
		`{"choices":[{"message":{"content":""},"finish_reason":"length"}]}`: "ValueError: LLM returned an empty answer (finish_reason=length)",
		`{"choices":[{"message":{"content":null}}]}`:                        "ValueError: LLM returned an empty answer (finish_reason=unset)",
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, body) }))
		_, err := newClient(t, srv.URL, "", nil).CompleteText(context.Background(), "q")
		srv.Close()
		if got := DegradedReason(err); got != want {
			t.Errorf("%s: %q, want %q", body, got, want)
		}
	}
}

// --- templates ---------------------------------------------------------------

func writeTemplates(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

const oneTemplate = `[{"id":"t","version":1,"label":"L","output":"table","columns":["A","B"],
 "slots":[{"name":"org","required":true,"max_len":40},{"name":"genes","max_len":40}],
 "system":"sys","user":"About {{org}}{{#genes}} genes {{genes}}{{/genes}} [{{label}}] {{columns}}\n{{context}}"}]`

func TestTemplateValuesAreData(t *testing.T) {
	set, err := LoadTemplates(writeTemplates(t, "t.json", oneTemplate), discard())
	if err != nil {
		t.Fatal(err)
	}
	tm, _ := set.Get("t")
	for _, v := range []string{"{{context}}", "{{#genes}}x{{/genes}}", "{{../../etc/passwd}}", "${OPENAI_API_KEY}",
		"{% include '/etc/passwd' %}", "{{label}}", "}}{{"} {
		_, user, err := tm.Render(map[string]string{"org": v, "genes": v}, "CTX")
		if err != nil {
			t.Fatalf("%q: %v", v, err)
		}
		want := "About " + v + " genes " + v + " [L] A\tB\nCTX"
		if user != want {
			t.Errorf("%q rendered\n %q\nwant\n %q", v, user, want)
		}
	}
	if _, _, err := tm.Render(map[string]string{"org": "x", "context": "mine"}, ""); err == nil {
		t.Error("a reserved name was accepted as a value")
	}
}

func TestTemplateLoadRefusals(t *testing.T) {
	if _, err := LoadTemplates(writeTemplates(t, "t.yaml", "- id: t\n"), discard()); err == nil {
		t.Error("YAML accepted")
	}
	if _, err := LoadTemplates(filepath.Join(t.TempDir(), "missing.json"), discard()); err == nil {
		t.Error("a missing file accepted")
	}
	for name, user := range map[string]string{
		"jinja":      `{% if x %}{{org}}{% endif %}`,
		"spaced":     `{{ org }}`,
		"dotted":     `{{org.x}}`,
		"inverted":   `{{^org}}x{{/org}}`,
		"partial":    `{{>org}}`,
		"triple":     `{{{org}}}`,
		"unclosed":   `{{#org}}x`,
		"undeclared": `{{nope}}`,
	} {
		js := strings.Replace(oneTemplate, `"About {{org}}{{#genes}} genes {{genes}}{{/genes}} [{{label}}] {{columns}}\n{{context}}"`,
			`"`+strings.ReplaceAll(user, `"`, `\"`)+`"`, 1)
		if _, err := LoadTemplates(writeTemplates(t, "t.json", js), discard()); err == nil {
			t.Errorf("%s: %s accepted", name, user)
		}
	}
	if s, err := LoadTemplates("", discard()); err != nil || s.Len() != 0 {
		t.Errorf("no file: %v %d", err, s.Len())
	}
}

// --- rewriters and the fallback ---------------------------------------------

func TestExpandSkipsUnknownAndDegrades(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
	}))
	defer srv.Close()
	var logs strings.Builder
	log := slog.New(slog.NewTextHandler(&logs, nil))
	rws := NewRewriters(newClient(t, srv.URL, "sk-secret", nil), 3)
	vs, deg, err := Expand(context.Background(), "secret query", []string{"nope", "hyde", "hyde", "passthrough"}, rws, log)
	if err != nil || len(vs) != 1 || vs[0] != "secret query" || len(deg) != 1 || deg[0].Component != wire.ComponentRewrite ||
		!strings.HasPrefix(deg[0].Reason, "hyde: HTTPStatusError: Server error '500 Internal Server Error'") {
		t.Errorf("%v %+v %v", vs, deg, err)
	}
	if strings.Contains(logs.String(), "secret") {
		t.Errorf("logs carry the query or key: %s", logs.String())
	}
	if _, _, err := Expand(context.Background(), "q", []string{"hyde"}, NewRewriters(nil, 3), log); err != nil {
		t.Error(err)
	}
}

func TestFallbackAnswer(t *testing.T) {
	if got := FallbackAnswer(PrefixNotConfigured, "it's", nil); got != `[LLM not configured] no relevant chunks found for query "it's"` {
		t.Error(got)
	}
	got := FallbackAnswer(PrefixFailed, "q", []wire.Source{{Score: 0.123456}})
	if got != "[answer generation failed] retrieved 1 chunks for query 'q'; top score 0.1235" {
		t.Error(got)
	}
}
