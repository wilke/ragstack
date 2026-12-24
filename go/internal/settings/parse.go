package settings

// Value parsers. Each mirrors what pydantic 2 / pydantic-settings 2.14 (the
// versions in /rag/envs/ragstack, pydantic 2.13.4) do with a string from the
// environment for one annotation, or what a config.py validator does. The
// edge cases were checked by running Settings() on each input; the table
// tests in parse_test.go carry them with the Python result.
//
// PydanticBool, IsDecimalInt, IsDecimalFloat and SplitURLList are the
// control plane's helpers, moved here from internal/ctl/settings unchanged
// (the ctl's stricter rules for `env set`); ParseBool, ParseInt, ParseFloat
// and SplitListEnv are pydantic's own rules, which Load uses.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// PydanticBool is the set of strings pydantic accepts for a bool field
// (case-insensitive, as pydantic folds it; no surrounding whitespace).
// Moved from internal/ctl/settings/rules.go; the error text is the ctl's.
func PydanticBool(v string) error {
	switch strings.ToLower(v) {
	case "0", "off", "f", "false", "n", "no", "1", "on", "t", "true", "y", "yes":
		return nil
	}
	return fmt.Errorf("%q is not a boolean (true|false|1|0|yes|no|on|off)", v)
}

// ParseBool decodes a bool as pydantic does: exactly 0 off f false n no /
// 1 on t true y yes, any case, and NOT stripped (" true" and "true\n" are
// bool_parsing errors in pydantic, unlike an int or a float).
func ParseBool(v string) (bool, error) {
	if err := PydanticBool(v); err != nil {
		return false, err
	}
	switch strings.ToLower(v) {
	case "1", "on", "t", "true", "y", "yes":
		return true, nil
	}
	return false, nil
}

// decimalFloat is the DECIMAL float syntax Python's float() and pydantic
// accept: an optional sign, digits with single underscores between them, an
// optional fraction ("5.", ".5"), an optional exponent. strconv.ParseFloat
// alone would also take hex floats ("0x1p4" = 16), which pydantic refuses.
var decimalFloat = regexp.MustCompile(
	`^[+-]?(\d(_?\d)*(\.(\d(_?\d)*)?)?|\.\d(_?\d)*)([eE][+-]?\d(_?\d)*)?$`)

// decimalInt is the DECIMAL int syntax pydantic accepts from a string: an
// optional sign and digits with single underscores between them.
var decimalInt = regexp.MustCompile(`^[+-]?\d(_?\d)*$`)

// IsDecimalFloat reports whether v is in the ctl's strict decimal float
// syntax (no surrounding whitespace, no inf/nan). Moved from
// internal/ctl/settings/rules.go (decimalFloat).
func IsDecimalFloat(v string) bool { return decimalFloat.MatchString(v) }

// IsDecimalInt reports whether v is in the ctl's strict decimal int syntax
// (no surrounding whitespace, no ".0"). Moved from
// internal/ctl/settings/rules.go (decimalInt).
func IsDecimalInt(v string) bool { return decimalInt.MatchString(v) }

// pydanticInt is pydantic's int-from-str: after stripping, a decimal with
// single underscores between digits, optionally followed by a fraction of
// zeros only. Python: int field "5.0" -> 5, "-1_0.0" -> -10, "05" -> 5,
// "5." / "5.5" / "1e3" / "0x10" / "1.0_0" / "+_1" -> int_parsing.
var pydanticInt = regexp.MustCompile(`^[+-]?\d(_?\d)*(\.0+)?$`)

// ParseInt decodes an int as pydantic does. Python ints are unbounded; a
// value outside int64 is refused here (pydantic would accept it).
func ParseInt(v string) (int64, error) {
	s := strings.TrimSpace(v)
	if !pydanticInt.MatchString(s) {
		return 0, fmt.Errorf("%q is not an integer", v)
	}
	if i := strings.IndexByte(s, '.'); i >= 0 {
		s = s[:i]
	}
	n, err := strconv.ParseInt(strings.ReplaceAll(s, "_", ""), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%q is out of range for a 64-bit integer", v)
	}
	return n, nil
}

