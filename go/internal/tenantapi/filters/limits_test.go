package filters

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"
)

func wantUnparseable(t *testing.T, what string, err error) {
	t.Helper()
	var fe *Error
	if !errors.As(err, &fe) || fe.Kind != Unparseable || fe.Status() != 400 ||
		fe.Key != "" || fe.Error() != "There was an error parsing the body" {
		t.Fatalf("%s: want the parse 400, got %v", what, err)
	}
}

// Finding 1: an integer literal above MaxIntDigits digits is refused before
// any big-number conversion, in Parse and in FromMap, fast.
func TestHugeIntegerRefusedFast(t *testing.T) {
	// 2 MiB of digits: ~1 ms without the race detector, ~20 ms with it
	huge := strings.Repeat("7", 2<<20)
	for name, raw := range map[string]string{
		"scalar":      `{"x":` + huge + `}`,
		"negative":    `{"x":-` + huge + `}`,
		"list":        `{"x":[1,` + huge + `]}`,
		"in-object":   `{"x":{"a":` + huge + `}}`,
		"after-a-bad": `{"y":1.5,"x":` + huge + `}`, // json.loads fails before validation
	} {
		start := time.Now()
		_, err := Parse(json.RawMessage(raw))
		if d := time.Since(start); d > 100*time.Millisecond {
			t.Errorf("Parse %s took %v", name, d)
		}
		wantUnparseable(t, "Parse "+name, err)
	}
	for name, v := range map[string]any{
		"scalar": json.Number(huge),
		"neg":    json.Number("-" + huge),
		"list":   []any{json.Number("1"), json.Number(huge)},
		"object": map[string]any{"a": json.Number(huge)},
	} {
		start := time.Now()
		_, err := FromMap(map[string]any{"x": v})
		if d := time.Since(start); d > 100*time.Millisecond {
			t.Errorf("FromMap %s took %v", name, d)
		}
		wantUnparseable(t, "FromMap "+name, err)
	}
	// the boundary is Python's: 4300 digits pass, 4301 do not; a sign is not a digit
	ok := strings.Repeat("9", MaxIntDigits)
	for _, raw := range []string{`{"x":` + ok + `}`, `{"x":-` + ok + `}`} {
		e, err := Parse(json.RawMessage(raw))
		if err != nil {
			t.Fatalf("%d digits refused: %v", MaxIntDigits, err)
		}
		if got := e.callerConds()[0].Value().IntText(); strings.TrimPrefix(got, "-") != ok {
			t.Fatalf("text not kept")
		}
	}
	_, err := Parse(json.RawMessage(`{"x":` + ok + `9}`))
	wantUnparseable(t, "4301 digits", err)
	// a long float is a float, as in Python (no digit limit for floats)
	_, err = Parse(json.RawMessage(`{"x":` + huge + `.5}`))
	var fe *Error
	if !errors.As(err, &fe) || fe.Kind != InvalidValue {
		t.Fatalf("long float: %v", err)
	}
}

// Finding 2: nesting is capped before descending; a million levels neither
// overflow the stack nor take long.
func TestDeepNestingRefused(t *testing.T) {
	const n = 1_000_000
	for name, raw := range map[string]string{
		"lists":   `{"x":` + strings.Repeat("[", n) + strings.Repeat("]", n) + `}`,
		"objects": `{"x":` + strings.Repeat(`{"a":`, n) + "1" + strings.Repeat("}", n) + `}`,
		"open":    `{"x":` + strings.Repeat("[", n), // never closed: the cap fires first
	} {
		start := time.Now()
		_, err := Parse(json.RawMessage(raw))
		wantUnparseable(t, name, err)
		if d := time.Since(start); d > time.Second {
			t.Errorf("%s took %v", name, d)
		}
	}
	// FromMap: a million-deep []any, and one that contains itself
	var deep any = []any{}
	for i := 0; i < n; i++ {
		deep = []any{deep}
	}
	_, err := FromMap(map[string]any{"x": deep})
	wantUnparseable(t, "FromMap deep", err)
	cyc := []any{nil}
	cyc[0] = cyc
	_, err = FromMap(map[string]any{"x": cyc})
	wantUnparseable(t, "FromMap cycle", err)

	// at the cap a nested value is still the grammar's 400 with Python's text
	at := `{"x":` + strings.Repeat("[", MaxDepth-1) + strings.Repeat("]", MaxDepth-1) + `}`
	_, err = Parse(json.RawMessage(at))
	var fe *Error
	if !errors.As(err, &fe) || fe.Kind != InvalidValue ||
		!strings.Contains(fe.Error(), "list element [[") {
		t.Fatalf("depth %d: %v", MaxDepth, err)
	}
	over := `{"x":` + strings.Repeat("[", MaxDepth) + strings.Repeat("]", MaxDepth) + `}`
	_, err = Parse(json.RawMessage(over))
	wantUnparseable(t, "MaxDepth+1", err)
}

