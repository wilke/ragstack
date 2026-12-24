package rerank

import (
	"strconv"
	"strings"
)

// PortRule decides what an allowlist entry WITHOUT a port matches.
type PortRule int

const (
	// PortlessMatchesAnyPort is Python's rule (config.py:30-57, url_allowed:
	// "An allowlist entry with no explicit port permits any port on that
	// host", the `if p.port is not None` test at config.py:53). KNOWN
	// WEAKNESS: with the default MODEL_URL_ALLOWLIST
	// ["http://localhost", "http://127.0.0.1"], a registered model may point
	// at ANY loopback port — Qdrant :6333, Elasticsearch :9200, another
	// tenant's API, the ctl — and the vLLM client then sends
	// RERANKER_API_KEY to it as a Bearer token, and every reranker client
	// POSTs the query and the candidate passages there.
	PortlessMatchesAnyPort PortRule = iota
	// PortlessMatchesDefaultPort: an entry without a port matches only the
	// scheme's default port (http 80, https 443); every other port must be
	// listed explicitly. Not Python's behaviour.
	PortlessMatchesDefaultPort
)

// DefaultPortRule is the rule every registry-entry reranker is checked
// with. It is Python's (parity) until the owner decides otherwise; the
// stricter rule is this one line.
const DefaultPortRule = PortlessMatchesAnyPort

// URLAllowed is config.url_allowed (the MODEL_URL_ALLOWLIST SSRF gate) on
// Python's urlsplit semantics, with the port rule for portless entries
// selectable. Fail closed: an empty list allows nothing; a URL without
// scheme or host, or with a malformed port, is refused. Entries are tried in
// order; an entry whose scheme or host differs is skipped WITHOUT reading
// its port, and a malformed port on an entry whose scheme and host match
// refuses the whole check (Python's ValueError), exactly as in Python.
func URLAllowed(raw string, allowlist []string, rule PortRule) bool {
	if len(allowlist) == 0 {
		return false
	}
	u, ok := pyURLSplit(raw)
	if !ok || u.scheme == "" || u.host == "" {
		return false
	}
	uPort, ok := u.portNumber()
	if !ok {
		return false
	}
	for _, prefix := range allowlist {
		p, ok := pyURLSplit(prefix)
		if !ok {
			return false
		}
		if u.scheme != p.scheme || u.host != p.host {
			continue
		}
		pPort, ok := p.portNumber()
		if !ok {
			return false
		}
		switch {
		case pPort >= 0:
			if uPort != pPort {
				continue
			}
		case rule == PortlessMatchesDefaultPort:
			if effectivePort(u.scheme, uPort) != effectivePort(p.scheme, -1) || effectivePort(p.scheme, -1) < 0 {
				continue
			}
		}
		return true
	}
	return false
}

func effectivePort(scheme string, port int) int {
	if port >= 0 {
		return port
	}
	switch scheme {
	case "http":
		return 80
	case "https":
		return 443
	}
	return -1
}

type splitURL struct {
	scheme, host string
	port         string // raw text after the host's ':'; "" = none
}

// portNumber is SplitResult.port: -1 when absent; ok=false when it is not
// ASCII digits or out of 0..65535 (Python raises ValueError).
func (s splitURL) portNumber() (int, bool) {
	if s.port == "" {
		return -1, true
	}
	for i := 0; i < len(s.port); i++ {
		if s.port[i] < '0' || s.port[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s.port)
	if err != nil || n > 65535 {
		return 0, false
	}
	return n, true
}

const schemeChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789+-."

// pyURLSplit is the part of urllib.parse.urlsplit that url_allowed reads:
// scheme (lower-cased), hostname (lower-cased, brackets removed) and the raw
// port text. ok=false where urlsplit raises (unbalanced IPv6 brackets).
func pyURLSplit(url string) (splitURL, bool) {
	url = strings.TrimLeft(url, "\x00\x01\x02\x03\x04\x05\x06\x07\x08\t\n\v\f\r\x0e\x0f\x10\x11\x12\x13\x14\x15\x16\x17\x18\x19\x1a\x1b\x1c\x1d\x1e\x1f ")
	url = strings.NewReplacer("\t", "", "\r", "", "\n", "").Replace(url)
	var s splitURL
	if i := strings.IndexByte(url, ':'); i > 0 {
		c := url[0]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			valid := true
			for j := 0; j < i; j++ {
				if !strings.ContainsRune(schemeChars, rune(url[j])) {
					valid = false
					break
				}
			}
			if valid {
				s.scheme = strings.ToLower(url[:i])
				url = url[i+1:]
			}
		}
	}
	if !strings.HasPrefix(url, "//") {
		return s, true
	}
	rest := url[2:]
	end := len(rest)
	for _, c := range "/?#" {
		if k := strings.IndexRune(rest, c); k >= 0 && k < end {
			end = k
		}
	}
	netloc := rest[:end]
	if strings.Contains(netloc, "[") != strings.Contains(netloc, "]") {
		return s, false
	}
	hostinfo := netloc
	if k := strings.LastIndexByte(netloc, '@'); k >= 0 {
		hostinfo = netloc[k+1:]
	}
	var host, port string
	if k := strings.IndexByte(hostinfo, '['); k >= 0 {
		bracketed := hostinfo[k+1:]
		if j := strings.IndexByte(bracketed, ']'); j >= 0 {
			host = bracketed[:j]
			after := bracketed[j+1:]
			if c := strings.IndexByte(after, ':'); c >= 0 {
				port = after[c+1:]
			}
		} else {
			host = bracketed
		}
	} else if c := strings.IndexByte(hostinfo, ':'); c >= 0 {
		host, port = hostinfo[:c], hostinfo[c+1:]
	} else {
		host = hostinfo
	}
	s.host = strings.ToLower(host)
	s.port = port
	return s, true
}
