package settings

import (
	"fmt"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

// The MODEL_URL_ALLOWLIST gate: the ONE implementation every Go package uses
// to decide whether the server may call a URL it did not take from the
// tenant's own settings (a model-registry reranker, a collection's embedding
// endpoints), and the start-up check of RERANKER_BASE_URL.
//
// Port of config.py:url_allowed with two deliberate differences (plan
// docs/design/go-api-phase1.md, "Corrected by step P15"):
//
//  1. Parsing is strict. A URL (or allowlist entry) is refused (skipped) when
//     it is not plain ASCII, contains whitespace or control characters, has
//     userinfo ("user:pw@"), a fragment, a percent-escape or any character
//     but [A-Za-z0-9.-_] in its host, a bracketed host that is not an IPv6
//     literal ("http://[127.0.0.1]", "http://[localhost]"), brackets anywhere
//     else in the host ("http://evil.com[::1]:80"), an empty or non-numeric
//     port, or a scheme other than http/https. Scheme and host compare
//     exactly after ASCII lower-casing. Python's urlsplit accepts several of
//     these and compares what it extracted; Go refuses rather than guess.
//  2. The port rule is STRICT by default (PortStrict): an entry without a port
//     matches only the scheme's default port (http 80, https 443); an entry
//     with a port matches only that port. Python's rule — a portless entry
//     permits ANY port on the host, so the default ["http://localhost",
//     "http://127.0.0.1"] lets a registered model point at Qdrant :6333,
//     Elasticsearch :9200 or another tenant's API and receive the reranker
//     key — is available only as a migration aid through the Go-only
//     setting MODEL_URL_ALLOWLIST_PORTLESS_ANY=true (PortlessAnyPort).
//
// BEFORE a tenant moves to the Go API, its operator lists every model and
// embedding endpoint the registry names as host:port entries
// (MODEL_URL_ALLOWLIST='["http://127.0.0.1:8011","http://localhost:50053"]'),
// or sets MODEL_URL_ALLOWLIST_PORTLESS_ANY=true until they have.
//
// A malformed ENTRY is skipped (with a start-up warning, Warnings) and does
// not affect the others, which is what Python does whenever the malformed
// entry's host is not the URL's. An empty list permits nothing.

// PortRule decides what an allowlist entry WITHOUT a port matches.
type PortRule int

const (
	// PortStrict (the zero value, the default): a portless entry matches
	// only the scheme's default port.
	PortStrict PortRule = iota
	// PortlessAnyPort is Python's rule: a portless entry matches any port.
	// Only with MODEL_URL_ALLOWLIST_PORTLESS_ANY=true.
	PortlessAnyPort
)

func (r PortRule) String() string {
	if r == PortlessAnyPort {
		return "portless-any"
	}
	return "strict"
}

// gateURL is what the gate compares: scheme and host lower-cased, the port
// as written (-1 = none).
type gateURL struct {
	scheme, host string
	port         int
}

func defaultPort(scheme string) int {
	if scheme == "https" {
		return 443
	}
	return 80
}

// parseGateURL parses raw strictly; problem is "" on success and otherwise a
// short reason that never quotes raw (it may hold credentials).
func parseGateURL(raw string) (gateURL, string) {
	if raw == "" {
		return gateURL{}, "empty"
	}
	for i := 0; i < len(raw); i++ {
		if c := raw[i]; c <= 0x20 || c >= 0x7f {
			return gateURL{}, "contains whitespace, control or non-ASCII characters"
		}
	}
	if strings.ContainsRune(raw, '#') {
		return gateURL{}, "has a fragment"
	}
	u, err := url.Parse(raw)
	if err != nil {
		return gateURL{}, "is not a valid URL"
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return gateURL{}, "scheme is not http or https"
	}
	if u.Opaque != "" {
		return gateURL{}, "has no //host"
	}
	rest := raw[len(u.Scheme)+1:]
	if !strings.HasPrefix(rest, "//") {
		return gateURL{}, "has no //host"
	}
	auth := rest[2:]
	if k := strings.IndexAny(auth, "/?"); k >= 0 {
		auth = auth[:k]
	}
	if u.User != nil || strings.ContainsRune(auth, '@') {
		return gateURL{}, "has userinfo"
	}
	if strings.ContainsRune(auth, '%') {
		return gateURL{}, "has a percent-escape in the host"
	}
	var host, port string
	hasPort := false
	if strings.HasPrefix(auth, "[") {
		j := strings.IndexByte(auth, ']')
		if j < 0 {
			return gateURL{}, "has an unbalanced bracket"
		}
		host = auth[1:j]
		after := auth[j+1:]
		if strings.ContainsAny(host, "[]") || strings.ContainsAny(after, "[]") {
			return gateURL{}, "has a misplaced bracket"
		}
		a, err := netip.ParseAddr(host)
		if err != nil || !a.Is6() || a.Zone() != "" {
			return gateURL{}, "has a bracketed host that is not an IPv6 literal"
		}
		switch {
		case after == "":
		case strings.HasPrefix(after, ":"):
			port, hasPort = after[1:], true
		default:
			return gateURL{}, "has text after the IPv6 literal"
		}
	} else {
		if strings.ContainsAny(auth, "[]") {
			return gateURL{}, "has a bracket outside an IPv6 literal"
		}
		if strings.Count(auth, ":") > 1 {
			return gateURL{}, "has more than one ':' in the host"
		}
		host = auth
		if c := strings.IndexByte(auth, ':'); c >= 0 {
			host, port, hasPort = auth[:c], auth[c+1:], true
		}
		for i := 0; i < len(host); i++ {
			c := host[i]
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '-' || c == '_') {
				return gateURL{}, "has a character outside [A-Za-z0-9.-_] in the host"
			}
		}
	}
	if host == "" {
		return gateURL{}, "has no host"
	}
	g := gateURL{scheme: scheme, host: strings.ToLower(host), port: -1}
	if hasPort {
		if port == "" || len(port) > 5 {
			return gateURL{}, "has an empty or overlong port"
		}
		for i := 0; i < len(port); i++ {
			if port[i] < '0' || port[i] > '9' {
				return gateURL{}, "has a non-numeric port"
			}
		}
		n, err := strconv.Atoi(port)
		if err != nil || n > 65535 {
			return gateURL{}, "has a port out of range"
		}
		g.port = n
	}
	return g, ""
}

