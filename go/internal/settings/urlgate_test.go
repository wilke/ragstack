package settings

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func TestURLGateRules(t *testing.T) {
	allow := []string{"http://localhost", "http://127.0.0.1:8000", "https://router.example"}
	for _, c := range []struct {
		url           string
		strict, anyOK bool
	}{
		{"http://localhost/v1", true, true},
		{"http://localhost:80/v1", true, true},
		{"http://LOCALHOST/v1", true, true},       // ASCII lower-casing
		{"HTTP://localhost/v1", true, true},       // scheme lower-cased
		{"http://localhost:9005/v1", false, true}, // the portless rule
		{"http://localhost:6333", false, true},
		{"http://localhost.evil.com", false, false},
		{"https://localhost", false, false},
		{"http://127.0.0.1:8000/x", true, true},
		{"http://127.0.0.1:8001/x", false, false},
		{"http://127.0.0.1/x", false, false}, // the entry pins a port
		{"http://127.0.0.1:80/x", false, false},
		{"https://router.example/v1", true, true},
		{"https://router.example:443/v1", true, true},
		{"https://router.example:8443/v1", false, true},
		{"localhost:8000", false, false},
		{"http://localhost:99999", false, false},
		{"http://localhost:", false, false},
		{"http://localhost:abc", false, false},
		{"", false, false},
		// userinfo, fragments, escapes, whitespace, non-ASCII: always refused.
		{"http://u:p@localhost/v1", false, false},
		{"http://@localhost/v1", false, false},
		{"http://localhost/v1#frag", false, false},
		{"http://local%68ost/", false, false},
		{" http://localhost/", false, false},
		{"http://localhost/ x", false, false},
		{"http://lоcalhost/", false, false},
		{"ftp://localhost/", false, false},
	} {
		if got := URLAllowed(c.url, allow, PortStrict); got != c.strict {
			t.Errorf("strict URLAllowed(%q) = %v, want %v", c.url, got, c.strict)
		}
		if got := URLAllowed(c.url, allow, PortlessAnyPort); got != c.anyOK {
			t.Errorf("portless-any URLAllowed(%q) = %v, want %v", c.url, got, c.anyOK)
		}
	}
	if URLAllowed("http://localhost", nil, PortlessAnyPort) || URLAllowed("http://localhost", []string{}, PortStrict) {
		t.Error("an empty allowlist permits nothing")
	}
}

// Review finding 3: a bracketed host that is not an IPv6 literal, and
// brackets outside one, are refused under every rule.
func TestURLGateBrackets(t *testing.T) {
	allow := []string{"http://127.0.0.1", "http://localhost", "http://evil.com", "http://[::1]"}
	for _, u := range []string{
		"http://[127.0.0.1]", "http://[localhost]", "http://evil.com[::1]:80", "http://[::1", "http://::1]/",
		"http://[::1]x", "http://[::1]:80]", "http://[[::1]]", "http://[fe80::1%25eth0]",
	} {
		for _, rule := range []PortRule{PortStrict, PortlessAnyPort} {
			if URLAllowed(u, allow, rule) {
				t.Errorf("%s: URLAllowed(%q) = true", rule, u)
			}
		}
	}
	if !URLAllowed("http://[::1]/v1", allow, PortStrict) || !URLAllowed("http://[::1]:6333", allow, PortlessAnyPort) {
		t.Error("a real IPv6 literal must still match")
	}
	if URLAllowed("http://[::1]:6333", allow, PortStrict) {
		t.Error("strict: [::1]:6333 against a portless entry")
	}
}

// A malformed entry is skipped and does not poison the others (Python's
// behaviour on ["http://bad:port", "http://ok"]); it is reported by
// position, never by text.
func TestURLGateMalformedEntry(t *testing.T) {
	for _, al := range [][]string{{"http://bad:port", "http://ok"}, {"http://ok", "http://bad:port"},
		{"http://u:SECRETPW@x", "http://ok"}, {"http://[127.0.0.1]", "http://ok"}} {
		if !URLAllowed("http://ok/x", al, PortStrict) || !URLAllowed("http://ok:81/x", al, PortlessAnyPort) {
			t.Errorf("%q: the well-formed entry must still match", al)
		}
		w := AllowlistWarnings(al, PortStrict)
		if len(w) != 2 || !strings.Contains(w[0]+w[1], "is ignored") {
			t.Errorf("%q: warnings %q", al, w)
		}
		for _, s := range w {
			if strings.Contains(s, "SECRETPW") || strings.Contains(s, "bad:port") {
				t.Errorf("warning quotes the entry: %q", s)
			}
		}
	}
	if w := AllowlistWarnings([]string{"http://h:1"}, PortStrict); len(w) != 0 {
		t.Errorf("a host:port entry: %q", w)
	}
	if w := AllowlistWarnings([]string{"http://h"}, PortlessAnyPort); len(w) != 0 {
		t.Errorf("portless entry under portless-any: %q", w)
	}
}

