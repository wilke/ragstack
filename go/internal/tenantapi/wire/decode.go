package wire

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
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
	r, _, err := DecodeQueryRequestRaw(data, opts)
	return r, err
}

// DecodeQueryRequestRaw is DecodeQueryRequest that also returns the body's
// `filters` member byte for byte as sent (key order kept; nil when absent),
// for the filter grammar, which needs the caller's key order. It is the
// member the request was decoded from: the exact key, never a case variant.
func DecodeQueryRequestRaw(data []byte, opts DecodeOptions) (QueryRequest, json.RawMessage, error) {
	r := NewQueryRequest("")
	if errs := templateVarErrors(data); len(errs) > 0 {
		return QueryRequest{}, nil, &ValidationError{errs}
	}
	raw, err := decodeRequest(data, queryFields, opts, &r)
	if err != nil {
		return QueryRequest{}, nil, err
	}
	if errs := validateCommon(r.TopK, r.RewriteStrategies, r.RerankCandidates,
		r.Collection, r.Collections, r.RetrievalMode, r.ContextWindow); len(errs) > 0 {
		return QueryRequest{}, nil, &ValidationError{errs}
	}
	r.UnencodableTemplateVars = unencodableTemplateVars(raw["template_vars"])
	return r, raw["filters"], nil
}

// unencodableTemplateVars returns the keys of a template_vars object whose
// string value, as written, does not decode to valid UTF-8: a \uD800-\uDBFF
// escape not followed by a \uDC00-\uDFFF escape, a lone \uDC00-\uDFFF
// escape, or raw bytes that are not UTF-8. encoding/json turns each into
// U+FFFD silently; this reads the literal. Of duplicate keys the last
// wins, as in decoding. nil when there is none.
func unencodableTemplateVars(raw json.RawMessage) map[string]bool {
	var vars map[string]json.RawMessage
	if json.Unmarshal(raw, &vars) != nil {
		return nil
	}
	var out map[string]bool
	for k, v := range vars {
		if !validStringLiteral(bytes.TrimSpace(v)) {
			if out == nil {
				out = map[string]bool{}
			}
			out[k] = true
		}
	}
	return out
}

// validStringLiteral reports whether a JSON string literal decodes to valid
// UTF-8 (a value that is not a string is reported valid: the type check is
// elsewhere).
func validStringLiteral(lit []byte) bool {
	if len(lit) < 2 || lit[0] != '"' {
		return true
	}
	body := lit[1 : len(lit)-1]
	if !utf8.Valid(body) {
		return false
	}
	hex4 := func(b []byte) (rune, bool) {
		if len(b) < 4 {
			return 0, false
		}
		n, err := strconv.ParseUint(string(b[:4]), 16, 16)
		return rune(n), err == nil
	}
	for i := 0; i < len(body); i++ {
		if body[i] != '\\' || i+1 >= len(body) {
			continue
		}
		if body[i+1] != 'u' {
			i++ // a two-byte escape
			continue
		}
		r, ok := hex4(body[i+2:])
		if !ok {
			return true // malformed: the decoder reports it
		}
		i += 5
		switch {
		case r >= 0xDC00 && r <= 0xDFFF:
			return false
		case r >= 0xD800 && r <= 0xDBFF:
			if i+2 >= len(body) || body[i+1] != '\\' || body[i+2] != 'u' {
				return false
			}
			lo, ok := hex4(body[i+3:])
			if !ok || lo < 0xDC00 || lo > 0xDFFF {
				return false
			}
			i += 6
		}
	}
	return true
}

// DecodeRetrieveRequest parses and validates a POST /v1/retrieve body.
func DecodeRetrieveRequest(data []byte, opts DecodeOptions) (RetrieveRequest, error) {
	r, _, err := DecodeRetrieveRequestRaw(data, opts)
	return r, err
}