// pydanticFloatBody is what pydantic-core's float parser takes once the
// underscores are removed: decimal with optional fraction and exponent.
var pydanticFloatBody = regexp.MustCompile(`^[+-]?(\d+(\.\d*)?|\.\d+)([eE][+-]?\d+)?$`)

// ParseFloat decodes a float as pydantic-core does, which is NOT Python's
// float(): after stripping, an underscore may stand anywhere except first,
// last or doubled, and is then dropped ("1e_3", "+_1", "1._5" and even
// "in_f" parse; "_1.5", "1.5_", "1__5" do not). inf, infinity and nan (any
// case, optional sign) are accepted; an overflowing literal ("1e400") is
// ±inf, as in Python. Hex floats are refused.
func ParseFloat(v string) (float64, error) {
	s := strings.TrimSpace(v)
	bad := fmt.Errorf("%q is not a number", v)
	if s == "" || strings.HasPrefix(s, "_") || strings.HasSuffix(s, "_") || strings.Contains(s, "__") {
		return 0, bad
	}
	s = strings.ReplaceAll(s, "_", "")
	body, neg := s, false
	if body != "" && (body[0] == '+' || body[0] == '-') {
		neg = body[0] == '-'
		body = body[1:]
	}
	switch strings.ToLower(body) {
	case "inf", "infinity":
		if neg {
			return math.Inf(-1), nil
		}
		return math.Inf(1), nil
	case "nan":
		return math.NaN(), nil
	}
	if !pydanticFloatBody.MatchString(s) {
		return 0, bad
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return 0, bad
	}
	return f, nil // on ErrRange f is ±Inf or 0, which is what Python gives
}

// SplitListEnv is config.py's _split_list_env followed by pydantic's
// list[str] check, exactly: the value is stripped; empty is []; a value
// starting with "[" is JSON whose elements must all be strings (kept as they
// are: not stripped, blanks kept); anything else is a comma list with each
// item stripped and blanks dropped. Python: ADMIN_SUBJECTS='["a"," b ",""]'
// -> ['a', ' b ', ”], 'a, b ,,c' -> ['a', 'b', 'c'], '"x"' -> ['"x"'],
// 'null' -> ['null'], '[1]' -> string_type.
func SplitListEnv(v string) ([]string, error) {
	s := strings.TrimSpace(v)
	if s == "" {
		return []string{}, nil
	}
	if strings.HasPrefix(s, "[") {
		var raw []any
		if err := json.Unmarshal([]byte(s), &raw); err != nil {
			return nil, fmt.Errorf("starts like a JSON array but is not valid JSON: %v", err)
		}
		return stringElems(raw)
	}
	out := []string{}
	for _, e := range strings.Split(s, ",") {
		if e = strings.TrimSpace(e); e != "" {
			out = append(out, e)
		}
	}
	return out, nil
}

// SplitURLList is the ctl's form of _split_list_env for `env set-surface`:
// a JSON array, or a comma list with the blanks dropped — stricter than
// Python (an empty list and an element holding a comma are refused, JSON
// elements are trimmed). Moved from internal/ctl/settings/surface.go
// (splitURLList) unchanged, error texts included.
func SplitURLList(key, v string) ([]string, error) {
	var out []string
	if strings.HasPrefix(v, "[") {
		var arr []string
		if err := json.Unmarshal([]byte(v), &arr); err != nil {
			return nil, fmt.Errorf("%s: %q starts like a JSON array but is not an array of strings: %v", key, v, err)
		}
		for _, e := range arr {
			if e = strings.TrimSpace(e); e != "" {
				out = append(out, e)
			}
		}
	} else {
		for _, e := range strings.Split(v, ",") {
			if e = strings.TrimSpace(e); e != "" {
				out = append(out, e)
			}
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s: the list is empty; use `env unset-surface` to remove the key", key)
	}
	for _, e := range out {
		if strings.Contains(e, ",") {
			return nil, fmt.Errorf("%s: element %q contains a comma, which the comma form cannot carry", key, e)
		}
	}
	return out, nil
}

func stringElems(raw []any) ([]string, error) {
	out := make([]string, 0, len(raw))
	for i, e := range raw {
		s, ok := e.(string)
		if !ok {
			return nil, fmt.Errorf("element %d is not a string", i)
		}
		out = append(out, s)
	}
	return out, nil
}

// errNull marks a JSON-decoded value that is the literal `null`:
// pydantic-settings then uses the field's default (Python: API_KEYS='null'
// -> [], TENANT_COLLECTIONS='null' -> {}).
var errNull = errors.New("null")

// decodeJSON is pydantic-settings' decode_complex_value: json.loads of the
// raw value. Empty or non-JSON is a SettingsError at start-up.
func decodeJSON(v string) (any, error) {
	var raw any
	if err := json.Unmarshal([]byte(v), &raw); err != nil {
		return nil, fmt.Errorf("is not valid JSON (pydantic-settings JSON-decodes this field)")
	}
	if raw == nil {
		return nil, errNull
	}
	return raw, nil
}

// ParseJSONList decodes a `list[str]` field (API_KEYS, ALLOWED_ORIGINS).
func ParseJSONList(v string) ([]string, error) {
	raw, err := decodeJSON(v)
	if err != nil {
		return nil, err
	}
	arr, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("must be a JSON array of strings")
	}
	return stringElems(arr)
}

