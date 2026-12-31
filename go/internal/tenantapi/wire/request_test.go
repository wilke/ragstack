package wire_test

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

func decodeQ(t *testing.T, body string, opts wire.DecodeOptions) (wire.QueryRequest, *wire.ValidationError) {
	t.Helper()
	r, err := wire.DecodeQueryRequest([]byte(body), opts)
	if err == nil {
		return r, nil
	}
	var ve *wire.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("error is %T, want *ValidationError", err)
	}
	return r, ve
}

func wantErr(t *testing.T, ve *wire.ValidationError, loc, typ string) {
	t.Helper()
	if ve == nil {
		t.Fatalf("want %s %s, got no error", loc, typ)
	}
	for _, e := range ve.Errors {
		if strings.Join(e.Loc, ".") == loc && e.Type == typ {
			return
		}
	}
	t.Fatalf("want %s %s in %v", loc, typ, ve)
}

func TestQueryDefaults(t *testing.T) {
	r, ve := decodeQ(t, `{"query":"q"}`, wire.DecodeOptions{})
	if ve != nil {
		t.Fatal(ve)
	}
	want := wire.NewQueryRequest("q")
	if !reflect.DeepEqual(r, want) {
		t.Fatalf("got %+v\nwant %+v", r, want)
	}
	if r.TopK != 5 || !r.UseGraph || r.Stream || r.RetrievalMode != "hybrid" || !reflect.DeepEqual(r.RewriteStrategies, []string{"passthrough"}) {
		t.Fatalf("defaults wrong: %+v", r)
	}
}

