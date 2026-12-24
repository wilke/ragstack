package app

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/embed"
	"github.com/ragstack/ragstack/internal/tenantapi/retrieval"
)

// TestStartupDumpRedactsURLsAndSecrets: the start-up DEBUG settings line
// renders every URL-typed field (GOWE_URL included) without userinfo,
// query or fragment, and shows no Secret-class value, in both log formats.
func TestStartupDumpRedactsURLsAndSecrets(t *testing.T) {
	const user, pw, tok, sk = "FAKE-dump-user", "FAKE-dump-pw", "FAKE-dump-tok", "FAKE-dump-secret"
	u := func(host string) string {
		return "http://" + user + ":" + pw + "@" + host + "/p?api_key=" + tok + "#" + tok
	}
	for _, format := range []string{"logfmt", "json"} {
		env := map[string]string{"LOG_LEVEL": "DEBUG", "LOG_FORMAT": format}
		var urls []string
		for _, f := range settings.Fields() {
			switch {
			case f.Phase != 1:
			case f.Class == settings.Secret && f.Kind == settings.String:
				env[f.Name] = sk
			case f.URL && f.Name == "IDENTITY_ISSUER_ALLOWLIST":
				// read only under an identity provider; planted anyway
				b, _ := json.Marshal([]string{"https://" + user + ":" + pw + "@issuer.invalid/k?t=" + tok})
				env[f.Name] = string(b)
				urls = append(urls, f.Name)
			case f.URL && f.Kind == settings.SplitList:
				b, _ := json.Marshal([]string{u("a:1"), u("b:2")})
				env[f.Name] = string(b)
				urls = append(urls, f.Name)
			case f.URL && f.Kind == settings.JSONMap:
				b, _ := json.Marshal(map[string]string{"c1": u("r:3")})
				env[f.Name] = string(b)
				urls = append(urls, f.Name)
			case f.URL:
				env[f.Name] = u("h-" + strings.ToLower(f.Name) + ":1")
				urls = append(urls, f.Name)
			}
		}
		plainLLMEndpoint(env)
		env["API_KEYS"] = `["` + sk + `-k"]`
		env["API_KEY_TENANTS"] = `{"` + sk + `-k": "t1"}`
		logs := &syncBuf{}
		// The store and model clients refuse credentials in their base URLs
		// at build; fakes stand in so every URL field can be planted.
		w := &countWorld{}
		build(t, Config{Settings: load(t, env), Log: logs, Vector: countVectors{w}, Text: countTexts{w},
			Embedders: func(embed.Policy) (retrieval.QueryEmbedder, error) { return nullEmbedder{}, nil }, Rerankers: noRerankers{}})
		l := logs.String()
		if !strings.Contains(l, "GOWE_URL") || !strings.Contains(l, "h-gowe_url:1/p") {
			t.Fatalf("%s: no settings dump with GOWE_URL:\n%s", format, l)
		}
		for _, name := range urls {
			if !strings.Contains(l, name) {
				t.Errorf("%s: %s not in the dump", format, name)
			}
		}
		for _, bad := range []string{user, pw, tok, sk} {
			if strings.Contains(l, bad) {
				i := strings.Index(l, bad)
				t.Errorf("%s: %q in the start-up log: ...%s...", format, bad, l[max(0, i-150):min(len(l), i+40)])
			}
		}
	}
}