// URLAllowed reports whether raw passes the MODEL_URL_ALLOWLIST gate under
// rule (see the file comment). Fail closed: an empty list, an unparseable
// URL or one that no well-formed entry names is refused.
func URLAllowed(raw string, allowlist []string, rule PortRule) bool {
	if len(allowlist) == 0 {
		return false
	}
	u, prob := parseGateURL(raw)
	if prob != "" {
		return false
	}
	for _, entry := range allowlist {
		p, prob := parseGateURL(entry)
		if prob != "" {
			continue // malformed entry: skipped, never poisons the others
		}
		if u.scheme != p.scheme || u.host != p.host {
			continue
		}
		switch {
		case p.port >= 0:
			// An entry that names a port: the URL must name the same one
			// (Python's comparison of SplitResult.port; "http://h" does not
			// match "http://h:80" there either).
			if u.port == p.port {
				return true
			}
		case rule == PortlessAnyPort:
			return true
		default:
			port := u.port
			if port < 0 {
				port = defaultPort(u.scheme)
			}
			if port == defaultPort(p.scheme) {
				return true
			}
		}
	}
	return false
}

// AllowlistWarnings are the start-up warnings for an allowlist under rule:
// every malformed entry (skipped), and under PortStrict every portless entry
// (it matches only port 80/443). They name entries by position, never by
// text (an entry may carry credentials).
func AllowlistWarnings(allowlist []string, rule PortRule) []string {
	var out []string
	for i, entry := range allowlist {
		p, prob := parseGateURL(entry)
		if prob != "" {
			out = append(out, fmt.Sprintf("MODEL_URL_ALLOWLIST entry %d %s; it is ignored", i+1, prob))
			continue
		}
		if p.port < 0 && rule == PortStrict {
			out = append(out, fmt.Sprintf("MODEL_URL_ALLOWLIST entry %d (%s://%s) has no port: the Go API matches it "+
				"only on port %d (Python: any port); list host:port entries, or set MODEL_URL_ALLOWLIST_PORTLESS_ANY=true "+
				"as a migration aid", i+1, p.scheme, p.host, defaultPort(p.scheme)))
		}
	}
	return out
}

// BaseURLProblem is the check of a client base URL (the URL a request path
// such as "/v1/rerank" or "/embed" is appended to): "" when usable, else a
// short reason that never quotes the URL. A path prefix is allowed (a model
// router is often reached under one); a query or fragment is refused, since
// appending a path to it would send a different request than the one meant
// ("http://h:9200/idx/_close?x=" + "/v1/rerank").
func BaseURLProblem(raw string) string {
	if strings.ContainsAny(raw, "?#") {
		return "carries a query or fragment"
	}
	return ""
}

// APIKeysConfigured reports whether the tenant configures any API key, in
// either form: API_KEYS (plaintext) or API_KEY_DIGESTS (plan 5.4 stage B).
// It is what makes the deployment keyed rather than keyless.
func (s *Settings) APIKeysConfigured() bool {
	return !s.APIKeys.IsEmpty() || !s.APIKeyDigests.IsEmpty()
}

// ModelURLPortRule is the rule the tenant's MODEL_URL_ALLOWLIST is applied
// with: PortStrict unless MODEL_URL_ALLOWLIST_PORTLESS_ANY=true.
func (s *Settings) ModelURLPortRule() PortRule {
	if s.ModelURLAllowlistPortlessAny {
		return PortlessAnyPort
	}
	return PortStrict
}

// ModelURLAllowed is the gate for a URL taken from the model registry or a
// collection's registry entry: URLAllowed with the tenant's allowlist and
// rule.
func (s *Settings) ModelURLAllowed(raw string) bool {
	return URLAllowed(raw, s.ModelURLAllowlist, s.ModelURLPortRule())
}

// Warnings are non-fatal start-up notices about the loaded settings
// (AllowlistWarnings). The caller logs them.
func (s *Settings) Warnings() []string {
	return AllowlistWarnings(s.ModelURLAllowlist, s.ModelURLPortRule())
}