func TestModelURLPortRuleSetting(t *testing.T) {
	s := mustLoad(t, map[string]string{"MODEL_URL_ALLOWLIST": "http://localhost"})
	if s.ModelURLPortRule() != PortStrict || s.ModelURLAllowed("http://localhost:6333") || !s.ModelURLAllowed("http://localhost/x") {
		t.Error("default must be strict")
	}
	if len(s.Warnings()) != 1 {
		t.Errorf("warnings %q", s.Warnings())
	}
	s = mustLoad(t, map[string]string{"MODEL_URL_ALLOWLIST": "http://localhost", "MODEL_URL_ALLOWLIST_PORTLESS_ANY": "true"})
	if s.ModelURLPortRule() != PortlessAnyPort || !s.ModelURLAllowed("http://localhost:6333") {
		t.Error("MODEL_URL_ALLOWLIST_PORTLESS_ANY=true must restore Python's rule")
	}
	if _, probs := Load(map[string]string{"MODEL_URL_ALLOWLIST_PORTLESS_ANY": "maybe"}); len(probs) == 0 {
		t.Error("a non-bool must be refused")
	}
	// RERANKER_BASE_URL (the tenant's own setting) keeps Python's port rule
	// at load, so the symmetric-refusal table holds.
	if _, probs := Load(map[string]string{"RERANKER_PROVIDER": "vllm", "RERANKER_BASE_URL": "http://localhost:9000",
		"RERANKER_MODEL": "m", "MODEL_URL_ALLOWLIST": "http://localhost"}); len(probs) != 0 {
		t.Errorf("RERANKER_BASE_URL on a portless entry: %v", probs)
	}
}

// BaseURLProblem refuses a query or fragment and allows a path prefix.
func TestBaseURLProblem(t *testing.T) {
	for u, bad := range map[string]bool{
		"http://h:1": false, "http://h:1/router/": false, "http://h:1/a?x=": true,
		"http://h:9200/other_index/_close?x=": true, "http://h:1/#": true,
	} {
		if (BaseURLProblem(u) != "") != bad {
			t.Errorf("BaseURLProblem(%q) = %q", u, BaseURLProblem(u))
		}
	}
}

type allowlistTable struct {
	Allowlists [][]string `json:"allowlists"`
	URLs       []string   `json:"urls"`
	Py         string     `json:"py"`
	PySkip     string     `json:"py_skip"`
}

// goStricterClasses are the ONLY reasons Go may refuse a pair Python
// allows, in portless-any mode (strict mode adds the port rule):
//
//   - the URL has userinfo ("http://u:p@localhost:9005");
//   - the URL has a fragment ("http://localhost#f");
//   - the URL has a misplaced bracket or a bracketed non-IPv6 host;
//   - the URL host has a character outside [A-Za-z0-9.-_] (or a %-escape);
//   - the URL is not plain ASCII or holds whitespace/control characters
//     (urlsplit strips or ignores some of them);
//   - the URL has an empty port ("http://h:");
//   - net/url refuses the URL ("http://evil.com\\@localhost", which
//     urlsplit reads as host "localhost");
//   - the URL scheme is not http/https ("ftp://localhost" vs an ftp entry);
//   - the only entry that matches is itself malformed under Go's parser
//     (userinfo in the entry, a bracketed IPv4 entry, a portless "localhost"
//     entry without a scheme).
var goStricterClasses = map[string]bool{
	"has userinfo": true, "has a fragment": true, "has a misplaced bracket": true,
	"has a bracketed host that is not an IPv6 literal": true, "has a bracket outside an IPv6 literal": true,
	"has an unbalanced bracket": true, "has text after the IPv6 literal": true,
	"has a character outside [A-Za-z0-9.-_] in the host": true, "has a percent-escape in the host": true,
	"contains whitespace, control or non-ASCII characters": true, "has an empty or overlong port": true,
	"scheme is not http or https": true, "matching entry malformed": true, "is not a valid URL": true,
}