// Finding 5: NaN, Infinity and -Infinity are floats, as json.loads reads them:
// the grammar's 400 with Python's text, not a decoder error.
func TestNonFiniteLiteralsAreFloats(t *testing.T) {
	for raw, reason := range map[string]string{
		`{"x":NaN}`:             "nan has unsupported type float",
		`{"x": Infinity}`:       "inf has unsupported type float",
		`{"x":-Infinity}`:       "-inf has unsupported type float",
		`{"x":[1, NaN]}`:        "list element nan has unsupported type float",
		`{"x":{"a":-Infinity}}`: "{'a': -inf} is an object — range operators are not supported",
		`{"year":NaN}`:          "nan has unsupported type float",
	} {
		_, err := Parse(json.RawMessage(raw))
		var fe *Error
		if !errors.As(err, &fe) || fe.Kind != InvalidValue {
			t.Errorf("%s: %v", raw, err)
			continue
		}
		key := "'x'"
		if strings.Contains(raw, "year") {
			key = "'year'"
		}
		if want := "unsupported filter value for " + key + ": " + reason + grammarTail; fe.Error() != want {
			t.Errorf("%s:\n got %q\nwant %q", raw, fe.Error(), want)
		}
	}
	// json.loads accepts no other spelling; those stay syntax errors (422)
	for _, raw := range []string{`{"x":nan}`, `{"x":-NaN}`, `{"x":Inf}`, `{"x":+1}`, `{"x":Infinityy}`} {
		_, err := Parse(json.RawMessage(raw))
		var fe *Error
		if err == nil || errors.As(err, &fe) {
			t.Errorf("%s: want a plain syntax error, got %v", raw, err)
		}
	}
	// FromMap sees float64 for these only if a caller built the map by hand
	if _, err := FromMap(map[string]any{"x": math.NaN()}); err == nil {
		t.Error("NaN accepted")
	}
}

// Finding 5: an integer beyond int64 but within MaxIntDigits passes through
// as Python passes it to the stores; Int64 never returns a plausible value.
func TestBigIntegersPassThrough(t *testing.T) {
	const big = "9223372036854775808" // math.MaxInt64 + 1
	e, err := Parse(json.RawMessage(`{"x":` + big + `,"y":-` + big + `0,"z":9223372036854775807}`))
	if err != nil {
		t.Fatal(err)
	}
	c := e.callerConds()
	if v := c[0].Value(); v.Kind() != KindInt || v.IntText() != big || v.JSON() != json.Number(big) {
		t.Errorf("x: %+v", v)
	}
	if i, ok := c[0].Value().Int64(); ok || i != 0 {
		t.Errorf("x Int64 = %d, %v; want 0, false", i, ok)
	}
	if i, ok := c[1].Value().Int64(); ok || i != 0 {
		t.Errorf("y Int64 = %d, %v; want 0, false", i, ok)
	}
	if i, ok := c[2].Value().Int64(); !ok || i != math.MaxInt64 {
		t.Errorf("z Int64 = %d, %v", i, ok)
	}
	for _, v := range []Scalar{StringScalar("1"), BoolScalar(true)} {
		if i, ok := v.Int64(); ok || i != 0 {
			t.Errorf("%v Int64 = %d, %v", v, i, ok)
		}
	}
	s, _ := e.Scope(mine)
	m, _, _ := s.Clauses()
	if b, _ := json.Marshal(m[0].Value().JSON()); string(b) != big {
		t.Errorf("store body carries %s", b)
	}
}

// Finding 5: the grammar tables are not exported, so they cannot be changed.
func TestPayloadReserved(t *testing.T) {
	for _, k := range []string{"chunk_id", "doc_id", "content", "start_char", "end_char"} {
		if !IsPayloadReserved(k) {
			t.Errorf("%s", k)
		}
	}
	if IsPayloadReserved("library_id") || IsPayloadReserved("year") {
		t.Error("over-reserved")
	}
}

// The hand parser reads what encoding/json reads, for valid JSON.
func TestParserAgreesWithEncodingJSON(t *testing.T) {
	for _, raw := range []string{
		`{"a":"x\u00e9\n\"\\\/","b":[1,-2,0],"c":true,"d":false,"e":{"k":null}}`,
		"{\"a\" : \"\xff\" , \"b\":\"\\ud800\"}", // invalid UTF-8, lone surrogate → U+FFFD
		` { "a" : [ ] , "b" : [ "x" , "y" ] } `,
		`{"a":"plain","a":"last"}`,
	} {
		p := &parser{b: []byte(raw)}
		n, err := p.value(0)
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		var want map[string]any
		d := json.NewDecoder(strings.NewReader(raw))
		d.UseNumber()
		if err := d.Decode(&want); err != nil {
			t.Fatal(err)
		}
		w, _ := nodeOf(want, 0)
		if pyRepr(n) != pyRepr(w) {
			t.Errorf("%s:\n hand %s\n json %s", raw, pyRepr(n), pyRepr(w))
		}
	}
	for _, raw := range []string{`{"a":01}`, `{"a":1.}`, `{"a":.5}`, `{"a":1e}`, `{"a":"x`, "{\"a\":\"\x01\"}",
		`{"a":tru}`, `{a:1}`, `{"a":1,}`, `{"a":[1,]}`, `{"a":1}x`, `{"a" 1}`, `{"a":-}`} {
		if _, err := Parse(json.RawMessage(raw)); err == nil {
			t.Errorf("%q accepted", raw)
		} else if _, isClient := err.(*Error); isClient {
			t.Errorf("%q: a syntax error is a 422, not a 400", raw)
		}
	}
}
