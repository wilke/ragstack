package wire

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"
	"unicode"
)

// requestType is one request body type and its decoder.
type requestType struct {
	name   string
	spec   []fieldSpec
	zero   any // a value of the struct type
	decode func([]byte, DecodeOptions) (any, json.RawMessage, error)
}

var requestTypes = []requestType{
	{"QueryRequest", queryFields, QueryRequest{}, func(b []byte, o DecodeOptions) (any, json.RawMessage, error) {
		return DecodeQueryRequestRaw(b, o)
	}},
	{"RetrieveRequest", retrieveFields, RetrieveRequest{}, func(b []byte, o DecodeOptions) (any, json.RawMessage, error) {
		return DecodeRetrieveRequestRaw(b, o)
	}},
}

func sortedFields(v any) []string {
	var out []string
	for k := range jsonFields(reflect.TypeOf(v)) {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Every declared JSON field of a request type is in its spec and back, so
// the top-level unknown-key check and the struct agree on the names.
func TestSpecCoversStructFields(t *testing.T) {
	for _, rt := range requestTypes {
		var spec []string
		for _, f := range rt.spec {
			spec = append(spec, f.name)
		}
		sort.Strings(spec)
		if got := sortedFields(rt.zero); !reflect.DeepEqual(got, spec) {
			t.Errorf("%s: struct fields %v, spec %v", rt.name, got, spec)
		}
	}
}

// Two valid values per field kind (and per field where the kind is not
// enough): the exact key carries the first, every case variant the second.
func fieldValues(f fieldSpec) (exact, variant string) {
	switch f.name {
	case "query":
		return `"the exact query"`, `"a variant query"`
	case "retrieval_mode":
		return `"bm25"`, `"vector"`
	case "context_window":
		return `1`, `3`
	case "collections":
		return `["a","b"]`, `["c"]`
	case "template_vars":
		return `{"organism":"E. coli"}`, `{"x":"y"}`
	case "filters":
		return `{"year":2020,"b":"x"}`, `{}`
	}
	switch f.typ {
	case "string":
		return `"exact"`, `"variant"`
	case "int":
		return `2`, `50`
	case "bool":
		if f.name == "use_graph" { // default true
			return `false`, `true`
		}
		return `true`, `false`
	case "list":
		return `["passthrough","hyde"]`, `["multiquery"]`
	}
	panic("no values for " + f.name)
}

func caseVariants(name string) []string {
	upper := strings.ToUpper(name)
	parts := strings.Split(name, "_")
	for i, p := range parts {
		if p != "" {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
	}
	title := strings.Join(parts, "_")
	mixed := []rune(name)
	for i, r := range mixed {
		if i%2 == 1 {
			mixed[i] = unicode.ToUpper(r)
		}
	}
	out := []string{upper, title, string(mixed)}
	for _, v := range out {
		if v == name {
			panic("a variant equals the name: " + name)
		}
	}
	return out
}

func body(members ...string) []byte {
	return []byte("{" + strings.Join(members, ",") + "}")
}

func member(k, v string) string {
	kb, _ := json.Marshal(k)
	return string(kb) + ":" + v
}

// For every field of every request type: a body with the exact key and its
// upper-, title- and mixed-case variants (each carrying another value, before
// and after the exact key) decodes to the exact key's value when unknown keys
// are allowed, and is refused with one extra_forbidden per variant when not.
func TestCaseVariantsOfEveryField(t *testing.T) {
	for _, rt := range requestTypes {
		for _, f := range rt.spec {
			t.Run(rt.name+"/"+f.name, func(t *testing.T) {
				exact, variant := fieldValues(f)
				base := []string{}
				if f.name != "query" {
					base = append(base, member("query", `"q"`))
				}
				want, wantRaw, err := rt.decode(body(append(base, member(f.name, exact))...), DecodeOptions{})
				if err != nil {
					t.Fatalf("exact body: %v", err)
				}
				other, _, err := rt.decode(body(append(base, member(f.name, variant))...), DecodeOptions{})
				if err != nil {
					t.Fatalf("variant value as the exact key: %v", err)
				}
				if reflect.DeepEqual(want, other) {
					t.Fatal("the two values decode alike; the test would prove nothing")
				}
				vs := caseVariants(f.name)
				var before, after []string
				for _, v := range vs {
					before = append(before, member(v, variant))
					after = append(after, member(v, variant))
				}
				for _, b := range [][]byte{
					body(append(append(append([]string{}, base...), member(f.name, exact)), after...)...),
					body(append(append(append([]string{}, base...), before...), member(f.name, exact))...),
				} {
					got, gotRaw, err := rt.decode(b, DecodeOptions{AllowUnknown: true})
					if err != nil {
						t.Fatalf("%s: %v", b, err)
					}
					if !reflect.DeepEqual(got, want) {
						t.Errorf("%s:\n got  %+v\n want %+v", b, got, want)
					}
					if !bytes.Equal(gotRaw, wantRaw) {
						t.Errorf("%s: raw filters %s, want %s", b, gotRaw, wantRaw)
					}
					_, _, err = rt.decode(b, DecodeOptions{})
					var ve *ValidationError
					if !errors.As(err, &ve) {
						t.Fatalf("%s strict: %v, want a ValidationError", b, err)
					}
					var locs []string
					for _, e := range ve.Errors {
						if e.Type != "extra_forbidden" {
							t.Errorf("%s strict: unexpected %v", b, e)
						}
						locs = append(locs, strings.Join(e.Loc, "."))
					}
					sort.Strings(locs)
					var wantLocs []string
					for _, v := range vs {
						wantLocs = append(wantLocs, "body."+v)
					}
					sort.Strings(wantLocs)
					if !reflect.DeepEqual(locs, wantLocs) {
						t.Errorf("%s strict: locs %v, want %v", b, locs, wantLocs)
					}
				}
			})
		}
	}
}

// Of two members with the same exact key the last wins, as in Python's
// json.loads ({"a": 1, "a": 2} -> {'a': 2}).
func TestDuplicateExactKeyLastWins(t *testing.T) {
	r, raw, err := DecodeRetrieveRequestRaw([]byte(`{"query":"a","query":"b","filters":{"x":"1"},"filters":{"y":"2","x":"3"}}`), DecodeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if r.Query != "b" || string(raw) != `{"y":"2","x":"3"}` {
		t.Fatalf("query %q, filters %s", r.Query, raw)
	}
}

// Free-form members keep their keys as sent; only struct fields are matched.
func TestFreeFormKeysKept(t *testing.T) {
	r, raw, err := DecodeQueryRequestRaw([]byte(`{"query":"q","filters":{"Year":1,"year":2},"template_vars":{"Organism":"x"}}`), DecodeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Filters) != 2 || r.TemplateVars["Organism"] != "x" || string(raw) != `{"Year":1,"year":2}` {
		t.Fatalf("%+v %s", r, raw)
	}
}

// Nested struct-typed fields (none in today's request types) follow the
// same rule at every level: through a pointer, a slice and a map value.
func TestNestedStructsExactKeys(t *testing.T) {
	type inner struct {
		A int `json:"a"`
	}
	type outer struct {
		Q string            `json:"q"`
		X *inner            `json:"x"`
		L []inner           `json:"l"`
		M map[string]inner  `json:"m"`
		F map[string]any    `json:"f"`
		S map[string]string `json:"s"`
	}
	spec := []fieldSpec{{"q", "string", false, false}, {"x", "dict", true, false}, {"l", "list", false, false},
		{"m", "dict", false, false}, {"f", "dict", false, false}, {"s", "dict", false, false}}
	in := `{"q":"v","x":{"a":1,"A":9},"l":[{"A":9,"a":2},{"a":3}],"m":{"k":{"a":4,"A":9}},"f":{"A":1},"s":{"A":"1"}}`
	var got outer
	if _, err := decodeRequest([]byte(in), spec, DecodeOptions{AllowUnknown: true}, &got); err != nil {
		t.Fatal(err)
	}
	want := outer{Q: "v", X: &inner{1}, L: []inner{{2}, {3}}, M: map[string]inner{"k": {4}},
		F: map[string]any{"A": json.Number("1")}, S: map[string]string{"A": "1"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	var strict outer
	_, err := decodeRequest([]byte(in), spec, DecodeOptions{}, &strict)
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("strict: %v", err)
	}
	var locs []string
	for _, e := range ve.Errors {
		locs = append(locs, strings.Join(e.Loc, ".")+" "+e.Type)
	}
	wantLocs := []string{"body.l.0.A extra_forbidden", "body.m.k.A extra_forbidden", "body.x.A extra_forbidden"}
	if !reflect.DeepEqual(locs, wantLocs) {
		t.Fatalf("strict: %v, want %v", locs, wantLocs)
	}
}

// referenceDecode is the rule stated independently of the implementation:
// start from the defaults and decode, field by field, the member whose key
// is exactly the field's JSON name (the last such member), ignoring every
// other key.
func referenceDecode(data []byte) (RetrieveRequest, json.RawMessage, bool) {
	var members map[string]json.RawMessage
	if json.Unmarshal(data, &members) != nil || members == nil {
		return RetrieveRequest{}, nil, false
	}
	r := NewRetrieveRequest("")
	v := reflect.ValueOf(&r).Elem()
	tt := v.Type()
	for i := 0; i < tt.NumField(); i++ {
		name, _, _ := strings.Cut(tt.Field(i).Tag.Get("json"), ",")
		raw, ok := members[name]
		if !ok {
			continue
		}
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		if d.Decode(v.Field(i).Addr().Interface()) != nil {
			return RetrieveRequest{}, nil, false
		}
	}
	return r, members["filters"], true
}

// go test -run '^$' -fuzz FuzzExactKeys ./internal/tenantapi/wire/
func FuzzExactKeys(f *testing.F) {
	for _, s := range []string{
		`{"query":"q","collection":"pub","filters":{"year":2020},"Filters":{}}`,
		`{"query":"q","collection":"pub","exclude_boilerplate":true,"Exclude_Boilerplate":false}`,
		`{"query":"q","collection":"pub","top_k":2,"TOP_K":50}`,
		`{"query":"q","collection":"pub","retrieval_mode":"bm25","Retrieval_Mode":"vector"}`,
		`{"query":"zzz","Query":"other","collection":"pub"}`,
		`{"query":"q","collection":"pub","Collection":"solo"}`,
		`{"query":"q","collection":"pub","FILTERS":null}`,
		`{"query":"a","query":"b","rerank":null,"\u0071uery":"c","ſtream":true,"rerank_candidateſ":3}`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		got, gotRaw, err := DecodeRetrieveRequestRaw(data, DecodeOptions{AllowUnknown: true})
		if err != nil {
			return // a refusal; the reference has no validation to compare
		}
		want, wantRaw, ok := referenceDecode(data)
		if !ok {
			t.Fatalf("decoded %+v, reference refuses: %q", got, data)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%q:\n got  %+v\n want %+v", data, got, want)
		}
		if !bytes.Equal(gotRaw, wantRaw) {
			t.Fatalf("%q: raw filters %s, want %s", data, gotRaw, wantRaw)
		}
	})
}
