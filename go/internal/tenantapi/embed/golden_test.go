package embed

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"strconv"
	"testing"
	"unicode/utf8"
)

type goldenFile struct {
	Cases       []map[string]any `json:"cases"`
	PolicyTable []map[string]any `json:"policy_table"`
	Finish      []struct {
		In  []json.Number `json:"in"`
		N   int           `json:"n"`
		Out []json.Number `json:"out"`
	} `json:"finish"`
	Unicode struct {
		Isspace []int                `json:"isspace"`
		Upper   [][2]json.RawMessage `json:"upper"`
	} `json:"unicode"`
}

func readGolden(t *testing.T, path string) goldenFile {
	var g goldenFile
	loadJSON(t, path, &g)
	if len(g.Cases) == 0 || len(g.PolicyTable) == 0 {
		t.Fatalf("%s: empty golden", path)
	}
	return g
}

func floats(t *testing.T, v any) []float64 {
	t.Helper()
	var out []float64
	for _, x := range v.([]any) {
		f, err := strconv.ParseFloat(string(x.(json.Number)), 64)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, f)
	}
	return out
}

func sameBits(a, b []float64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if math.Float64bits(a[i]) != math.Float64bits(b[i]) {
			return false
		}
	}
	return true
}

// TestGoldenRequests replays every case Python ran: Go must resolve the
// same policy, send the same requests (method, path, the compared headers,
// the body BYTES) and return the same vector bits or the same error.
func TestGoldenRequests(t *testing.T) {
	for set, path := range goldenSets(t) {
		g := readGolden(t, path)
		for _, c := range g.Cases {
			name := c["name"].(string)
			t.Run(set+"/"+name, func(t *testing.T) {
				rec := newRecorder(t)
				base := rec.srv.URL
				st := loadSettings(t, c["env"].(map[string]any), base)
				var p Policy
				var err error
				if spec, ok := c["spec"].(map[string]any); ok {
					p, err = ResolvePolicy(st, loadEntry(t, spec, base))
				} else {
					p, err = ResolvePolicy(st, nil)
				}
				if err != nil {
					t.Fatalf("ResolvePolicy: %v", err)
				}
				if want, ok := c["policy"].(map[string]any); ok {
					checkPolicy(t, &p, expand(want, base).(map[string]any))
				}
				rec.reset(cannedFrom(t, c["responses"]))
				cfg := ConfigFromSettings(st)
				cfg.Logger = quietLog()
				var vec []float64
				emb, err := New(p, cfg)
				if err == nil {
					vec, err = emb.EmbedQuery(context.Background(), c["query"].(string))
				}
				checkRequests(t, c, rec.requests(), base)
				if wantErr, ok := c["error"].(map[string]any); ok {
					checkError(t, err, wantErr, base)
					return
				}
				if err != nil {
					t.Fatalf("EmbedQuery: %v", err)
				}
				if want := floats(t, c["vector"]); !sameBits(vec, want) {
					t.Fatalf("vector %v, Python %v", vec, want)
				}
			})
		}
	}
}

func checkRequests(t *testing.T, c map[string]any, got []recorded, base string) {
	t.Helper()
	want := c["requests"].([]any)
	if len(got) != len(want) {
		t.Fatalf("%d requests, Python sent %d: %+v", len(got), len(want), got)
	}
	keyOrderOnly, _ := c["key_order_only"].(bool)
	for i, w := range want {
		wm := w.(map[string]any)
		g := got[i]
		if g.Method != wm["method"] || g.Path != wm["path"] {
			t.Errorf("request %d: %s %s, Python %s %s", i, g.Method, g.Path, wm["method"], wm["path"])
		}
		wh := map[string]string{}
		for k, v := range wm["headers"].(map[string]any) {
			wh[k] = v.(string)
		}
		if !reflect.DeepEqual(g.Headers, wh) {
			t.Errorf("request %d headers %v, Python %v", i, g.Headers, wh)
		}
		wb := wm["body"].(string)
		if keyOrderOnly {
			if g.Body == wb {
				t.Errorf("request %d: expected a key-order difference, bodies are equal (update the case note)", i)
			}
			if canonicalJSON(t, g.Body) != canonicalJSON(t, wb) {
				t.Errorf("request %d body (modulo key order)\n go: %s\n py: %s", i, g.Body, wb)
			}
		} else if g.Body != wb {
			t.Errorf("request %d body\n go: %s\n py: %s", i, g.Body, wb)
		}
	}
}

