package app

import (
	"fmt"
	"sort"
	"strings"
	"testing"
)

// listingDifferences are the golden cases where the Go answer is NOT the
// Python one, beyond the 422 echo rule of TestReadGolden. The test fails
// when a listed case agrees (the entry is stale) and when an unlisted case
// differs.
var listingDifferences = map[string]string{
	// /v1/ingest/a%2Fb with a disabled service account's key: Starlette
	// routes before it authenticates and has no route for the decoded path
	// (404 Not Found); chi routes the escaped segment, authenticates first
	// (401), and answers the same 404 to a caller who gets past it. Neither
	// answer names a job.
	"ingest-odd/svcoff/3": "routing before authentication: Python 404 Not Found, Go 401",
}

// TestListingsGolden replays every case the Python listing routes answered
// (testdata/gen_listings_golden.py) against the Go handlers over the same
// registry, ACL and job databases, the same manifests and the same store
// contents, and compares the status, the Retry-After, Content-Type and
// X-Next-Cursor headers and the body after JSON normalisation.
func TestListingsGolden(t *testing.T) {
	a := newListApp(t, nil)
	var exact, echo, listed int
	var unexpected []string
	seen := map[string]bool{}
	byRoute := map[string]int{}
	for _, c := range a.g.Cases {
		who := ""
		if c.Who != nil {
			who = *c.Who
		}
		rec := a.get(c.Path, who)
		got := normalise(t, rec.Body.Bytes())
		same := func(want string) []string {
			var diffs []string
			if rec.Code != c.Status {
				diffs = append(diffs, "status")
			}
			for _, h := range []string{"Retry-After", "Content-Type", "X-Next-Cursor"} {
				if rec.Header().Get(h) != c.Headers[strings.ToLower(h)] {
					diffs = append(diffs, strings.ToLower(h))
				}
			}
			if got != want {
				diffs = append(diffs, "body")
			}
			return diffs
		}
		want := normalise(t, c.Response)
		diffs := same(want)
		viaEcho := false
		if len(diffs) > 0 && c.Status == 422 {
			if d := same(stripEcho(t, c.Response)); len(d) == 0 {
				diffs, viaEcho = nil, true
			}
		}
		_, known := listingDifferences[c.Name]
		seen[c.Name] = true
		switch {
		case len(diffs) == 0 && known:
			t.Errorf("%s: listed as a known difference and agrees", c.Name)
		case len(diffs) == 0 && viaEcho:
			echo++
		case len(diffs) == 0:
			exact++
			byRoute[strings.SplitN(c.Name, "/", 2)[0]]++
		case known:
			listed++
		default:
			unexpected = append(unexpected, fmt.Sprintf("%s %v\n   python %d %v %s\n   go     %d %v %s",
				c.Name, diffs, c.Status, c.Headers, clip(want), rec.Code, rec.Header(), clip(got)))
		}
	}
	for name := range listingDifferences {
		if !seen[name] {
			t.Errorf("known difference %q names no case", name)
		}
	}
	sort.Strings(unexpected)
	for i, u := range unexpected {
		if i == 40 {
			t.Errorf("... and %d more", len(unexpected)-i)
			break
		}
		t.Error(u)
	}
	t.Logf("listings golden: %d cases; %d identical %v; %d identical but for the 422 input/ctx echo; %d listed differences",
		len(a.g.Cases), exact, byRoute, echo, listed)
}