// DecodeRetrieveRequestRaw is DecodeRetrieveRequest plus the raw `filters`
// member (see DecodeQueryRequestRaw).
func DecodeRetrieveRequestRaw(data []byte, opts DecodeOptions) (RetrieveRequest, json.RawMessage, error) {
	r := NewRetrieveRequest("")
	raw, err := decodeRequest(data, retrieveFields, opts, &r)
	if err != nil {
		return RetrieveRequest{}, nil, err
	}
	if errs := validateCommon(r.TopK, r.RewriteStrategies, r.RerankCandidates,
		r.Collection, r.Collections, r.RetrievalMode, r.ContextWindow); len(errs) > 0 {
		return RetrieveRequest{}, nil, &ValidationError{errs}
	}
	return r, raw["filters"], nil
}

// CheckTopK applies the settings-driven ceiling (max_top_k; <= 0 disables).
func CheckTopK(topK, max int) *FieldError {
	if max > 0 && topK > max {
		return &FieldError{Loc: []string{"body", "top_k"}, Type: "value_error",
			Msg: fmt.Sprintf("Value error, top_k must be <= %d (got %d)", max, topK)}
	}
	return nil
}

// decodeRequest decodes data into dst (a pointer to a request struct) and
// returns the body's top-level members by their exact keys.
//
// Keys are matched byte for byte, as pydantic matches them: only a member
// whose key is exactly the JSON name of a field of dst reaches the struct,
// at the top level and inside every nested struct-typed field (also through
// pointers, slices, arrays and map values). encoding/json alone would also
// fill a field from a case variant ("Filters", "TOP_K"), the last match
// winning, while Python ignores such a key as unknown; here a case variant
// is an unknown key: dropped, or refused with extra_forbidden when
// AllowUnknown is false. Free-form members (a map[string]any, a
// map[string]string) keep their keys as sent. Of two members with the same
// exact key the last wins, as in Python's json.loads.
func decodeRequest(data []byte, spec []fieldSpec, opts DecodeOptions, dst any) (map[string]json.RawMessage, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil || raw == nil {
		t, msg := "json_invalid", "JSON decode error"
		var ute *json.UnmarshalTypeError
		if errors.As(err, &ute) || (err == nil && raw == nil) {
			t, msg = "model_attributes_type", "Input should be a valid dictionary or object to extract fields from"
		}
		return nil, &ValidationError{[]FieldError{{Loc: []string{"body"}, Type: t, Msg: msg}}}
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
	// Only the exact keys of the struct's fields go on to the decoder.
	var nested [][]string
	exact := exactObject(raw, reflect.TypeOf(dst).Elem(), []string{"body"}, &nested)
	if !opts.AllowUnknown {
		for _, loc := range nested {
			if len(loc) > 2 { // the top level was checked against spec above
				errs = append(errs, FieldError{loc, "extra_forbidden", "Extra inputs are not permitted"})
			}
		}
	}
	if len(errs) > 0 {
		sortErrs(errs)
		return nil, &ValidationError{errs}
	}
	// A key that is null for a nullable field must reach the struct as nil,
	// which Unmarshal does; a null for a non-nullable one was rejected above.
	d := json.NewDecoder(bytes.NewReader(exact))
	d.UseNumber()
	if err := d.Decode(dst); err != nil {
		var ute *json.UnmarshalTypeError
		if errors.As(err, &ute) {
			loc := append([]string{"body"}, strings.Split(ute.Field, ".")...)
			return nil, &ValidationError{[]FieldError{typeErr(loc, goKind(ute.Type.Kind().String()))}}
		}
		return nil, &ValidationError{[]FieldError{{[]string{"body"}, "json_invalid", err.Error()}}}
	}
	return raw, nil
}

// exactObject re-encodes the members of obj whose key is exactly the JSON
// name of a field of struct type t (each value filtered for its field's
// type), in sorted key order. Every other key is appended, with its path
// from loc, to unknown.
func exactObject(obj map[string]json.RawMessage, t reflect.Type, loc []string, unknown *[][]string) []byte {
	fields := jsonFields(t)
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b bytes.Buffer
	b.WriteByte('{')
	n := 0
	for _, k := range keys {
		ft, ok := fields[k]
		path := append(loc[:len(loc):len(loc)], k)
		if !ok {
			*unknown = append(*unknown, path)
			continue
		}
		if n > 0 {
			b.WriteByte(',')
		}
		n++
		kb, _ := json.Marshal(k)
		b.Write(kb)
		b.WriteByte(':')
		b.Write(exactValue(obj[k], ft, path, unknown))
	}
	b.WriteByte('}')
	return b.Bytes()
}

// exactValue applies exactObject to every struct-typed position of a value
// of type t. A value of the wrong JSON kind is returned unchanged, for the
// decoder to report.
func exactValue(raw json.RawMessage, t reflect.Type, loc []string, unknown *[][]string) []byte {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if !hasStruct(t) {
		return raw
	}
	switch t.Kind() {
	case reflect.Struct:
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) != nil || obj == nil {
			return raw
		}
		return exactObject(obj, t, loc, unknown)
	case reflect.Slice, reflect.Array:
		var items []json.RawMessage
		if json.Unmarshal(raw, &items) != nil || items == nil {
			return raw
		}
		var b bytes.Buffer
		b.WriteByte('[')
		for i, it := range items {
			if i > 0 {
				b.WriteByte(',')
			}
			b.Write(exactValue(it, t.Elem(), append(loc[:len(loc):len(loc)], strconv.Itoa(i)), unknown))
		}
		b.WriteByte(']')
		return b.Bytes()
	case reflect.Map:
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) != nil || obj == nil {
			return raw
		}
		keys := make([]string, 0, len(obj))
		for k := range obj {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var b bytes.Buffer
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			kb, _ := json.Marshal(k)
			b.Write(kb)
			b.WriteByte(':')
			b.Write(exactValue(obj[k], t.Elem(), append(loc[:len(loc):len(loc)], k), unknown))
		}
		b.WriteByte('}')
		return b.Bytes()
	}
	return raw
}