func loadAllowlistTable(t *testing.T) allowlistTable {
	t.Helper()
	path := filepath.Join("testdata", "allowlist_diff.json")
	// Regenerate from Python when an interpreter with ragstack is available,
	// so the committed copy cannot drift from config.url_allowed.
	if py := os.Getenv("RAGSTACK_PYTHON"); py != "" {
		out := filepath.Join(t.TempDir(), "allowlist.json")
		cmd := exec.Command(py, filepath.Join("testdata", "gen_allowlist.py"), out)
		cmd.Env = append(os.Environ(), "PYTHONPATH="+filepath.Join("..", "..", "..", "python"))
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Logf("generator unavailable (%v): %s; using the committed table", err, b)
		} else {
			path = out
		}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var tab allowlistTable
	if err := json.Unmarshal(b, &tab); err != nil {
		t.Fatal(err)
	}
	if len(tab.Py) != len(tab.Allowlists)*len(tab.URLs) || len(tab.PySkip) != len(tab.Py) || len(tab.Py) < 2000 {
		t.Fatalf("table has %d verdicts for %d x %d", len(tab.Py), len(tab.Allowlists), len(tab.URLs))
	}
	return tab
}

// TestAllowlistDifferential holds the gate to Python's url_allowed over a
// few thousand generated pairs: in portless-any mode Go never allows what
// Python refuses, and refuses more only for goStricterClasses; in strict
// mode Go refuses every pair whose URL port no matching entry names.
//
// "What Python refuses" is py_skip: Python's verdict with the entries
// Python cannot parse removed. Python's url_allowed refuses EVERY url once
// it reaches an entry whose urlsplit raises (["http://[127.0.0.1]",
// "http://localhost"] refuses "http://localhost"); Go skips the malformed
// entry with a start-up warning, so it allows what the well-formed entries
// allow. Those pairs are counted (poisoned=) and are the only ones where Go
// allows and the raw Python verdict refuses.
func TestAllowlistDifferential(t *testing.T) {
	tab := loadAllowlistTable(t)
	classes := map[string]int{}
	pyAllowed, goAny, goStrict, poisoned := 0, 0, 0, 0
	for i, al := range tab.Allowlists {
		for j, u := range tab.URLs {
			k := i*len(tab.URLs) + j
			rawPy, py := tab.Py[k] == 'T', tab.PySkip[k] == 'T'
			if rawPy && !py {
				t.Errorf("py_skip refuses what raw Python allows: %q %q", u, al)
			}
			anyOK := URLAllowed(u, al, PortlessAnyPort)
			strict := URLAllowed(u, al, PortStrict)
			if py {
				pyAllowed++
			}
			if anyOK {
				goAny++
			}
			if strict {
				goStrict++
			}
			if anyOK && !py {
				t.Errorf("portless-any allows what Python refuses: %q %q", u, al)
			}
			if anyOK && !rawPy {
				poisoned++
			}
			if strict && !anyOK {
				t.Errorf("strict allows what portless-any refuses: %q %q", u, al)
			}
			if py && !anyOK {
				class := "matching entry malformed"
				if _, prob := parseGateURL(u); prob != "" {
					class = prob
				}
				classes[class]++
				if !goStricterClasses[class] {
					t.Errorf("Go refuses %q %q for an unlisted reason %q", u, al, class)
				}
			}
			if strict {
				g, _ := parseGateURL(u)
				port := g.port
				if port < 0 {
					port = defaultPort(g.scheme)
				}
				named := false
				for _, e := range al {
					p, prob := parseGateURL(e)
					if prob != "" || p.scheme != g.scheme || p.host != g.host {
						continue
					}
					pp := p.port
					if pp < 0 {
						pp = defaultPort(p.scheme)
					}
					named = named || pp == port
				}
				if !named {
					t.Errorf("strict allows %q whose port no entry of %q names", u, al)
				}
			}
		}
	}
	var names []string
	for c, n := range classes {
		names = append(names, c+"="+itoa(n))
	}
	sort.Strings(names)
	t.Logf("pairs=%d python-allowed=%d go-portless-any=%d go-strict=%d poisoned=%d; Go-stricter classes: %s",
		len(tab.Py), pyAllowed, goAny, goStrict, poisoned, strings.Join(names, ", "))
	if goStrict == 0 || goAny == goStrict {
		t.Errorf("the table does not exercise the port rule (any=%d strict=%d)", goAny, goStrict)
	}
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}