func checkError(t *testing.T, err error, want map[string]any, base string) {
	t.Helper()
	if err == nil {
		t.Fatalf("no error; Python raised %v", want)
	}
	class := want["class"].(string)
	msg := expand(want["message"], base).(string)
	var ee *Error
	var de *DimensionError
	switch class {
	case "HTTPStatusError":
		if !errors.As(err, &ee) || ee.Kind != KindStatus {
			t.Fatalf("got %v, Python %s", err, msg)
		}
	case "RuntimeError":
		if !errors.As(err, &ee) || ee.Kind != KindAllFailed || err.Error() != msg {
			t.Fatalf("got %q, Python %q", err, msg)
		}
	case "EmbeddingDimensionError":
		if !errors.As(err, &de) || !de.OutputDim || err.Error() != msg {
			t.Fatalf("got %q, Python %q", err, msg)
		}
	case "ValueError":
		if !IsConfig(err) || err.Error() != msg {
			t.Fatalf("got %q, Python %q", err, msg)
		}
	default:
		t.Fatalf("unmapped Python error class %s", class)
	}
}

func jsonEq(t *testing.T, a any, b any) bool {
	t.Helper()
	x, err1 := appendPyValue(nil, a)
	y, err2 := appendPyValue(nil, b)
	return err1 == nil && err2 == nil && string(x) == string(y)
}

func checkPolicy(t *testing.T, p *Policy, want map[string]any) {
	t.Helper()
	var wantNorm []any
	if n, ok := want["normalize"].([]any); ok {
		wantNorm = n
	}
	gotNorm := make([]any, len(p.Normalize))
	for i, s := range p.Normalize {
		gotNorm[i] = s
	}
	maxChars, _ := want["max_chars"].(json.Number).Int64()
	outDim, _ := want["output_dim"].(json.Number).Int64()
	var qe any
	if p.QueryExtraBody != nil {
		qe = p.QueryExtraBody
	}
	if !jsonEq(t, p.ExtraBody, want["extra_body"]) || !jsonEq(t, qe, want["query_extra_body"]) ||
		!jsonEq(t, gotNorm, wantNorm) || p.MaxChars != int(maxChars) || p.Overflow != want["overflow"] ||
		p.QueryPrefix != want["query_prefix"] || p.PassagePrefix != want["passage_prefix"] ||
		p.OutputDim != int(outDim) {
		t.Fatalf("policy %+v\nPython %v", *p, want)
	}
	for role, key := range map[Role]string{RoleQuery: "body_for_query", RolePassage: "body_for_passage"} {
		w := want[key]
		got := p.BodyFor(role)
		if w == nil {
			// Python: None = "send the client's own extra body".
			if !jsonEq(t, fieldsMap(got), want["extra_body"]) {
				t.Fatalf("%s body %v, Python sends the extra body %v", role, got, want["extra_body"])
			}
			continue
		}
		if !jsonEq(t, fieldsMap(got), w) {
			t.Fatalf("%s body %v, Python %v", role, got, w)
		}
	}
}

func fieldsMap(fs []orderedField) map[string]any {
	m := map[string]any{}
	for _, f := range fs {
		m[f.key] = f.val
	}
	return m
}

