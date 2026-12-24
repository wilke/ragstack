package httpapi

import (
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

func TestRedactURL(t *testing.T) {
	for in, want := range map[string]string{
		"http://localhost:6333":           "http://localhost:6333",
		"http://localhost:6333/":          "http://localhost:6333/",
		"http://user:pw@Host.X:0080/path": "http://host.x:80/path",
		"bolt://neo4j:secret@graph:7687":  "bolt://graph:7687",
		"http://u:p@w@h/x":                "http://h/x",
		"http://u:pa/ss@h:1/x":            "http://h:1/x",
		"http://u:pa?ss@h:1/x":            "http://h:1/x",
		"http://h/x?api_key=s":            "http://h/x",
		"http://h/x#s":                    "http://h/x",
		"https://[::1]:8443/x":            "https://[::1]:8443/x",
		"https://u:p@[::1]:8443/x":        "https://[::1]:8443/x",
		"":                                "",
		"not a url":                       "not a url",
		"user:pw@host":                    "host",
	} {
		if got := redactURL(in); got != want {
			t.Errorf("redactURL(%q) = %q, want %q", in, got, want)
		}
	}
}