// ParseJSONMap decodes a `dict[str, str]` field. A non-string value is
// refused (pydantic's lax mode does not turn 1 or null into a string).
func ParseJSONMap(v string) (map[string]string, error) {
	raw, err := decodeJSON(v)
	if err != nil {
		return nil, err
	}
	obj, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("must be a JSON object of strings")
	}
	out := make(map[string]string, len(obj))
	for k, e := range obj {
		s, ok := e.(string)
		if !ok {
			return nil, fmt.Errorf("the value of %q is not a string", k)
		}
		out[k] = s
	}
	return out, nil
}

// ParseJSONListMap decodes a `dict[str, list[str]]` field.
func ParseJSONListMap(v string) (map[string][]string, error) {
	raw, err := decodeJSON(v)
	if err != nil {
		return nil, err
	}
	obj, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("must be a JSON object of string arrays")
	}
	out := make(map[string][]string, len(obj))
	for k, e := range obj {
		arr, ok := e.([]any)
		if !ok {
			return nil, fmt.Errorf("the value of %q is not an array", k)
		}
		elems, err := stringElems(arr)
		if err != nil {
			return nil, fmt.Errorf("%q: %v", k, err)
		}
		out[k] = elems
	}
	return out, nil
}

// ParseEnum is a str field validator restricting the value to allowed;
// with fold the value is stripped and lower-cased first and the result is
// the folded form (config.py's QDRANT_VECTOR_DATATYPE, RERANKER_PROVIDER,
// RERANKER_FALLBACK, EMBEDDING_INPUT_OVERFLOW, DUPLICATE_POLICY all do
// that; CHUNK_METHOD compares verbatim).
func ParseEnum(v string, allowed []string, fold bool) (string, error) {
	s := v
	if fold {
		s = strings.ToLower(strings.TrimSpace(v))
	}
	for _, a := range allowed {
		if s == a {
			return s, nil
		}
	}
	return "", fmt.Errorf("%q is not one of %s", v, strings.Join(allowed, "|"))
}

// Constants of python/ragstack/embed_input.py.
const (
	extraBodyMaxBytes = 4096 // EXTRA_BODY_MAX_BYTES
	prefixMaxChars    = 2000 // PREFIX_MAX_CHARS
)

// normalizeOps is embed_input.NORMALIZE_OPS, in application order.
var normalizeOps = []string{"strip_whitespace", "uppercase"}

