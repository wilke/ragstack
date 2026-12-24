package app

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
)

// The reasons a golden case may differ from the Python answer.
const (
	// The request decoder (tenantapi/wire) types strictly where pydantic's
	// lax mode coerces: Python serves the request, Go answers 422.
	diffLaxCoercion = "wire: Python coerces the value and serves the request (200); Go refuses it (422)"
	// Both refuse with a 422 at the same location; the entry's type and
	// message differ (pydantic names the parse failure, lists every element
	// and every field; the Go decoder reports the first error per body).
	diffValidationText = "wire: both 422; pydantic's error type/message/count differ from the Go decoder's"
	// Go authorizes every collection of a request before it consults the
	// lifecycle gate for any; Python resolves them one at a time.
	diffGateOrder = "order: Python answers the first collection's lifecycle state (503); Go the later collection's 404, since every collection is authorized before any is gated"
	// A NaN literal in the body: Python fails while writing its own 422.
	diffNaN = "Python answers 500 to a NaN literal in the body; Go 422"
)

// knownDifferences are the golden cases where the Go answer is NOT the
// Python one, beyond the echo rule below. The test fails when a listed case
// agrees (the entry is stale) and when an unlisted case differs.
var knownDifferences = map[string]string{
	"multi/alice/dorm+solo/bm25":   diffGateOrder,
	"multi/alice/dorm+solo/hybrid": diffGateOrder,

	"validate/top_k-str":       diffLaxCoercion, // "5"
	"validate/top_k-float-int": diffLaxCoercion, // 2.0
	"validate/top_k-bool":      diffLaxCoercion, // true
	"validate/cw-str":          diffLaxCoercion, // "1"
	"validate/rerank-str":      diffLaxCoercion, // "yes"
	"validate/rerank-int":      diffLaxCoercion, // 1
	"raw/exp":                  diffLaxCoercion, // 1e1
	"raw/bom":                  diffLaxCoercion, // a byte order mark before the object

	"validate/top_k-float":      diffValidationText,
	"validate/top_k-strx":       diffValidationText,
	"validate/glossary-str":     diffValidationText,
	"validate/use_graph-str":    diffValidationText,
	"validate/mode-null":        diffValidationText,
	"validate/collections-ints": diffValidationText,
	"validate/several":          diffValidationText,
	"validate/body-null":        diffValidationText,
	"raw/big-int":               diffValidationText,
	"raw/empty":                 diffValidationText,
	"raw/garbage":               diffValidationText,
	"raw/trailing":              diffValidationText,

	"raw/nan": diffNaN,
}

// TestReadGolden replays every case the Python routes answered
// (testdata/gen_read_golden.py) against the Go handlers over the same
// registry and ACL databases and the same store contents, and compares the
// status, the Retry-After and Content-Type headers and the body, byte for
// byte after JSON normalisation.
//
// One difference is a rule and not a list: the entries of a 422 body carry
// no "input" and no "ctx" member in Go (the decoder does not echo the
// request back). Such a case must agree once those two members are removed
// from the Python body.
func TestReadGolden(t *testing.T) {
	a := newReadApp(t, nil, nil)
	var exact, echo, listed int
	var unexpected []string
	seen := map[string]bool{}
	byStatus := map[string]int{}
	for _, c := range a.g.Cases {
		who := ""
		if c.Who != nil {
			who = *c.Who
		}
		rec := a.do(c.Method, c.Path, who, c.ContentType, nil)
		if c.Body != nil {
			rec = a.do(c.Method, c.Path, who, c.ContentType, strings.NewReader(*c.Body))
		}
		got := normalise(t, rec.Body.Bytes())
		same := func(want string) []string {
			var diffs []string
			if rec.Code != c.Status {
				diffs = append(diffs, "status")
			}
			if rec.Header().Get("Retry-After") != c.Headers["retry-after"] {
				diffs = append(diffs, "retry-after")
			}
			if rec.Header().Get("Content-Type") != c.Headers["content-type"] {
				diffs = append(diffs, "content-type")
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
		_, known := knownDifferences[c.Name]
		seen[c.Name] = true
		switch {
		case len(diffs) == 0 && known:
			t.Errorf("%s: listed as a known difference and agrees", c.Name)
		case len(diffs) == 0 && viaEcho:
			echo++
		case len(diffs) == 0:
			exact++
			byStatus[fmt.Sprint(c.Status)]++
		case known:
			listed++
		default:
			unexpected = append(unexpected, fmt.Sprintf("%s %v\n   python %d %s\n   go     %d %s",
				c.Name, diffs, c.Status, clip(want), rec.Code, clip(got)))
		}
	}
	for name := range knownDifferences {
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
	t.Logf("golden: %d cases; %d identical %v; %d identical but for the 422 input/ctx echo; %d listed differences",
		len(a.g.Cases), exact, byStatus, echo, listed)
}

// stripEcho is a Python 422 body without the "input" and "ctx" members of
// its detail entries.
func stripEcho(t testing.TB, raw []byte) string {
	var v map[string]any
	if json.Unmarshal(raw, &v) != nil {
		return normalise(t, raw)
	}
	if list, ok := v["detail"].([]any); ok {
		for _, e := range list {
			if m, ok := e.(map[string]any); ok {
				delete(m, "input")
				delete(m, "ctx")
			}
		}
	}
	b, _ := json.Marshal(v)
	return normalise(t, b)
}

func clip(s string) string {
	if len(s) > 300 {
		return s[:300] + "..."
	}
	return s
}
