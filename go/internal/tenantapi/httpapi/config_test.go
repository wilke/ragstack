package httpapi

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/ragstack/ragstack/internal/settings"
)

// TestConfigEveryFieldClassified: every settings field is either a row of
// configFields (shown, with how) or listed in configWithheld (not shown,
// with why), never both. A new settings field fails here until someone
// decides; until then it is not shown, since only configFields is rendered.
func TestConfigEveryFieldClassified(t *testing.T) {
	shown := map[string]exposure{}
	for _, f := range configFields {
		if f.Env != "" {
			shown[f.Env] = f.How
		}
	}
	for _, f := range settings.Fields() {
		how, isShown := shown[f.Name]
		why, isWithheld := configWithheld[f.Name]
		switch {
		case isShown && isWithheld:
			t.Errorf("%s is both shown and withheld", f.Name)
		case !isShown && !isWithheld:
			t.Errorf("%s is neither a /v1/config row nor listed in configWithheld: decide, and say why", f.Name)
		case f.Class == settings.Secret && isShown && how != exposePresence:
			t.Errorf("%s is secret and shown with %d", f.Name, how)
		case f.Class == settings.Secret && isWithheld && why != withheldSecret:
			t.Errorf("%s is secret; its reason must be withheldSecret", f.Name)
		case f.GoOnly && isShown:
			t.Errorf("%s is a Go-only setting and shown", f.Name)
		}
	}
	for name := range configWithheld {
		if _, ok := settings.Lookup(name); !ok {
			t.Errorf("configWithheld lists unknown setting %s", name)
		}
	}
}

// TestConfigRefusesASecretRow: a row that would show a secret, or any value
// held in a settings.Hidden, stops the renderer from being built.
func TestConfigRefusesASecretRow(t *testing.T) {
	saved := configFields
	defer func() { configFields = saved }()
	for _, env := range []string{"QDRANT_API_KEY", "POSTGRES_DSN", "API_KEYS", "API_KEY_TENANTS", "LLM_MAX_OUTPUT_TOKENS"} {
		for _, how := range []exposure{exposeValue, exposeURL, exposeURLList} {
			configFields = append([]configField(nil), saved...)
			for i := range configFields {
				if configFields[i].JSON == "log_level" {
					configFields[i].Env, configFields[i].How = env, how
				}
			}
			if _, err := newConfigRenderer(); err == nil || !strings.Contains(err.Error(), "secret") {
				t.Errorf("%s shown with %d: %v", env, how, err)
			}
		}
	}
	configFields = saved
	if _, err := newConfigRenderer(); err != nil {
		t.Fatal(err)
	}
}

