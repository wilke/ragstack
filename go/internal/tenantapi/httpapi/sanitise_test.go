package httpapi

import (
	"encoding/base64"
	"net/url"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ragstack/ragstack/internal/settings"
)

func TestSanitiserText(t *testing.T) {
	const key, pw, tok = "FAKE-san-key-1", "FAKE-san-pw/2", "FAKE-san-tok-3"
	st, probs := settings.Load(map[string]string{
		"OPENAI_API_KEY": key,
		"GOWE_URL":       "http://gw-user:" + url.PathEscape(pw) + "@gowe:1/x?api_key=" + tok,
	})
	if len(probs) > 0 {
		t.Fatal(probs)
	}
	z := newSanitiser(st)
	basic := base64.StdEncoding.EncodeToString([]byte("gw-user:" + pw))
	for _, in := range []string{
		"Bearer " + key,
		"Authorization: Basic " + basic,
		"raw " + base64.RawURLEncoding.EncodeToString([]byte(key)),
		"query " + url.QueryEscape(pw) + " " + pw,
		"GET http://gowe:1/x?api_key=" + tok + " failed",
		"see https://someone:else@other.example/p?sig=abc#frag",
		"model=" + strings.ToLower(key),
	} {
		got := z.text(in)
		for _, bad := range []string{key, strings.ToLower(key), pw, url.QueryEscape(pw), tok, basic, "someone", "else@", "sig=", "frag"} {
			if strings.Contains(got, bad) {
				t.Errorf("text(%q) = %q keeps %q", in, got, bad)
			}
		}
	}
	if got := z.text("a\x00b\nc‮d\x1b[31m"); got != "abcd[31m" {
		t.Errorf("control characters: %q", got)
	}
	if got := z.text("FAKE-san-\x00key​-1"); strings.Contains(got, key) {
		t.Errorf("a control character split a credential: %q", got)
	}
	long := strings.Repeat("é", 300)
	if got := z.text(long); len(got) > maxUpstreamText || !utf8.ValidString(got) {
		t.Errorf("cap: %d bytes, valid %v", len(got), utf8.ValidString(got))
	}
	if got := z.text("gpu-a"); got != "gpu-a" {
		t.Errorf("plain text changed: %q", got)
	}
	v := z.value(map[string]any{key: []any{"x " + key, 1.0, map[string]any{"k": tok}}})
	m := v.(map[string]any)
	if _, ok := m[key]; ok || len(m) != 1 {
		t.Errorf("object key kept: %v", m)
	}
	if s := strings.Join(strings.Fields(strings.ReplaceAll(strings.ReplaceAll(pyStr(v), key, "!"), tok, "!")), ""); strings.Contains(s, "!") {
		t.Errorf("nested value kept a credential: %s", pyStr(v))
	}
}