func TestRetrieveDefaults(t *testing.T) {
	r, err := wire.DecodeRetrieveRequest([]byte(`{"query":"q"}`), wire.DecodeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(r, wire.NewRetrieveRequest("q")) {
		t.Fatalf("got %+v", r)
	}
}

// A full request survives marshal -> decode unchanged.
func TestQueryRoundTrip(t *testing.T) {
	in := wire.NewQueryRequest("what binds ACE2?")
	in.TopK, in.Stream, in.ContextWindow, in.ExcludeBoilerplate = 12, true, 2, true
	in.RewriteStrategies = []string{"passthrough", "multiquery"}
	in.Filters = map[string]any{"year": json.Number("2025"), "tenant": "x", "ok": true, "ids": []any{json.Number("1"), json.Number("2")}}
	in.Rerank, in.RerankCandidates = wire.Ptr(false), wire.Ptr(40)
	in.Collections = []string{"a", "b"}
	in.RetrievalMode, in.LLM, in.Template, in.Reranker = "vector", wire.Ptr("m1"), wire.Ptr("table-v1"), wire.Ptr("r1")
	in.TemplateVars, in.RerankRequired = map[string]string{"organism": "E. coli"}, true
	b, err := wire.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	out, ve := decodeQ(t, string(b), wire.DecodeOptions{})
	if ve != nil {
		t.Fatalf("%v\n%s", ve, b)
	}
	if !reflect.DeepEqual(in, out) {
		t.Fatalf("round trip changed the request\n in: %+v\nout: %+v", in, out)
	}
	b2, _ := wire.Marshal(out)
	if string(b) != string(b2) {
		t.Fatalf("second marshal differs\n%s\n%s", b, b2)
	}
}

func TestRetrieveRoundTrip(t *testing.T) {
	in := wire.NewRetrieveRequest("q")
	in.Collection, in.IncludeSymbolGlossary, in.RerankRequired = wire.Ptr("c"), true, true
	in.Filters = map[string]any{"year": json.Number("2020")}
	b, _ := wire.Marshal(in)
	out, err := wire.DecodeRetrieveRequest(b, wire.DecodeOptions{})
	if err != nil {
		t.Fatalf("%v\n%s", err, b)
	}
	if !reflect.DeepEqual(in, out) {
		t.Fatalf("\n in: %+v\nout: %+v", in, out)
	}
}

// 2025 and 2025.0 must stay distinguishable for the filter grammar.
func TestFilterNumbersKeepTheirSpelling(t *testing.T) {
	r, ve := decodeQ(t, `{"query":"q","filters":{"year":2025,"score":2025.0,"big":12345678901234567890}}`, wire.DecodeOptions{})
	if ve != nil {
		t.Fatal(ve)
	}
	for k, want := range map[string]string{"year": "2025", "score": "2025.0", "big": "12345678901234567890"} {
		if n, ok := r.Filters[k].(json.Number); !ok || n.String() != want {
			t.Errorf("%s = %#v, want json.Number(%s)", k, r.Filters[k], want)
		}
	}
	b, _ := wire.Marshal(r)
	if !strings.Contains(string(b), `"score":2025.0`) {
		t.Errorf("literal lost on marshal: %s", b)
	}
}

func TestUnknownFields(t *testing.T) {
	body := `{"query":"q","bogus":1}`
	_, ve := decodeQ(t, body, wire.DecodeOptions{})
	wantErr(t, ve, "body.bogus", "extra_forbidden")
	// Python's models ignore extras; AllowUnknown reproduces that.
	r, ve := decodeQ(t, body, wire.DecodeOptions{AllowUnknown: true})
	if ve != nil || r.Query != "q" {
		t.Fatalf("AllowUnknown: %v %+v", ve, r)
	}
	// stream and llm are query-only; retrieve forbids them.
	_, err := wire.DecodeRetrieveRequest([]byte(`{"query":"q","stream":true}`), wire.DecodeOptions{})
	var rve *wire.ValidationError
	if !errors.As(err, &rve) {
		t.Fatal("want ValidationError")
	}
	wantErr(t, rve, "body.stream", "extra_forbidden")
	// include_symbol_glossary is retrieve-only.
	_, ve = decodeQ(t, `{"query":"q","include_symbol_glossary":true}`, wire.DecodeOptions{})
	wantErr(t, ve, "body.include_symbol_glossary", "extra_forbidden")
}

func TestWrongTypes(t *testing.T) {
	cases := []struct{ name, body, loc, typ string }{
		{"query number", `{"query":5}`, "body.query", "string_type"},
		{"top_k string", `{"query":"q","top_k":"5"}`, "body.top_k", "int_type"},
		{"top_k float", `{"query":"q","top_k":5.5}`, "body.top_k", "int_type"},
		{"top_k null", `{"query":"q","top_k":null}`, "body.top_k", "int_type"},
		{"use_graph string", `{"query":"q","use_graph":"yes"}`, "body.use_graph", "bool_type"},
		{"use_graph null", `{"query":"q","use_graph":null}`, "body.use_graph", "bool_type"},
		{"stream int", `{"query":"q","stream":1}`, "body.stream", "bool_type"},
		{"rerank string", `{"query":"q","rerank":"true"}`, "body.rerank", "bool_type"},
		{"rerank_candidates string", `{"query":"q","rerank_candidates":"3"}`, "body.rerank_candidates", "int_type"},
		{"filters list", `{"query":"q","filters":[]}`, "body.filters", "dict_type"},
		{"filters null", `{"query":"q","filters":null}`, "body.filters", "dict_type"},
		{"rewrite_strategies string", `{"query":"q","rewrite_strategies":"hyde"}`, "body.rewrite_strategies", "list_type"},
		{"rewrite_strategies item", `{"query":"q","rewrite_strategies":["a",1]}`, "body.rewrite_strategies", "string_type"},
		{"collections string", `{"query":"q","collections":"a"}`, "body.collections", "list_type"},
		{"collection number", `{"query":"q","collection":3}`, "body.collection", "string_type"},
		{"template_vars value", `{"query":"q","template_vars":{"a":1}}`, "body.template_vars.a", "string_type"},
		{"template_vars null value", `{"query":"q","template_vars":{"a":null}}`, "body.template_vars.a", "string_type"},
		{"template_vars null", `{"query":"q","template_vars":null}`, "body.template_vars", "dict_type"},
		{"context_window string", `{"query":"q","context_window":"1"}`, "body.context_window", "int_type"},
		{"retrieval_mode number", `{"query":"q","retrieval_mode":1}`, "body.retrieval_mode", "string_type"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, ve := decodeQ(t, c.body, wire.DecodeOptions{})
			wantErr(t, ve, c.loc, c.typ)
		})
	}
}

func TestBodyShape(t *testing.T) {
	_, ve := decodeQ(t, `{"top_k":3}`, wire.DecodeOptions{})
	wantErr(t, ve, "body.query", "missing")
	_, ve = decodeQ(t, `{"query":`, wire.DecodeOptions{})
	wantErr(t, ve, "body", "json_invalid")
	_, ve = decodeQ(t, `[1]`, wire.DecodeOptions{})
	wantErr(t, ve, "body", "model_attributes_type")
	_, ve = decodeQ(t, `null`, wire.DecodeOptions{})
	wantErr(t, ve, "body", "model_attributes_type")
	if ve.Items()[0].Loc[0] != "body" {
		t.Errorf("items = %+v", ve.Items())
	}
}

