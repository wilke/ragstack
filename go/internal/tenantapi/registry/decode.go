package registry

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Row decoding with the semantics of CollectionSpec.model_validate (pydantic
// v2, lax mode) and its field validators (collection_store.py:87-270,
// embed_input.py:118-336), CollectionRecord, and with_lifecycle
// (collection_store.py:414-435). A row Python's validators reject is an error
// here too: Python then fails list_records as a whole, so Go refuses the
// snapshot as a whole rather than serving a registry Python could not.
//
// Values arrive as decodeJSON produces them (JSON backend) or as the SQL
// drivers scan them, normalised by sqlValue: nil, bool, string, int64,
// float64, json.Number, []any, map[string]any.

const (
	extraBodyMaxBytes  = 4096          // embed_input.py:69
	maxInputCharsLimit = 2_147_483_647 // embed_input.py:73
	prefixMaxChars     = 2000          // embed_input.py:85
)

var normalizeOps = []string{"strip_whitespace", "uppercase"} // embed_input.py:63

// pyIsSpace is Python's str.isspace for one character (what str.strip()
// removes): Go's unicode.IsSpace plus U+001C..U+001F.
func pyIsSpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0x1c, 0x1d, 0x1e, 0x1f, 0x85, 0xa0, 0x1680,
		0x2028, 0x2029, 0x202f, 0x205f, 0x3000:
		return true
	}
	return r >= 0x2000 && r <= 0x200a
}

func pyStrip(s string) string { return strings.TrimFunc(s, pyIsSpace) }

// pyTruthy is Python's bool(x) for decoded values.
func pyTruthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case string:
		return t != ""
	case int64:
		return t != 0
	case float64:
		return t != 0
	case json.Number:
		f, err := strconv.ParseFloat(string(t), 64)
		return err != nil || f != 0
	case []any:
		return len(t) > 0
	case map[string]any:
		return len(t) > 0
	}
	return true
}

func typeName(v any) string {
	switch t := v.(type) {
	case nil:
		return "None"
	case bool:
		return "bool"
	case string:
		return "str"
	case int64:
		return "int"
	case float64:
		return "float"
	case json.Number:
		if isIntNumber(t) {
			return "int"
		}
		return "float"
	case []any:
		return "list"
	case map[string]any:
		return "dict"
	}
	return fmt.Sprintf("%T", v)
}

// digitsWithUnderscores accepts d(_?d)* (Python / pydantic int literal body).
func digitsWithUnderscores(s string) bool {
	if s == "" {
		return false
	}
	prevDigit := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			prevDigit = true
		case c == '_' && prevDigit && i+1 < len(s):
			prevDigit = false
		default:
			return false
		}
	}
	return prevDigit
}

func parseIntBody(sign, body string) (int, error) {
	n, err := strconv.ParseInt(sign+strings.ReplaceAll(body, "_", ""), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("integer %s%s out of range", sign, body)
	}
	return int(n), nil
}

func splitSign(s string) (string, string) {
	if s != "" && (s[0] == '+' || s[0] == '-') {
		return s[:1], s[1:]
	}
	return "", s
}

// laxInt is pydantic's lax int: int, bool, an integral float, or a string
// holding an int (surrounding whitespace, single underscores between digits
// and a ".0…" fraction allowed). Verified against pydantic 2.13 by
// testdata/fixtures/json_cases.json.
func laxInt(v any) (int, error) {
	switch t := v.(type) {
	case bool:
		if t {
			return 1, nil
		}
		return 0, nil
	case int64:
		return int(t), nil
	case json.Number:
		if isIntNumber(t) {
			n, err := strconv.ParseInt(string(t), 10, 64)
			if err != nil {
				return 0, fmt.Errorf("integer %s out of range", t)
			}
			return int(n), nil
		}
		f, err := strconv.ParseFloat(string(t), 64)
		if err != nil {
			return 0, err
		}
		return intFromFloat(f)
	case float64:
		return intFromFloat(t)
	case string:
		sign, rest := splitSign(strings.TrimSpace(t))
		body, frac, hasFrac := strings.Cut(rest, ".")
		if hasFrac && (frac == "" || strings.Trim(frac, "0") != "") {
			return 0, fmt.Errorf("input should be a valid integer, got %q", t)
		}
		if !digitsWithUnderscores(body) {
			return 0, fmt.Errorf("input should be a valid integer, got %q", t)
		}
		return parseIntBody(sign, body)
	}
	return 0, fmt.Errorf("input should be a valid integer, got %s", typeName(v))
}