// ParseExtraBody is embed_input.validate_extra_body on a string: stripped;
// empty is {}; otherwise a JSON object that sets neither `model` nor `input`,
// holds only finite numbers, carries no credential-like key at any depth and
// is at most 4096 bytes of compact JSON. Numbers are kept as json.Number so
// the body is forwarded with the digits the operator wrote.
func ParseExtraBody(v string) (map[string]any, error) {
	s := strings.TrimSpace(v)
	if s == "" {
		return map[string]any{}, nil
	}
	if !json.Valid([]byte(s)) {
		return nil, fmt.Errorf("embedding_extra_body is not valid JSON")
	}
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var raw any
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("embedding_extra_body is not valid JSON")
	}
	obj, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("embedding_extra_body must be a JSON object")
	}
	var reserved []string
	for _, k := range []string{"input", "model"} {
		if _, ok := obj[k]; ok {
			reserved = append(reserved, k)
		}
	}
	if len(reserved) > 0 {
		return nil, fmt.Errorf("embedding_extra_body may not set %v: the embedding client sets `model` and `input` itself", reserved)
	}
	if p := nonFinite(obj, "$"); p != "" {
		// Python: json.loads turns 1e400 into inf, which _check_json_value refuses.
		return nil, fmt.Errorf("embedding_extra_body: %s is not a finite number", p)
	}
	if p := credentialPaths(obj, ""); len(p) > 0 {
		sort.Strings(p)
		return nil, fmt.Errorf("embedding_extra_body may not carry credential-like keys %v: it is shown by GET /v1/config and the collection listing", p)
	}
	n, err := compactSize(obj)
	if err != nil {
		return nil, fmt.Errorf("embedding_extra_body is not encodable JSON")
	}
	if n > extraBodyMaxBytes {
		return nil, fmt.Errorf("embedding_extra_body is %d bytes of JSON; the cap is %d", n, extraBodyMaxBytes)
	}
	return obj, nil
}

func nonFinite(v any, path string) string {
	switch o := v.(type) {
	case json.Number:
		f, err := strconv.ParseFloat(o.String(), 64)
		if err != nil && !errors.Is(err, strconv.ErrRange) || math.IsInf(f, 0) || math.IsNaN(f) {
			return path
		}
	case map[string]any:
		for _, k := range sortedKeys(o) {
			if p := nonFinite(o[k], path+"."+k); p != "" {
				return p
			}
		}
	case []any:
		for i, e := range o {
			if p := nonFinite(e, fmt.Sprintf("%s[%d]", path, i)); p != "" {
				return p
			}
		}
	}
	return ""
}

// compactSize is embed_input.extra_body_size: UTF-8 bytes of compact JSON,
// no ASCII or HTML escaping. Go escapes U+2028/U+2029 and keeps a number's
// literal digits where Python prints its float repr ("1e3" vs "1000.0"), so
// the count can differ from Python's by a few bytes near the cap.
func compactSize(v any) (int, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return 0, err
	}
	return len(bytes.TrimRight(buf.Bytes(), "\n")), nil
}

// Python's symbol_glossary_llm._SECRET_KEYS / _SECRET_SUFFIXES.
var (
	secretKeys = map[string]bool{"api_key": true, "apikey": true, "authorization": true, "auth": true,
		"token": true, "secret": true, "password": true, "passwd": true, "bearer": true,
		"credential": true, "credentials": true, "x_api_key": true, "key": true}
	secretSuffixes = []string{"_token", "_secret", "_password", "_api_key", "_apikey", "_key",
		"_authorization", "_credential", "_credentials"}
)

func isLowerOrDigit(b byte) bool { return b >= 'a' && b <= 'z' || b >= '0' && b <= '9' }
func isUpper(b byte) bool        { return b >= 'A' && b <= 'Z' }

// secretLike is symbol_glossary_llm._secret_like: camelCase boundaries
// become "_" (Python's lookaround regex, evaluated on the original string),
// then lower-case, "-" -> "_", then the name and suffix lists.
func secretLike(key string) bool {
	k := strings.TrimSpace(key)
	var b strings.Builder
	for i := 0; i < len(k); i++ {
		if i > 0 && isUpper(k[i]) && (isLowerOrDigit(k[i-1]) ||
			isUpper(k[i-1]) && i+1 < len(k) && k[i+1] >= 'a' && k[i+1] <= 'z') {
			b.WriteByte('_')
		}
		b.WriteByte(k[i])
	}
	s := strings.ReplaceAll(strings.ToLower(b.String()), "-", "_")
	if secretKeys[s] {
		return true
	}
	for _, suf := range secretSuffixes {
		if strings.HasSuffix(s, suf) {
			return true
		}
	}
	return false
}