// TestConfigRendersOnlyTheTable: the rendered keys are exactly the rows, a
// secret's presence is a bool, URLs are redacted.
func TestConfigRendersOnlyTheTable(t *testing.T) {
	const pw = "FAKE-pw-0042"
	st, probs := settings.Load(map[string]string{
		"RERANKER_API_KEY": "FAKE-key-1", "QDRANT_API_KEY": "FAKE-key-2",
		"QDRANT_URL":          "http://u:" + pw + "@Q.Example:06333/p?api_key=" + pw + "#f",
		"EMBEDDING_ENDPOINTS": `["http://u:` + pw + `@e:1/x", "http://plain:2"]`,
	})
	if len(probs) > 0 {
		t.Fatal(probs)
	}
	cr, err := newConfigRenderer()
	if err != nil {
		t.Fatal(err)
	}
	body, err := cr.render(st, map[string]any{"embedding_extra_body": map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	if body.QdrantURL != "http://q.example:6333/p" || !reflect.DeepEqual(body.EmbeddingEndpoints, []string{"http://e:1/x", "http://plain:2"}) {
		t.Errorf("urls: %q %q", body.QdrantURL, body.EmbeddingEndpoints)
	}
	if !body.RerankerAuthConfigured || body.RerankerBreakerState != nil {
		t.Errorf("derived: %v %v", body.RerankerAuthConfigured, body.RerankerBreakerState)
	}
}

// TestRedactURL: userinfo is taken only from the authority, a value that
// does not parse is the placeholder, lists are redacted element by element.
func TestRedactURL(t *testing.T) {
	const ph = settings.URLPlaceholder
	for _, c := range []struct{ in, want string }{
		{"http://localhost:6333", "http://localhost:6333"},
		{"http://localhost:6333/", "http://localhost:6333/"},
		{"http://user:pw@Host.X:0080/path", "http://host.x:80/path"},
		{"bolt://neo4j:FAKE-pw@graph:7687", "bolt://graph:7687"},
		// "@" outside the authority is not userinfo.
		{"http://h:6333/?x=a@b", "http://h:6333/"},
		{"http://h:6333/p@q", "http://h:6333/p@q"},
		{"http://h:6333/#a@b", "http://h:6333/"},
		// userinfo holding "@" and ":".
		{"http://u:p@w@h/x", "http://h/x"},
		{"http://u@x:p:w@h:1/x", "http://h:1/x"},
		{"http://u%40x:p%3Aw@h:1/x", "http://h:1/x"},
		// an unencoded "/" or "?" in a password ends the authority: refused.
		{"http://u:pa/ss@h:1/x", ph},
		{"http://u:pa?ss@h:1/x", ph},
		{"http://h/x?api_key=FAKE-q", "http://h/x"},
		{"http://h/x#FAKE-f", "http://h/x"},
		// IPv6 literals.
		{"https://[::1]:8443/x", "https://[::1]:8443/x"},
		{"https://u:p@[::1]:8443/x", "https://[::1]:8443/x"},
		{"https://u:p@[FE80::1]:08443/x?k=v", "https://[fe80::1]:8443/x"},
		{"http://[::1/x", ph},
		// comma-separated lists.
		{"http://u:p@a:1,http://b:2?k=FAKE-q", "http://a:1,http://b:2"},
		{"http://a:1,user:pw@host", "http://a:1," + ph},
		{"", ""},
		{"not a url", ph},
		{"user:pw@host", ph},
		{"host:6333", ph},
		{"http://h\nx", ph},
	} {
		if got := redactURL(c.in); got != c.want {
			t.Errorf("redactURL(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestConfigURLRowsNeverShowCredentials plants userinfo, a query token and
// a fragment in every row of the /v1/config table whose setting is
// URL-typed (settings.Field.URL), and requires the rendered value to carry
// none of them. Driven from the table and the settings field table, so a
// URL row switched to show its raw value fails here.
func TestConfigURLRowsNeverShowCredentials(t *testing.T) {
	const user, pw, tok, frag = "FAKE-user-77", "FAKE-pw-77", "FAKE-tok-77", "FAKE-frag-77"
	planted := func(host string) string {
		return "http://" + user + ":" + pw + "@" + host + "/p?api_key=" + tok + "#" + frag
	}
	env := map[string]string{}
	var rows []configField
	for _, f := range configFields {
		sf, ok := settings.Lookup(f.Env)
		if !ok || !sf.URL {
			if f.How == exposeURL || f.How == exposeURLList {
				t.Errorf("%s is rendered as a URL but %s is not URL-typed in the settings table", f.JSON, f.Env)
			}
			continue
		}
		if f.How != exposeURL && f.How != exposeURLList {
			t.Errorf("%s: %s is URL-typed and rendered with %d, not as a redacted URL", f.JSON, f.Env, f.How)
		}
		if sf.Kind == settings.SplitList {
			b, _ := json.Marshal([]string{planted("a:1"), planted("b:2")})
			env[f.Env] = string(b)
		} else {
			env[f.Env] = planted("h-" + strings.ReplaceAll(f.JSON, "_", "-") + ":1")
		}
		rows = append(rows, f)
	}
	if len(rows) < 6 {
		t.Fatalf("only %d URL rows", len(rows))
	}
	st, probs := settings.Load(env)
	if len(probs) > 0 {
		t.Fatal(probs)
	}
	cr, err := newConfigRenderer()
	if err != nil {
		t.Fatal(err)
	}
	body, err := cr.render(st, map[string]any{"embedding_extra_body": map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(body)
	var got map[string]any
	_ = json.Unmarshal(b, &got)
	for _, f := range rows {
		v := got[f.JSON]
		raw, _ := json.Marshal(v)
		for _, s := range []string{user, pw, tok, frag, "@", "?", "#"} {
			if strings.Contains(string(raw), s) {
				t.Errorf("%s (%s) renders %s, which carries %q", f.JSON, f.Env, raw, s)
			}
		}
		if !strings.Contains(string(raw), "/p") {
			t.Errorf("%s (%s) renders %s: the host and path should stay", f.JSON, f.Env, raw)
		}
	}
	// Mutation: any URL row switched to exposeValue shows the credential.
	saved := configFields
	defer func() { configFields = saved }()
	for i, f := range saved {
		if f.How != exposeURL && f.How != exposeURLList {
			continue
		}
		configFields = append([]configField(nil), saved...)
		configFields[i].How = exposeValue
		cr, err := newConfigRenderer()
		if err != nil {
			t.Fatal(err)
		}
		body, _ := cr.render(st, map[string]any{"embedding_extra_body": map[string]any{}})
		if b, _ := json.Marshal(body); !strings.Contains(string(b), pw) {
			t.Errorf("%s as exposeValue: the planted fixture does not reach the body; the test would not catch it", f.JSON)
		}
	}
}
