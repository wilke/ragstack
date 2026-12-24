package wire

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// FieldError is one request-body problem, shaped after FastAPI's validation
// items: Loc starts with "body", Type is the pydantic error type and Msg is
// this server's own text (plan Q5: loc and type are the compatibility
// surface).
type FieldError struct {
	Loc  []string
	Type string
	Msg  string
}

func (e FieldError) Error() string {
	return strings.Join(e.Loc, ".") + ": " + e.Msg + " [" + e.Type + "]"
}

// ValidationError is the 422 outcome of decoding a request body.
type ValidationError struct{ Errors []FieldError }

func (v *ValidationError) Error() string {
	parts := make([]string, len(v.Errors))
	for i, e := range v.Errors {
		parts[i] = e.Error()
	}
	return strings.Join(parts, "; ")
}

// Items converts the errors to the detail array of a 422 body.
func (v *ValidationError) Items() []ValidationItem {
	out := make([]ValidationItem, len(v.Errors))
	for i, e := range v.Errors {
		loc := make([]any, len(e.Loc))
		for j, l := range e.Loc {
			loc[j] = l
		}
		out[i] = ValidationItem{Type: e.Type, Loc: loc, Msg: e.Msg}
	}
	return out
}

// DecodeOptions tune request decoding.
type DecodeOptions struct {
	// AllowUnknown accepts unknown top-level keys, which is what the Python
	// API does (its request models do not forbid extras). The default, per the
	// contract's additionalProperties:false and plan section 2.4, rejects them
	// with an extra_forbidden error.
	AllowUnknown bool
}

type fieldSpec struct {
	name     string
	typ      string // pydantic-style kind: string, int, bool, list, dict
	nullable bool
	required bool
}

var queryFields = []fieldSpec{
	{"query", "string", false, true}, {"top_k", "int", false, false},
	{"rewrite_strategies", "list", false, false}, {"filters", "dict", false, false},
	{"use_graph", "bool", false, false}, {"stream", "bool", false, false},
	{"rerank", "bool", true, false}, {"rerank_candidates", "int", true, false},
	{"collection", "string", true, false}, {"collections", "list", true, false},
	{"retrieval_mode", "string", false, false}, {"context_window", "int", false, false},
	{"exclude_boilerplate", "bool", false, false}, {"llm", "string", true, false},
	{"template", "string", true, false}, {"template_vars", "dict", false, false},
	{"reranker", "string", true, false}, {"rerank_required", "bool", false, false},
}

var retrieveFields = []fieldSpec{
	{"query", "string", false, true}, {"top_k", "int", false, false},
	{"rewrite_strategies", "list", false, false}, {"filters", "dict", false, false},
	{"use_graph", "bool", false, false},
	{"rerank", "bool", true, false}, {"rerank_candidates", "int", true, false},
	{"collection", "string", true, false}, {"collections", "list", true, false},
	{"retrieval_mode", "string", false, false}, {"context_window", "int", false, false},
	{"exclude_boilerplate", "bool", false, false},
	{"reranker", "string", true, false}, {"include_symbol_glossary", "bool", false, false},
	{"rerank_required", "bool", false, false},
}

var typeMsg = map[string]string{
	"string": "Input should be a valid string",
	"int":    "Input should be a valid integer",
	"bool":   "Input should be a valid boolean",
	"list":   "Input should be a valid list",
	"dict":   "Input should be a valid dictionary",
}

func typeErr(loc []string, kind string) FieldError {
	return FieldError{Loc: loc, Type: kind + "_type", Msg: typeMsg[kind]}
}

// DecodeQueryRequest parses and validates a POST /v1/query body. Absent
// fields take the model defaults. Errors are *ValidationError.
func DecodeQueryRequest(data []byte, opts DecodeOptions) (QueryRequest, error) {
	r := NewQueryRequest("")
	if err := decodeRequest(data, queryFields, opts, &r); err != nil {
		return QueryRequest{}, err
	}
	if errs := validateCommon(r.TopK, r.RewriteStrategies, r.RerankCandidates,
		r.Collection, r.Collections, r.RetrievalMode, r.ContextWindow); len(errs) > 0 {
		return QueryRequest{}, &ValidationError{errs}
	}
	return r, nil
}

// DecodeRetrieveRequest parses and validates a POST /v1/retrieve body.
func DecodeRetrieveRequest(data []byte, opts DecodeOptions) (RetrieveRequest, error) {
	r := NewRetrieveRequest("")
	if err := decodeRequest(data, retrieveFields, opts, &r); err != nil {
		return RetrieveRequest{}, err
	}
	if errs := validateCommon(r.TopK, r.RewriteStrategies, r.RerankCandidates,
		r.Collection, r.Collections, r.RetrievalMode, r.ContextWindow); len(errs) > 0 {
		return RetrieveRequest{}, &ValidationError{errs}
	}
	return r, nil
}

