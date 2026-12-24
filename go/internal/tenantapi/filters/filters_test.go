package filters

import (
	"encoding/json"
	"strings"
	"testing"
)

const grammarTail = "; a filter value must be a string, an integer or a boolean, or a list of " +
	"strings or a list of integers — one type per list, booleans only as scalars, an empty " +
	"list matches nothing; floats, nulls, objects and nested lists are not supported, and " +
	"neither are range operators such as {'gte': ...} — use exact values"

// Ported from python/tests/unit/test_filter_grammar_contract.py CASES (each
// row's message_contains fragments are implied by the exact text), the
// conformance REFUSED/ACCEPTED tables (conformance/test_filter_grammar.py,
// tests/api/test_filter_value_grammar.py), plus numeric edge cases. Every
// refusal is the full Python str(e), byte for byte.
var grammarCases = []struct {
	name, in string
	key      string // "" = accepted
	reason   string
	op       Op
	kind     Kind
}{
	// accepted
	{name: "str-scalar", in: `{"doc_type":"article"}`, op: Eq, kind: KindString},
	{name: "int-scalar", in: `{"year":2025}`, op: Eq, kind: KindInt},
	{name: "bool-scalar", in: `{"is_oa":true}`, op: Eq, kind: KindBool},
	{name: "bool-false", in: `{"is_oa":false}`, op: Eq, kind: KindBool},
	{name: "str-list", in: `{"doc_type":["article","supplement"]}`, op: In, kind: KindString},
	{name: "int-list", in: `{"year":[2025,2026]}`, op: In, kind: KindInt},
	{name: "empty-list-matches-nothing", in: `{"doc_type":[]}`, op: In, kind: KindNone},
	{name: "negative-int", in: `{"n":-3}`, op: Eq, kind: KindInt},
	{name: "minus-zero-is-int", in: `{"year":-0}`, op: Eq, kind: KindInt},
	{name: "huge-int-is-an-int", in: `{"n":123456789012345678901234567890}`, op: Eq, kind: KindInt},
	{name: "bool-scalar-for-boilerplate", in: `{"is_boilerplate":false}`, op: Eq, kind: KindBool},
	{name: "dotted-key-is-literal", in: `{"metadata.year":"2025"}`, op: Eq, kind: KindString},
	{name: "empty-key", in: `{"":1}`, op: Eq, kind: KindInt},
	// refused: shape
	{name: "dict-range-operator", in: `{"year":{"gte":2025}}`, key: "year",
		reason: "{'gte': 2025} is an object — range operators are not supported"},
	{name: "dict-on-a-string-field", in: `{"doc_type":{"eq":"article"}}`, key: "doc_type",
		reason: "{'eq': 'article'} is an object — range operators are not supported"},
	{name: "empty-object", in: `{"x":{}}`, key: "x",
		reason: "{} is an object — range operators are not supported"},
	{name: "float-scalar", in: `{"score":1.5}`, key: "score", reason: "1.5 has unsupported type float"},
	{name: "float-that-is-integral", in: `{"year":2025.0}`, key: "year", reason: "2025.0 has unsupported type float"},
	{name: "exponent-is-float", in: `{"year":2025e0}`, key: "year", reason: "2025.0 has unsupported type float"},
	{name: "capital-exponent", in: `{"x":1E3}`, key: "x", reason: "1000.0 has unsupported type float"},
	{name: "float-sci-repr", in: `{"x":1e16}`, key: "x", reason: "1e+16 has unsupported type float"},
	{name: "float-small-repr", in: `{"x":0.00001}`, key: "x", reason: "1e-05 has unsupported type float"},
	{name: "float-overflow", in: `{"x":1e400}`, key: "x", reason: "inf has unsupported type float"},
	{name: "float-minus-zero", in: `{"x":-0.0}`, key: "x", reason: "-0.0 has unsupported type float"},
	{name: "none-scalar", in: `{"doi":null}`, key: "doi", reason: "None has unsupported type NoneType"},
	{name: "float-in-list", in: `{"score":[1.5]}`, key: "score", reason: "list element 1.5 has unsupported type float"},
	{name: "none-in-list", in: `{"doi":[null]}`, key: "doi", reason: "list element None has unsupported type NoneType"},
	{name: "nested-list", in: `{"tags":[["a"]]}`, key: "tags", reason: "list element ['a'] has unsupported type list"},
	{name: "dict-in-list", in: `{"year":[{"gte":2025}]}`, key: "year",
		reason: "list element {'gte': 2025} is an object — range operators are not supported"},
	{name: "bool-in-list", in: `{"is_oa":[true]}`, key: "is_oa",
		reason: "list element True is a bool — booleans are scalar-only"},
	{name: "mixed-str-int-list", in: `{"doc_type":["article",3]}`, key: "doc_type",
		reason: "list mixes int and str values — a list must be all strings or all integers"},
	{name: "mixed-int-str-list", in: `{"doc_type":[3,"article"]}`, key: "doc_type",
		reason: "list mixes int and str values — a list must be all strings or all integers"},
	{name: "first-bad-element-wins", in: `{"x":[1,"a",1.5]}`, key: "x",
		reason: "list element 1.5 has unsupported type float"},
	// refused: type mismatch on an integer field (#471)
	{name: "str-year-scalar", in: `{"year":"2025"}`, key: "year",
		reason: "'2025' is a str but 'year' is an integer field (values are matched by type, not coerced)"},
	{name: "str-year-in-list", in: `{"year":["2025"]}`, key: "year",
		reason: "list element '2025' is a str but 'year' is an integer field (values are matched by type, not coerced)"},
	{name: "bool-year", in: `{"year":true}`, key: "year",
		reason: "True is a bool but 'year' is an integer field (values are matched by type, not coerced)"},
	{name: "bool-year-in-list", in: `{"year":[true]}`, key: "year",
		reason: "list element True is a bool but 'year' is an integer field (values are matched by type, not coerced)"},
	{name: "int-then-str-year", in: `{"year":[2025,"x"]}`, key: "year",
		reason: "list element 'x' is a str but 'year' is an integer field (values are matched by type, not coerced)"},
	// key order and repeats
	{name: "first-bad-key-in-request-order", in: `{"b":null,"a":1.5}`, key: "b",
		reason: "None has unsupported type NoneType"},
	{name: "repeat-key-last-value-wins", in: `{"a":1,"b":1.5,"a":2.5}`, key: "a",
		reason: "2.5 has unsupported type float"},
	{name: "repeat-key-makes-it-valid", in: `{"a":1.5,"a":1}`, op: Eq, kind: KindInt},
	{name: "quoted-key", in: `{"it's":1.5}`, key: "it's", reason: "1.5 has unsupported type float"},
}

