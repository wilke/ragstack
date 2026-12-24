package httpapi

import (
	"encoding/base64"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ragstack/ragstack/internal/settings"
)

// Upstream text: what a model server, a router, a sidecar or the ingest
// engine answers to an admin probe. It is the only text from outside the
// process that GET /v1/health/deep and GET /v1/stats/models place in a body
// (store probes report a fixed classification only), and it reaches them
// through one door: adminHandlers.get decodes the answer and passes every
// string of it, object keys included, through sanitiser.text before
// anything else sees it. The raw answer never leaves get.

// maxUpstreamText is the most of one upstream string that is kept, in
// bytes, after sanitising.
const maxUpstreamText = 200

// sanitiser removes the process's credentials from upstream text.
type sanitiser struct {
	// needles are every form of every credential, longest first, so a
	// longer form is replaced before a shorter one inside it.
	needles []string
}

// newSanitiser collects the credentials of s (settings.CredentialValues:
// every Secret-class value and the userinfo and query values of every
// configured URL) in every form a server could echo them back in: as is,
// URL-encoded, base64 (standard and URL alphabets, padded or not), and as
// the "Basic"/"Bearer" header values built from them.
func newSanitiser(s *settings.Settings) *sanitiser {
	seen := map[string]bool{}
	add := func(v string) {
		if v != "" {
			seen[v] = true
		}
	}
	encs := []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding}
	for _, c := range s.CredentialValues() {
		for _, form := range []string{c, url.QueryEscape(c), url.PathEscape(c), pyQuote(c)} {
			add(form)
			add(strings.ToLower(form))
		}
		for _, e := range encs {
			b := e.EncodeToString([]byte(c))
			add(b)
			add("Basic " + b)
		}
		add("Bearer " + c)
	}
	n := make([]string, 0, len(seen))
	for k := range seen {
		n = append(n, k)
	}
	sort.Slice(n, func(i, j int) bool {
		if len(n[i]) != len(n[j]) {
			return len(n[i]) > len(n[j])
		}
		return n[i] < n[j]
	})
	return &sanitiser{needles: n}
}

// urlInText is anything in a text that looks like an absolute URL.
var urlInText = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.\-]*://[^\s"'<>\x60]*`)

// text is the sanitised form of one upstream string:
//
//  1. invalid UTF-8 and control and format characters (C0, C1, bidi
//     overrides) are dropped first, so none can split a credential;
//  2. every occurrence of every credential form is replaced by
//     settings.Redacted;
//  3. everything that looks like an absolute URL is replaced by its
//     settings.RedactURL form (no userinfo, query or fragment; an
//     unparsable one by settings.URLPlaceholder);
//  4. surrounding space is trimmed and the result cut to maxUpstreamText
//     bytes (on a rune boundary).
func (z *sanitiser) text(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == utf8.RuneError || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, ""))
	for _, n := range z.needles {
		if strings.Contains(s, n) {
			s = strings.ReplaceAll(s, n, settings.Redacted)
		}
	}
	s = urlInText.ReplaceAllStringFunc(s, settings.RedactURL)
	s = strings.TrimSpace(s)
	if len(s) > maxUpstreamText {
		cut := maxUpstreamText
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut]
	}
	return s
}

// value is v (a decoded JSON value) with every string, object keys
// included, passed through text.
func (z *sanitiser) value(v any) any {
	switch x := v.(type) {
	case string:
		return z.text(x)
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = z.value(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[z.text(k)] = z.value(e)
		}
		return out
	}
	return v
}