// TestGoldenPolicyTable: every (tenant settings, collection spec) pair of
// the generator's matrix resolves to Python's policy, and measures,
// guards and prepares text as Python does.
func TestGoldenPolicyTable(t *testing.T) {
	for set, path := range goldenSets(t) {
		g := readGolden(t, path)
		for _, row := range g.PolicyTable {
			name := set + "/" + row["env_name"].(string) + "/" + row["spec_name"].(string)
			t.Run(name, func(t *testing.T) {
				const base = "http://127.0.0.1:1"
				st := loadSettings(t, row["env"].(map[string]any), base)
				var p Policy
				var err error
				if spec, ok := row["spec"].(map[string]any); ok {
					p, err = ResolvePolicy(st, loadEntry(t, spec, base))
				} else {
					p, err = ResolvePolicy(st, nil)
				}
				if we, ok := row["error"].(map[string]any); ok {
					if err == nil || err.Error() != we["message"] {
						t.Fatalf("err %v, Python %v", err, we["message"])
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				checkPolicy(t, &p, row["policy"].(map[string]any))
				for _, m := range row["measure"].([]any) {
					mm := m.(map[string]any)
					text := mm["text"].(string)
					q, _ := mm["query"].(json.Number).Int64()
					ps, _ := mm["passage"].(json.Number).Int64()
					if p.Measure(text, RoleQuery) != int(q) || p.Measure(text, RolePassage) != int(ps) {
						t.Errorf("measure %q: %d/%d, Python %d/%d", text, p.Measure(text, RoleQuery), p.Measure(text, RolePassage), q, ps)
					}
					n, over := p.OverLimit(text, RoleQuery)
					if w, ok := mm["over_query"].(json.Number); ok {
						wi, _ := w.Int64()
						if !over || n != int(wi) {
							t.Errorf("over_limit %q: %d %v, Python %d", text, n, over, wi)
						}
					} else if over {
						t.Errorf("over_limit %q: %d, Python None", text, n)
					}
					if got := p.Prepared(text, RoleQuery); got != mm["prepared_query"] {
						t.Errorf("prepared %q: %q, Python %q", text, got, mm["prepared_query"])
					}
				}
			})
		}
	}
}

// TestGoldenFinishVectors: the output-dimension cut is bit-identical to
// Python's slice_and_normalize (sum of squares, sqrt and division in the
// same order and precision).
func TestGoldenFinishVectors(t *testing.T) {
	for set, path := range goldenSets(t) {
		g := readGolden(t, path)
		for i, row := range g.Finish {
			in := make([]float64, len(row.In))
			for j, x := range row.In {
				in[j], _ = strconv.ParseFloat(string(x), 64)
			}
			want := make([]float64, len(row.Out))
			for j, x := range row.Out {
				want[j], _ = strconv.ParseFloat(string(x), 64)
			}
			got, err := SliceAndNormalize(in, row.N)
			if err != nil || !sameBits(got, want) {
				t.Errorf("%s row %d (dim %d -> %d): bits differ (err %v)", set, i, len(in), row.N, err)
			}
		}
	}
}

// TestUnicodeTablesMatchPython: Go's whitespace and upper-case rules equal
// Python's str.isspace and str.upper on every code point.
func TestUnicodeTablesMatchPython(t *testing.T) {
	g := readGolden(t, "testdata/golden.json")
	space := map[rune]bool{}
	for _, c := range g.Unicode.Isspace {
		space[rune(c)] = true
	}
	upper := map[rune]string{}
	for _, p := range g.Unicode.Upper {
		var cp int
		var s string
		json.Unmarshal(p[0], &cp)
		json.Unmarshal(p[1], &s)
		upper[rune(cp)] = s
	}
	bad := 0
	for r := rune(0); r <= utf8.MaxRune; r++ {
		if r >= 0xD800 && r <= 0xDFFF {
			continue
		}
		if pyIsSpace(r) != space[r] {
			t.Errorf("isspace(U+%04X): go %v, python %v", r, pyIsSpace(r), space[r])
			bad++
		}
		want, ok := upper[r]
		if !ok {
			want = string(r)
		}
		if got := NormalizeText(string(r), []string{OpUppercase}); got != want {
			t.Errorf("upper(U+%04X): go %q, python %q", r, got, want)
			bad++
		}
		if bad > 20 {
			t.Fatal("too many differences")
		}
	}
}