// credentialPaths is embed_input.credential_paths.
func credentialPaths(v any, path string) []string {
	var out []string
	switch o := v.(type) {
	case map[string]any:
		for _, k := range sortedKeys(o) {
			here := k
			if path != "" {
				here = path + "." + k
			}
			if secretLike(k) {
				out = append(out, here)
			}
			out = append(out, credentialPaths(o[k], here)...)
		}
	case []any:
		for i, e := range o {
			out = append(out, credentialPaths(e, fmt.Sprintf("%s[%d]", path, i))...)
		}
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ParsePrefix is embed_input.decode_prefix_setting + validate_prefix: a value
// that starts AND ends with `"` (and is at least 2 long) is decoded as a JSON
// string, so a tenant.env can carry surrounding whitespace
// (EMBEDDING_QUERY_PREFIX='"query: "' -> "query: "); anything else is taken
// verbatim ('"x' stays '"x'). The result is at most 2000 characters (code
// points) with no control character but tab and newline.
func ParsePrefix(name, v string) (string, error) {
	if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
		var decoded string
		if err := json.Unmarshal([]byte(v), &decoded); err != nil {
			return "", fmt.Errorf("embedding prefix is not a valid JSON string")
		}
		v = decoded
	}
	if n := utf8.RuneCountInString(v); n > prefixMaxChars {
		return "", fmt.Errorf("%s is %d characters; the cap is %d", name, n, prefixMaxChars)
	}
	for i, c := range []rune(v) {
		if (c < 0x20 || c == 0x7f) && c != '\t' && c != '\n' {
			return "", fmt.Errorf("%s contains the control character U+%04X at position %d; only tab and newline are allowed", name, c, i)
		}
	}
	return v, nil
}

// ParseNormalize is embed_input.validate_normalize on a string: stripped;
// empty is []; "[" starts a JSON array of strings, anything else is a comma
// list; every op (stripped) must be strip_whitespace or uppercase; the
// result is deduplicated, in application order.
func ParseNormalize(v string) ([]string, error) {
	s := strings.TrimSpace(v)
	if s == "" {
		return []string{}, nil
	}
	var items []string
	if strings.HasPrefix(s, "[") {
		var raw []any
		if err := json.Unmarshal([]byte(s), &raw); err != nil {
			return nil, fmt.Errorf("embedding_input_normalize is not valid JSON")
		}
		for _, r := range raw {
			str, ok := r.(string)
			if !ok {
				return nil, fmt.Errorf("embedding_input_normalize: %v is not one of %s", r, strings.Join(normalizeOps, "|"))
			}
			items = append(items, str)
		}
	} else {
		for _, part := range strings.Split(s, ",") {
			if p := strings.TrimSpace(part); p != "" {
				items = append(items, p)
			}
		}
	}
	seen := map[string]bool{}
	for _, it := range items {
		op := strings.TrimSpace(it)
		ok := false
		for _, known := range normalizeOps {
			ok = ok || op == known
		}
		if !ok {
			return nil, fmt.Errorf("embedding_input_normalize: %q is not one of %s", it, strings.Join(normalizeOps, "|"))
		}
		seen[op] = true
	}
	out := []string{}
	for _, op := range normalizeOps {
		if seen[op] {
			out = append(out, op)
		}
	}
	return out, nil
}

// URLAllowed is config.py's url_allowed, the MODEL_URL_ALLOWLIST gate: fail
// closed on an empty list; match parsed scheme and host (both lower-cased,
// as urlsplit does), and the port when the entry pins one. A malformed URL
// or port is refused.
func URLAllowed(raw string, allowlist []string) bool {
	if len(allowlist) == 0 {
		return false
	}
	scheme, host, port, ok := splitURL(raw)
	if !ok || scheme == "" || host == "" {
		return false
	}
	for _, prefix := range allowlist {
		ps, ph, pp, ok := splitURL(prefix)
		if !ok {
			return false // Python: the ValueError aborts the whole check
		}
		if scheme != ps || host != ph {
			continue
		}
		if pp >= 0 && port != pp {
			continue
		}
		return true
	}
	return false
}

// splitURL returns lower-cased scheme and host and the port (-1 if none).
func splitURL(raw string) (scheme, host string, port int, ok bool) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", 0, false
	}
	port = -1
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || n > 65535 {
			return "", "", 0, false
		}
		port = n
	}
	return strings.ToLower(u.Scheme), strings.ToLower(u.Hostname()), port, true
}