func intFromFloat(f float64) (int, error) {
	if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) {
		return 0, fmt.Errorf("input should be a valid integer, got a number with a fractional part")
	}
	if math.Abs(f) >= 1<<63 {
		return 0, fmt.Errorf("integer %v out of range", f)
	}
	return int(f), nil
}

// pyInt is Python's int(x), which _row_to_record and with_lifecycle apply:
// floats truncate toward zero; strings take no fraction.
func pyInt(v any) (int, error) {
	switch t := v.(type) {
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) || math.Abs(t) >= 1<<63 {
			return 0, fmt.Errorf("cannot convert float %v to integer", t)
		}
		return int(math.Trunc(t)), nil
	case json.Number:
		if !isIntNumber(t) {
			f, err := strconv.ParseFloat(string(t), 64)
			if err != nil {
				return 0, err
			}
			return pyInt(f)
		}
	case string:
		sign, body := splitSign(pyStrip(t))
		if !digitsWithUnderscores(body) {
			return 0, fmt.Errorf("invalid literal for int() with base 10: %q", t)
		}
		return parseIntBody(sign, body)
	}
	return laxInt(v)
}

// strictInt is validate_output_dim's isinstance(value, int) and not bool.
func strictInt(v any) (int, bool) {
	switch t := v.(type) {
	case int64:
		return int(t), true
	case json.Number:
		if isIntNumber(t) {
			n, err := strconv.ParseInt(string(t), 10, 64)
			return int(n), err == nil
		}
	}
	return 0, false
}

// ---------------------------------------------------------------------------
// Spec fields
// ---------------------------------------------------------------------------

type fieldReader struct {
	m   map[string]any
	err error
}

func (r *fieldReader) fail(field, format string, args ...any) {
	if r.err == nil {
		r.err = fmt.Errorf("%s: %s", field, fmt.Sprintf(format, args...))
	}
}

// str reads a pydantic `str` field: absent → def; anything but a string
// (None included) is an error.
func (r *fieldReader) str(field, def string, required bool) string {
	v, ok := r.m[field]
	if !ok {
		if required {
			r.fail(field, "field required")
		}
		return def
	}
	s, isStr := v.(string)
	if !isStr {
		r.fail(field, "input should be a valid string, got %s", typeName(v))
	}
	return s
}

// optInt reads an `int | None` field (lax int).
func (r *fieldReader) optInt(field string) *int {
	v, ok := r.m[field]
	if !ok || v == nil {
		return nil
	}
	n, err := laxInt(v)
	if err != nil {
		r.fail(field, "%v", err)
		return nil
	}
	return &n
}

func (r *fieldReader) present(field string) (any, bool) {
	v, ok := r.m[field]
	if !ok || v == nil {
		return nil, false
	}
	return v, true
}