// CheckTopK applies the settings-driven ceiling (max_top_k; <= 0 disables).
func CheckTopK(topK, max int) *FieldError {
	if max > 0 && topK > max {
		return &FieldError{Loc: []string{"body", "top_k"}, Type: "value_error",
			Msg: fmt.Sprintf("Value error, top_k must be <= %d (got %d)", max, topK)}
	}
	return nil
}

func decodeRequest(data []byte, spec []fieldSpec, opts DecodeOptions, dst any) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil || raw == nil {
		t, msg := "json_invalid", "JSON decode error"
		var ute *json.UnmarshalTypeError
		if errors.As(err, &ute) || (err == nil && raw == nil) {
			t, msg = "model_attributes_type", "Input should be a valid dictionary or object to extract fields from"
		}
		return &ValidationError{[]FieldError{{Loc: []string{"body"}, Type: t, Msg: msg}}}
	}
	known := map[string]fieldSpec{}
	for _, f := range spec {
		known[f.name] = f
	}
	var errs []FieldError
	for k, v := range raw {
		f, ok := known[k]
		switch {
		case !ok && !opts.AllowUnknown:
			errs = append(errs, FieldError{[]string{"body", k}, "extra_forbidden", "Extra inputs are not permitted"})
		case ok && !f.nullable && bytes.Equal(bytes.TrimSpace(v), []byte("null")):
			errs = append(errs, typeErr([]string{"body", k}, f.typ))
		}
	}
	for _, f := range spec {
		if _, ok := raw[f.name]; f.required && !ok {
			errs = append(errs, FieldError{[]string{"body", f.name}, "missing", "Field required"})
		}
	}
	if len(errs) > 0 {
		sortErrs(errs)
		return &ValidationError{errs}
	}
	// A key that is null for a nullable field must reach the struct as nil,
	// which Unmarshal does; a null for a non-nullable one was rejected above.
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	if err := d.Decode(dst); err != nil {
		var ute *json.UnmarshalTypeError
		if errors.As(err, &ute) {
			loc := append([]string{"body"}, strings.Split(ute.Field, ".")...)
			return &ValidationError{[]FieldError{typeErr(loc, goKind(ute.Type.Kind().String()))}}
		}
		return &ValidationError{[]FieldError{{[]string{"body"}, "json_invalid", err.Error()}}}
	}
	return nil
}

func goKind(k string) string {
	switch k {
	case "string":
		return "string"
	case "bool":
		return "bool"
	case "slice", "array":
		return "list"
	case "map", "struct":
		return "dict"
	}
	return "int" // int, int64, float64 targets: an integer was expected
}

func sortErrs(e []FieldError) {
	for i := 1; i < len(e); i++ {
		for j := i; j > 0 && e[j].Error() < e[j-1].Error(); j-- {
			e[j], e[j-1] = e[j-1], e[j]
		}
	}
}

func validateCommon(topK int, rewrites []string, rerankCands *int, collection *string,
	collections []string, mode string, window int) []FieldError {
	var errs []FieldError
	add := func(f, t, m string) { errs = append(errs, FieldError{[]string{"body", f}, t, m}) }
	if topK < 1 {
		add("top_k", "greater_than_equal", "Input should be greater than or equal to 1")
	}
	if len(rewrites) > MaxRewriteStrategies {
		add("rewrite_strategies", "too_long", fmt.Sprintf("List should have at most %d items after validation, not %d", MaxRewriteStrategies, len(rewrites)))
	}
	if rerankCands != nil && *rerankCands < 1 {
		add("rerank_candidates", "greater_than_equal", "Input should be greater than or equal to 1")
	}
	if collections != nil {
		switch {
		case len(collections) < 1:
			add("collections", "too_short", "List should have at least 1 item after validation, not 0")
		case len(collections) > MaxQueryCollections:
			add("collections", "too_long", fmt.Sprintf("List should have at most %d items after validation, not %d", MaxQueryCollections, len(collections)))
		}
		if collection != nil {
			errs = append(errs, FieldError{[]string{"body"}, "value_error",
				"Value error, collection and collections are mutually exclusive; pass one id as collection or several as collections"})
		} else if dup(collections) {
			errs = append(errs, FieldError{[]string{"body"}, "value_error",
				"Value error, collections must not contain duplicates"})
		}
	}
	switch mode {
	case ModeHybrid, ModeVector, ModeBM25:
	default:
		add("retrieval_mode", "literal_error", "Input should be 'hybrid', 'vector' or 'bm25'")
	}
	if window < 0 {
		add("context_window", "greater_than_equal", "Input should be greater than or equal to 0")
	}
	if window > MaxContextWindow {
		add("context_window", "less_than_equal", fmt.Sprintf("Input should be less than or equal to %d", MaxContextWindow))
	}
	return errs
}

func dup(s []string) bool {
	seen := map[string]bool{}
	for _, x := range s {
		if seen[x] {
			return true
		}
		seen[x] = true
	}
	return false
}