var unmarshalerType = reflect.TypeOf((*json.Unmarshaler)(nil)).Elem()

// hasStruct reports whether a value of type t has a struct-typed position
// that encoding/json fills by field name (a type with its own UnmarshalJSON
// decodes itself and is left alone).
func hasStruct(t reflect.Type) bool {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if reflect.PointerTo(t).Implements(unmarshalerType) {
		return false
	}
	switch t.Kind() {
	case reflect.Struct:
		return true
	case reflect.Slice, reflect.Array, reflect.Map:
		return hasStruct(t.Elem())
	}
	return false
}

var fieldCache sync.Map // reflect.Type -> map[string]reflect.Type

// jsonFields maps the JSON names of struct type t's decodable fields to
// their types, by encoding/json's naming rules (tag name, else the Go
// name; "-" and unexported fields excluded). Embedded structs are not used
// by the request types and are not flattened.
func jsonFields(t reflect.Type) map[string]reflect.Type {
	if m, ok := fieldCache.Load(t); ok {
		return m.(map[string]reflect.Type)
	}
	m := map[string]reflect.Type{}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name := f.Name
		if tag, ok := f.Tag.Lookup("json"); ok {
			n, _, _ := strings.Cut(tag, ",")
			if n == "-" {
				continue
			}
			if n != "" {
				name = n
			}
		}
		m[name] = f.Type
	}
	fieldCache.Store(t, m)
	return m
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

// templateVarErrors are pydantic's per-value errors of template_vars
// (dict[str, str]): a value that is not a string, null included, is a
// string_type error at body.template_vars.<key>. Keys in sorted order.
func templateVarErrors(data []byte) []FieldError {
	var top map[string]json.RawMessage
	if json.Unmarshal(data, &top) != nil {
		return nil
	}
	var vars map[string]json.RawMessage
	if json.Unmarshal(top["template_vars"], &vars) != nil || vars == nil {
		return nil
	}
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var errs []FieldError
	for _, k := range keys {
		v := bytes.TrimSpace(vars[k])
		if len(v) == 0 || v[0] != '"' {
			errs = append(errs, typeErr([]string{"body", "template_vars", k}, "string"))
		}
	}
	return errs
}