// specFromMap applies CollectionSpec.model_validate to one row. Unknown keys
// are ignored (pydantic's default extra="ignore"), so a hand-authored
// `_alias_note` passes.
func specFromMap(m map[string]any) (Entry, error) {
	r := &fieldReader{m: m}
	var e Entry
	e.ID = r.str("id", "", true)
	e.Label = r.str("label", "", false)
	e.Owner = r.str("owner", "", false)
	e.Collection = r.str("collection", "", true)
	e.TextIndex = r.str("text_index", "", false)
	e.EmbeddingAPI = r.str("embedding_api", "openai", false)
	e.EmbeddingModel = r.str("embedding_model", "", false)
	if v, ok := m["embedding_model_dim"]; !ok {
		r.fail("embedding_model_dim", "field required")
	} else if n, err := laxInt(v); err != nil {
		r.fail("embedding_model_dim", "%v", err)
	} else {
		e.EmbeddingModelDim = n
	}
	e.EmbeddingEndpoints = []string{}
	if v, ok := m["embedding_endpoints"]; ok {
		list, isList := v.([]any)
		if !isList {
			r.fail("embedding_endpoints", "input should be a valid list, got %s", typeName(v))
		}
		for i, item := range list {
			s, isStr := item.(string)
			if !isStr {
				r.fail("embedding_endpoints", "[%d] input should be a valid string", i)
			}
			e.EmbeddingEndpoints = append(e.EmbeddingEndpoints, s)
		}
	}
	e.EmbeddingSidecarURL = r.str("embedding_sidecar_url", "", false)
	e.ChunkMethod = r.str("chunk_method", "", false)
	e.ChunkSize = r.optInt("chunk_size")
	e.ChunkOverlap = r.optInt("chunk_overlap")
	e.ChunkParams = map[string]any{}
	if v, ok := m["chunk_params"]; ok {
		d, isDict := v.(map[string]any)
		if !isDict {
			r.fail("chunk_params", "input should be a valid dictionary, got %s", typeName(v))
		} else {
			e.ChunkParams = d
		}
	}
	e.MaxChunks = r.optInt("max_chunks")
	if e.MaxChunks != nil && *e.MaxChunks < 0 {
		r.fail("max_chunks", "input should be greater than or equal to 0")
	}
	if v, ok := r.present("embedding_extra_body"); ok {
		d, err := validateExtraBody(v, "embedding_extra_body")
		if err != nil {
			r.fail("embedding_extra_body", "%v", err)
		}
		e.EmbeddingExtraBody = d
	}
	if v, ok := r.present("embedding_input_normalize"); ok {
		ops, err := validateNormalize(v)
		if err != nil {
			r.fail("embedding_input_normalize", "%v", err)
		}
		e.EmbeddingInputNormalize = ops
	}
	e.EmbeddingMaxInputChars = r.optInt("embedding_max_input_chars")
	if p := e.EmbeddingMaxInputChars; p != nil && (*p < 0 || *p > maxInputCharsLimit) {
		r.fail("embedding_max_input_chars", "must be in 0..%d, got %d", maxInputCharsLimit, *p)
	}
	if v, ok := r.present("embedding_input_overflow"); ok {
		s, isStr := v.(string)
		mode := strings.ToLower(pyStrip(s))
		if !isStr || (mode != "warn" && mode != "refuse") {
			r.fail("embedding_input_overflow", "%v is not one of warn|refuse", v)
		}
		e.EmbeddingInputOverflow = &mode
	}
	if v, ok := r.present("vector_datatype"); ok {
		s, isStr := v.(string)
		dt := strings.ToLower(pyStrip(s))
		if !isStr || (dt != "float32" && dt != "float16") {
			r.fail("vector_datatype", "%v is not one of float32|float16", v)
		}
		e.VectorDatatype = &dt
	}
	e.EmbeddingQueryPrefix = r.prefix("embedding_query_prefix")
	e.EmbeddingPassagePrefix = r.prefix("embedding_passage_prefix")
	if v, ok := r.present("embedding_query_extra_body"); ok {
		d, err := validateExtraBody(v, "embedding_query_extra_body")
		if err != nil {
			r.fail("embedding_query_extra_body", "%v", err)
		}
		e.EmbeddingQueryExtraBody = d
	}
	if v, ok := r.present("embedding_output_dim"); ok {
		n, isInt := strictInt(v)
		switch {
		case !isInt:
			r.fail("embedding_output_dim", "must be an integer, got %s", typeName(v))
		case n < 1:
			r.fail("embedding_output_dim", "must be at least 1; got %d", n)
		}
		e.EmbeddingOutputDim = &n
	}
	if r.err != nil {
		return Entry{}, r.err
	}
	// Model validators (collection_store.py:240-270), in declaration order.
	if e.EmbeddingAPI == "sidecar" && (len(e.EmbeddingExtraBody) > 0 || len(e.EmbeddingQueryExtraBody) > 0) {
		return Entry{}, fmt.Errorf("embedding_api 'sidecar' cannot send an extra body")
	}
	if n := e.EmbeddingOutputDim; n != nil {
		if *n > e.EmbeddingModelDim {
			return Entry{}, fmt.Errorf("embedding_output_dim %d is larger than embedding_model_dim %d",
				*n, e.EmbeddingModelDim)
		}
		_, a := e.EmbeddingExtraBody["dimensions"]
		_, b := e.EmbeddingQueryExtraBody["dimensions"]
		if a || b {
			return Entry{}, fmt.Errorf("embedding_output_dim and an extra body's dimensions are exclusive")
		}
	}
	e.State = StateActive
	e.Versions = []int{}
	e.GraphArchivedVersions = []int{}
	return e, nil
}

