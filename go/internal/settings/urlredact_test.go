package settings

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

// plantedURLEnv gives every Phase-1 URL-typed field a value carrying
// userinfo, a query token and a fragment, in the shape its kind takes.
func plantedURLEnv(t *testing.T, user, pw, tok string) map[string]string {
	t.Helper()
	u := func(host string) string {
		return "http://" + user + ":" + pw + "@" + host + "/p?api_key=" + tok + "#" + tok
	}
	env := map[string]string{}
	n := 0
	for _, f := range Fields() {
		if !f.URL || f.Phase != 1 {
			continue
		}
		n++
		switch f.Kind {
		case SplitList:
			b, _ := json.Marshal([]string{u("a:1"), u("b:2")})
			env[f.Name] = string(b)
		case JSONMap:
			b, _ := json.Marshal(map[string]string{"c1": u("r:3")})
			env[f.Name] = string(b)
		default:
			env[f.Name] = u("h:1")
		}
	}
	if n < 10 {
		t.Fatalf("only %d URL-typed Phase-1 fields", n)
	}
	return env
}

// TestTextualViewsRedactURLFields: every textual view of Settings renders
// each URL-typed field without userinfo, query or fragment, and no
// Secret-class value is shown.
func TestTextualViewsRedactURLFields(t *testing.T) {
	const user, pw, tok, sk = "FAKE-user-31", "FAKE-pw-31", "FAKE-tok-31", "FAKE-secret-31"
	env := plantedURLEnv(t, user, pw, tok)
	for _, f := range Fields() {
		if f.Class == Secret && f.Phase == 1 && f.Kind == String {
			env[f.Name] = sk
		}
	}
	s := mustLoad(t, env)
	var logbuf bytes.Buffer
	slog.New(slog.NewTextHandler(&logbuf, &slog.HandlerOptions{Level: slog.LevelDebug})).Debug("settings", slog.Any("settings", *s))
	slog.New(slog.NewJSONHandler(&logbuf, &slog.HandlerOptions{Level: slog.LevelDebug})).Debug("settings", slog.Any("settings", *s))
	j, _ := json.Marshal(s)
	for _, out := range []string{s.String(), fmt.Sprintf("%v %+v %#v", *s, s, s), string(j), logbuf.String()} {
		for _, bad := range []string{user, pw, tok, sk} {
			if strings.Contains(out, bad) {
				t.Errorf("%q in a textual view: %.300s", bad, out[strings.Index(out, bad)-min(strings.Index(out, bad), 120):])
			}
		}
	}
	r := s.Redacted()
	if r["GOWE_URL"] != "http://h:1/p" || r["EMBEDDING_ENDPOINTS"] != `["http://a:1/p","http://b:2/p"]` ||
		r["QDRANT_COLLECTION_ROUTES"] != `{"c1":"http://r:3/p"}` {
		t.Errorf("redacted URL views: %q %q %q", r["GOWE_URL"], r["EMBEDDING_ENDPOINTS"], r["QDRANT_COLLECTION_ROUTES"])
	}
	// The values themselves are kept: only the views are redacted.
	if !strings.Contains(s.GoweURL, pw) {
		t.Error("the settings value was changed")
	}
}

// TestCredentialValues: every Secret-class value, the API keys of the key
// maps, and the password, userinfo and query values of every URL-typed
// field and DSN; nothing public; longest first.
func TestCredentialValues(t *testing.T) {
	const user, pw, tok = "FAKE-user-32", "FAKE-pw-32", "FAKE-tok-32"
	env := plantedURLEnv(t, user, pw, tok)
	env["OPENAI_API_KEY"] = "FAKE-openai-32"
	env["GOWE_TOKEN"] = "FAKE-gowe-token-32" // Phase 0: not read, still a credential
	env["API_KEYS"] = `["FAKE-k1-32"]`
	env["API_KEY_TENANTS"] = `{"FAKE-k1-32": "tenant-a"}`
	env["POSTGRES_DSN"] = "postgresql://pg:FAKE-dsn-pw-32@db/x"
	env["QDRANT_COLLECTION"] = "public-name"
	got := map[string]bool{}
	list := mustLoad(t, env).CredentialValues()
	for i, v := range list {
		got[v] = true
		if i > 0 && len(v) > len(list[i-1]) {
			t.Errorf("not longest first at %d", i)
		}
	}
	for _, want := range []string{"FAKE-openai-32", "FAKE-gowe-token-32", "FAKE-k1-32", user, pw, user + ":" + pw, tok, "api_key=" + tok,
		"FAKE-dsn-pw-32", "postgresql://pg:FAKE-dsn-pw-32@db/x"} {
		if !got[want] {
			t.Errorf("missing %q", want)
		}
	}
	for _, not := range []string{"tenant-a", "public-name", "h:1", ""} {
		if got[not] {
			t.Errorf("%q is not a credential", not)
		}
	}
}