func TestGrammar(t *testing.T) {
	for _, c := range grammarCases {
		t.Run(c.name, func(t *testing.T) {
			e, err := Parse(json.RawMessage(c.in))
			if c.key == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				conds := e.callerConds()
				if len(conds) != 1 || conds[0].Op() != c.op {
					t.Fatalf("conds %+v", conds)
				}
				k := conds[0].Value().Kind()
				if c.op == In {
					k = conds[0].ElemKind()
				}
				if k != c.kind {
					t.Fatalf("kind %v, want %v", k, c.kind)
				}
				return
			}
			fe, ok := err.(*Error)
			if !ok {
				t.Fatalf("want *Error, got %v", err)
			}
			pk := pyStr(c.key)
			want := "unsupported filter value for " + pk + ": " + c.reason + grammarTail
			if fe.Error() != want {
				t.Fatalf("\n got %q\nwant %q", fe.Error(), want)
			}
			if fe.Key != c.key || fe.Kind != InvalidValue {
				t.Fatalf("key %q kind %v", fe.Key, fe.Kind)
			}
			// test_every_refusal_teaches_the_whole_grammar
			for _, frag := range []string{"a string, an integer or a boolean",
				"a list of strings or a list of integers", "booleans only as scalars", "range operators"} {
				if !strings.Contains(fe.Error(), frag) {
					t.Fatalf("missing %q", frag)
				}
			}
		})
	}
}