// prefix reads a role prefix (validate_prefix, embed_input.py:118-137).
func (r *fieldReader) prefix(field string) *string {
	v, ok := r.present(field)
	if !ok {
		return nil
	}
	s, isStr := v.(string)
	if !isStr {
		r.fail(field, "must be a string, got %s", typeName(v))
		return nil
	}
	if n := utf8.RuneCountInString(s); n > prefixMaxChars {
		r.fail(field, "is %d characters; the cap is %d", n, prefixMaxChars)
	}
	for i, ch := range []rune(s) {
		if (ch < 0x20 || ch == 0x7f) && ch != '\t' && ch != '\n' {
			r.fail(field, "contains the control character U+%04X at position %d", ch, i)
			break
		}
	}
	return &s
}

// validateExtraBody is embed_input.py validate_extra_body (257-298).
func validateExtraBody(v any, name string) (map[string]any, error) {
	if s, ok := v.(string); ok {
		text := pyStrip(s)
		if text == "" {
			return map[string]any{}, nil
		}
		parsed, err := decodeJSON(text)
		if err != nil {
			return nil, fmt.Errorf("%s is not valid JSON: %v", name, err)
		}
		v = parsed
	}
	d, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s must be a JSON object, got %s", name, typeName(v))
	}
	for _, k := range []string{"input", "model"} {
		if _, bad := d[k]; bad {
			return nil, fmt.Errorf("%s may not set %q", name, k)
		}
	}
	if paths := credentialPaths(d, ""); len(paths) > 0 {
		return nil, fmt.Errorf("%s may not carry credential-like keys %v", name, paths)
	}
	js, err := pyDumps(d, false, false)
	if err != nil {
		return nil, err
	}
	if len(js) > extraBodyMaxBytes {
		return nil, fmt.Errorf("%s is %d bytes of JSON; the cap is %d", name, len(js), extraBodyMaxBytes)
	}
	return d, nil
}

// validateNormalize is embed_input.py validate_normalize (301-327).
func validateNormalize(v any) ([]string, error) {
	if s, ok := v.(string); ok {
		text := pyStrip(s)
		if text == "" {
			return []string{}, nil
		}
		if strings.HasPrefix(text, "[") {
			parsed, err := decodeJSON(text)
			if err != nil {
				return nil, fmt.Errorf("not valid JSON: %v", err)
			}
			v = parsed
		} else {
			var items []any
			for _, part := range strings.Split(text, ",") {
				if p := pyStrip(part); p != "" {
					items = append(items, p)
				}
			}
			v = items
			if items == nil {
				v = []any{}
			}
		}
	}
	list, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("must be a list of ops")
	}
	have := map[string]bool{}
	for _, item := range list {
		s, isStr := item.(string)
		op := pyStrip(s)
		if !isStr || (op != normalizeOps[0] && op != normalizeOps[1]) {
			return nil, fmt.Errorf("%v is not one of %s", item, strings.Join(normalizeOps, "|"))
		}
		have[op] = true
	}
	out := []string{}
	for _, op := range normalizeOps {
		if have[op] {
			out = append(out, op)
		}
	}
	return out, nil
}

var (
	secretKeys = map[string]bool{
		"api_key": true, "apikey": true, "authorization": true, "auth": true, "token": true,
		"secret": true, "password": true, "passwd": true, "bearer": true, "credential": true,
		"credentials": true, "x_api_key": true, "key": true,
	}
	secretSuffixes = []string{"_token", "_secret", "_password", "_api_key", "_apikey", "_key",
		"_authorization", "_credential", "_credentials"}
)