// Nullable fields accept an explicit null and keep it nil.
func TestNullableFields(t *testing.T) {
	r, ve := decodeQ(t, `{"query":"q","rerank":null,"rerank_candidates":null,"collection":null,"collections":null,"llm":null,"template":null,"reranker":null}`, wire.DecodeOptions{})
	if ve != nil {
		t.Fatal(ve)
	}
	if r.Rerank != nil || r.RerankCandidates != nil || r.Collection != nil || r.Collections != nil || r.LLM != nil || r.Template != nil || r.Reranker != nil {
		t.Fatalf("%+v", r)
	}
}

func TestStaticBounds(t *testing.T) {
	cases := []struct{ name, body, loc, typ string }{
		{"top_k 0", `{"query":"q","top_k":0}`, "body.top_k", "greater_than_equal"},
		{"rewrite_strategies 9", `{"query":"q","rewrite_strategies":["a","b","c","d","e","f","g","h","i"]}`, "body.rewrite_strategies", "too_long"},
		{"rerank_candidates 0", `{"query":"q","rerank_candidates":0}`, "body.rerank_candidates", "greater_than_equal"},
		{"collections empty", `{"query":"q","collections":[]}`, "body.collections", "too_short"},
		{"collections 6", `{"query":"q","collections":["a","b","c","d","e","f"]}`, "body.collections", "too_long"},
		{"collections duplicate", `{"query":"q","collections":["a","a"]}`, "body", "value_error"},
		{"collection and collections", `{"query":"q","collection":"a","collections":["b"]}`, "body", "value_error"},
		{"retrieval_mode", `{"query":"q","retrieval_mode":"dense"}`, "body.retrieval_mode", "literal_error"},
		{"context_window -1", `{"query":"q","context_window":-1}`, "body.context_window", "greater_than_equal"},
		{"context_window 4", `{"query":"q","context_window":4}`, "body.context_window", "less_than_equal"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, ve := decodeQ(t, c.body, wire.DecodeOptions{})
			wantErr(t, ve, c.loc, c.typ)
		})
	}
	for _, ok := range []string{
		`{"query":"","top_k":100}`, `{"query":"q","context_window":3}`, `{"query":"q","retrieval_mode":"bm25"}`,
		`{"query":"q","collections":["a","b","c","d","e"]}`, `{"query":"q","collection":"a","collections":null}`,
	} {
		if _, ve := decodeQ(t, ok, wire.DecodeOptions{}); ve != nil {
			t.Errorf("%s: %v", ok, ve)
		}
	}
}

func TestCheckTopK(t *testing.T) {
	if wire.CheckTopK(100, 100) != nil || wire.CheckTopK(1000, 0) != nil || wire.CheckTopK(1000, -1) != nil {
		t.Error("within bound or disabled must pass")
	}
	if e := wire.CheckTopK(101, 100); e == nil || e.Type != "value_error" || e.Loc[1] != "top_k" {
		t.Errorf("got %+v", e)
	}
}

func TestMultipleErrorsReported(t *testing.T) {
	_, ve := decodeQ(t, `{"top_k":0,"zzz":1}`, wire.DecodeOptions{})
	wantErr(t, ve, "body.query", "missing")
	wantErr(t, ve, "body.zzz", "extra_forbidden")
}

func TestValidationItemsMarshal(t *testing.T) {
	_, ve := decodeQ(t, `{}`, wire.DecodeOptions{})
	b, err := wire.Marshal(wire.Error{Detail: ve.Items()})
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"detail":[{"type":"missing","loc":["body","query"],"msg":"Field required"}]}` {
		t.Fatalf("%s", b)
	}
}

// Marshalled requests satisfy the contract's request schemas.
func TestRequestsValidateAgainstSchema(t *testing.T) {
	q := wire.NewQueryRequest("q")
	q.Collections = []string{"a"}
	q.Filters = map[string]any{"year": json.Number("2025"), "k": []any{"a", "b"}}
	q.Template = wire.Ptr("table-v1")
	b, _ := wire.Marshal(q)
	if err := loader.Validate("query_request.json", b); err != nil {
		t.Fatal(err)
	}
	r := wire.NewRetrieveRequest("q")
	r.IncludeSymbolGlossary = true
	b, _ = wire.Marshal(r)
	if err := loader.Validate("retrieve_request.json", b); err != nil {
		t.Fatal(err)
	}
}