func TestValuesAreNotCoerced(t *testing.T) {
	e, err := Parse(json.RawMessage(`{"a":"2025","b":2025,"c":true,"d":[1,2],"e":["x"],"big":99999999999999999999,"z":-0}`))
	if err != nil {
		t.Fatal(err)
	}
	c := e.callerConds()
	if got := c[0].Value().JSON(); got != "2025" {
		t.Errorf("a: %#v", got)
	}
	if got := c[1].Value().JSON(); got != json.Number("2025") {
		t.Errorf("b: %#v", got)
	}
	if i, ok := c[1].Value().Int64(); !ok || i != 2025 {
		t.Errorf("b int64 %d %v", i, ok)
	}
	if got := c[2].Value().JSON(); got != true {
		t.Errorf("c: %#v", got)
	}
	if vs := c[3].Values(); len(vs) != 2 || vs[1].JSON() != json.Number("2") {
		t.Errorf("d: %#v", vs)
	}
	if vs := c[4].Values(); len(vs) != 1 || vs[0].Str() != "x" {
		t.Errorf("e: %#v", vs)
	}
	if _, ok := c[5].Value().Int64(); ok || c[5].Value().IntText() != "99999999999999999999" {
		t.Errorf("big: %q", c[5].Value().IntText())
	}
	if c[6].Value().IntText() != "0" {
		t.Errorf("-0 normalises to 0 like Python int: %q", c[6].Value().IntText())
	}
}

func TestParseEdges(t *testing.T) {
	for _, in := range []string{"", "  ", "{}"} {
		e, err := Parse(json.RawMessage(in))
		if err != nil || e.Len() != 0 {
			t.Errorf("%q: %v %d", in, err, e.Len())
		}
	}
	for _, in := range []string{"null", "[]", `"x"`, "1", `{"a":1} {}`, `{"a":`} {
		_, err := Parse(json.RawMessage(in))
		if err == nil {
			t.Errorf("%q accepted", in)
		}
		if _, isClient := err.(*Error); isClient {
			t.Errorf("%q: a shape error is the wire decoder's 422, not a grammar 400", in)
		}
	}
}

func TestFromMapWireShapes(t *testing.T) {
	e, err := FromMap(map[string]any{"b": json.Number("2"), "a": []any{"x"}, "c": true})
	if err != nil {
		t.Fatal(err)
	}
	if c := e.callerConds(); c[0].Key() != "a" || c[1].Key() != "b" || c[2].Key() != "c" {
		t.Errorf("FromMap keys are sorted: %v", c)
	}
	if _, err := FromMap(map[string]any{"year": float64(2025)}); err == nil {
		t.Error("a float64 is a float")
	}
	if e, err := FromMap(nil); err != nil || e.Len() != 0 {
		t.Error("nil map is the empty filter")
	}
	if _, err := FromMap(map[string]any{"x": struct{}{}}); err == nil {
		t.Error("unknown Go type accepted")
	}
}

func TestPyRepr(t *testing.T) {
	floats := map[float64]string{
		1.5: "1.5", 2025: "2025.0", 1e15: "1000000000000000.0", 1e16: "1e+16",
		0.0001: "0.0001", 0.00001: "1e-05", 5e-324: "5e-324", 0.1: "0.1",
		1.7976931348623157e308: "1.7976931348623157e+308", 123456789.123456789: "123456789.12345679",
	}
	for f, want := range floats {
		if got := pyFloat(f); got != want {
			t.Errorf("pyFloat(%v) = %q, want %q", f, got, want)
		}
	}
	strs := map[string]string{
		"a": "'a'", "it's": `"it's"`, `say "hi"`: `'say "hi"'`, `both ' and "`: `'both \' and "'`,
		`b\s`: `'b\\s'`, "\x00\x7f\u0085\u00a0": `'\x00\x7f\x85\xa0'`, "\u00e9\u4e2d\U0001f600": "'é中😀'",
		"\u200b\ufeff": `'\u200b\ufeff'`, "\U000e0001": `'\U000e0001'`,
	}
	for s, want := range strs {
		if got := pyStr(s); got != want {
			t.Errorf("pyStr(%q) = %s, want %s", s, got, want)
		}
	}
}