func isLowerOrDigit(r rune) bool { return (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') }
func isUpper(r rune) bool        { return r >= 'A' && r <= 'Z' }
func isLower(r rune) bool        { return r >= 'a' && r <= 'z' }

// secretLike is ingestion/symbol_glossary_llm.py _secret_like (162-165):
// camelCase split into words, lower-cased, "-" read as "_".
func secretLike(key string) bool {
	rs := []rune(pyStrip(key))
	var b strings.Builder
	for i, r := range rs {
		if i > 0 {
			p := rs[i-1]
			if (isLowerOrDigit(p) && isUpper(r)) ||
				(isUpper(p) && isUpper(r) && i+1 < len(rs) && isLower(rs[i+1])) {
				b.WriteByte('_')
			}
		}
		b.WriteRune(r)
	}
	// Python's str.lower is the full mapping; U+0130 is the one character
	// whose lower case differs from Go's simple mapping in a way that could
	// produce an ASCII key ("i" + combining dot, not "i").
	k := strings.ReplaceAll(b.String(), "İ", "i̇")
	k = strings.ReplaceAll(strings.ToLower(k), "-", "_")
	if secretKeys[k] {
		return true
	}
	for _, s := range secretSuffixes {
		if strings.HasSuffix(k, s) {
			return true
		}
	}
	return false
}

// credentialPaths is embed_input.py credential_paths (238-254).
func credentialPaths(v any, path string) []string {
	var out []string
	switch t := v.(type) {
	case map[string]any:
		for k, e := range t {
			here := k
			if path != "" {
				here = path + "." + k
			}
			if secretLike(k) {
				out = append(out, here)
			}
			out = append(out, credentialPaths(e, here)...)
		}
	case []any:
		for i, e := range t {
			out = append(out, credentialPaths(e, fmt.Sprintf("%s[%d]", path, i))...)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Lifecycle
// ---------------------------------------------------------------------------

// applyLifecycle is with_lifecycle: only the keys present in data are
// applied; versions are int()-cast; archive_pending is bool(x); an unknown
// state reads as active. warn receives the unknown-state notice.
func applyLifecycle(e *Entry, data map[string]any, warn func(string)) error {
	if len(data) == 0 {
		return nil
	}
	str := func(field string, dst *string) error {
		v, ok := data[field]
		if !ok {
			return nil
		}
		switch t := v.(type) {
		case string:
			*dst = t
		case nil:
			*dst = ""
		default:
			return fmt.Errorf("lifecycle %s: expected a string, got %s", field, typeName(v))
		}
		return nil
	}
	ints := func(field string, dst *[]int) error {
		v, ok := data[field]
		if !ok {
			return nil
		}
		out := []int{}
		if pyTruthy(v) {
			list, isList := v.([]any)
			if !isList {
				return fmt.Errorf("lifecycle %s: expected a list, got %s", field, typeName(v))
			}
			for _, item := range list {
				n, err := pyInt(item)
				if err != nil {
					return fmt.Errorf("lifecycle %s: %v", field, err)
				}
				out = append(out, n)
			}
		}
		*dst = out
		return nil
	}
	if v, ok := data["state"]; ok {
		s, isStr := v.(string)
		if !isStr || !knownState(s) {
			if warn != nil {
				warn(fmt.Sprintf("collection %q: unknown lifecycle state %v; treating as %s",
					e.ID, v, StateActive))
			}
			s = StateActive
		}
		e.State = s
	}
	for _, f := range []struct {
		name string
		dst  *string
	}{{"state_reason", &e.StateReason}, {"state_changed_at", &e.StateChangedAt},
		{"last_accessed_at", &e.LastAccessedAt}} {
		if err := str(f.name, f.dst); err != nil {
			return err
		}
	}
	if err := ints("versions", &e.Versions); err != nil {
		return err
	}
	if err := ints("graph_archived_versions", &e.GraphArchivedVersions); err != nil {
		return err
	}
	if v, ok := data["archive_pending"]; ok {
		e.ArchivePending = pyTruthy(v)
	}
	return nil
}

// ---------------------------------------------------------------------------
// SQL rows (_row_to_record, collection_store.py:1596-1633)
// ---------------------------------------------------------------------------

// sqlValue normalises a scanned driver value to the decoded-value set.
func sqlValue(v any) any {
	switch t := v.(type) {
	case int32:
		return int64(t)
	case int:
		return int64(t)
	case int16:
		return int64(t)
	case float32:
		return float64(t)
	case []byte:
		return string(t)
	}
	return v
}

// jsonColumn is json.loads(raw) on a TEXT column.
func jsonColumn(field string, raw any) (any, error) {
	s, ok := raw.(string)
	if !ok {
		return nil, fmt.Errorf("%s: the JSON column holds %s, not text", field, typeName(raw))
	}
	v, err := decodeJSON(s)
	if err != nil {
		return nil, fmt.Errorf("%s: %v", field, err)
	}
	return v, nil
}

// entryFromSQL decodes one row of sqlColumns (in that order), building the
// same dict _row_to_record hands to CollectionSpec and with_lifecycle.
func entryFromSQL(row []any, warn func(string)) (Entry, error) {
	if len(row) != len(sqlColumns) {
		return Entry{}, fmt.Errorf("row has %d columns, want %d", len(row), len(sqlColumns))
	}
	col := map[string]any{}
	for i, name := range sqlColumns {
		col[name] = sqlValue(row[i])
	}
	or := func(v any, def any) any {
		if pyTruthy(v) {
			return v
		}
		return def
	}
	id, _ := col["id"].(string)
	fail := func(err error) (Entry, error) {
		return Entry{}, fmt.Errorf("collection %q: %w", id, err)
	}
	spec := map[string]any{
		"id": col["id"], "label": col["label"], "owner": or(col["owner"], ""),
		"collection": col["collection"], "text_index": col["text_index"],
		"embedding_api": col["embedding_api"], "embedding_model": col["embedding_model"],
		"embedding_model_dim":   col["embedding_model_dim"],
		"embedding_sidecar_url": col["embedding_sidecar_url"],
		"chunk_method":          col["chunk_method"],
		"chunk_size":            col["chunk_size"], "chunk_overlap": col["chunk_overlap"],
		"embedding_input_overflow": col["embedding_input_overflow"],
		"vector_datatype":          col["vector_datatype"],
		"embedding_query_prefix":   col["embedding_query_prefix"],
		"embedding_passage_prefix": col["embedding_passage_prefix"],
	}
	for field, def := range map[string]string{"embedding_endpoints": "[]", "chunk_params": "{}"} {
		v, err := jsonColumn(field, or(col[field], def))
		if err != nil {
			return fail(err)
		}
		spec[field] = v
	}
	for _, field := range []string{"embedding_extra_body", "embedding_input_normalize",
		"embedding_query_extra_body"} {
		if col[field] == nil {
			spec[field] = nil
			continue
		}
		v, err := jsonColumn(field, col[field])
		if err != nil {
			return fail(err)
		}
		spec[field] = v
	}
	for _, field := range []string{"max_chunks", "embedding_max_input_chars", "embedding_output_dim"} {
		if col[field] == nil {
			spec[field] = nil
			continue
		}
		n, err := pyInt(col[field])
		if err != nil {
			return fail(fmt.Errorf("%s: %v", field, err))
		}
		spec[field] = int64(n)
	}
	e, err := specFromMap(spec)
	if err != nil {
		return fail(err)
	}
	for field, dst := range map[string]*string{"spec_hash": &e.SpecHash,
		"created_at": &e.CreatedAt, "updated_at": &e.UpdatedAt} {
		s, ok := col[field].(string)
		if !ok {
			return fail(fmt.Errorf("%s: input should be a valid string, got %s", field, typeName(col[field])))
		}
		*dst = s
	}
	lc := map[string]any{
		"state":            or(col["state"], StateActive),
		"state_reason":     or(col["state_reason"], ""),
		"state_changed_at": or(col["state_changed_at"], ""),
		"archive_pending":  pyTruthy(col["archive_pending"]),
		"last_accessed_at": or(col["last_accessed_at"], ""),
	}
	for _, field := range []string{"versions", "graph_archived_versions"} {
		v, err := jsonColumn(field, or(col[field], "[]"))
		if err != nil {
			return fail(err)
		}
		lc[field] = v
	}
	if err := applyLifecycle(&e, lc, warn); err != nil {
		return fail(err)
	}
	return e, nil
}

// entryFromJSON decodes one JSON-file row plus its sidecar lifecycle entry
// the way JsonFileCollectionStore._records_sync does.
func entryFromJSON(row any, lifecycle map[string]any, warn func(string)) (Entry, error) {
	m, ok := row.(map[string]any)
	if !ok {
		return Entry{}, fmt.Errorf("registry row is %s, not an object", typeName(row))
	}
	e, err := specFromMap(m)
	if err != nil {
		id, _ := m["id"].(string)
		return Entry{}, fmt.Errorf("collection %q: %w", id, err)
	}
	if e.SpecHash, err = e.computeSpecHash(); err != nil {
		return Entry{}, fmt.Errorf("collection %q: spec hash: %w", e.ID, err)
	}
	if err := applyLifecycle(&e, lifecycle, warn); err != nil {
		return Entry{}, fmt.Errorf("collection %q: %w", e.ID, err)
	}
	return e, nil
}
