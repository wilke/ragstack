package embed

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Python-compatible JSON for request bodies. httpx serialises `json=` with
// json.dumps(..., ensure_ascii=False, separators=(",", ":"),
// allow_nan=False) (httpx 0.28 `_content.encode_json`), so Go must produce
// the same bytes: no spaces, raw non-ASCII (U+2028/U+2029 and DEL too, which
// encoding/json escapes or not differently), Python's float repr, and an
// int literal re-spelled as Python's int() would.
//
// Key order: a Go map has none, so objects are written with sorted keys.
// Python keeps insertion order, which is the stored order: SQLite registry
// rows are written with sort_keys=True (collection_store.py:1559), so they
// match; an env value or a JSON-file registry row written with unsorted keys
// is the one case where Go's bytes differ from Python's, in key order only.

// orderedField is one key of a body whose key order is fixed by the caller.
type orderedField struct {
	key string
	val any
}

// encodeOrdered writes {k1:v1,k2:v2,...} in the given order.
func encodeOrdered(fields []orderedField) ([]byte, error) {
	b := []byte{'{'}
	for i, f := range fields {
		if i > 0 {
			b = append(b, ',')
		}
		b = appendPyString(b, f.key)
		b = append(b, ':')
		var err error
		if b, err = appendPyValue(b, f.val); err != nil {
			return nil, err
		}
	}
	return append(b, '}'), nil
}

// appendPyString is json.encoder.py_encode_basestring (ensure_ascii=False):
// `"` `\` and the C0 controls are escaped (\b \f \n \r \t by name, the rest
// as \u00XX in lower-case hex); everything else is written raw. Invalid UTF-8
// (impossible in a Python str) is written as U+FFFD.
func appendPyString(b []byte, s string) []byte {
	const hex = "0123456789abcdef"
	b = append(b, '"')
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			switch c {
			case '"':
				b = append(b, '\\', '"')
			case '\\':
				b = append(b, '\\', '\\')
			case '\n':
				b = append(b, '\\', 'n')
			case '\r':
				b = append(b, '\\', 'r')
			case '\t':
				b = append(b, '\\', 't')
			case '\b':
				b = append(b, '\\', 'b')
			case '\f':
				b = append(b, '\\', 'f')
			default:
				if c < 0x20 {
					b = append(b, '\\', 'u', '0', '0', hex[c>>4], hex[c&0xf])
				} else {
					b = append(b, c)
				}
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			b = utf8.AppendRune(b, utf8.RuneError)
		} else {
			b = append(b, s[i:i+size]...)
		}
		i += size
	}
	return append(b, '"')
}

// appendPyValue writes one JSON value the way json.dumps would after
// json.loads read it. Objects are written with sorted keys (see above).
func appendPyValue(b []byte, v any) ([]byte, error) {
	switch t := v.(type) {
	case nil:
		return append(b, "null"...), nil
	case bool:
		if t {
			return append(b, "true"...), nil
		}
		return append(b, "false"...), nil
	case string:
		return appendPyString(b, t), nil
	case json.Number:
		s, err := pyNumber(string(t))
		if err != nil {
			return nil, err
		}
		return append(b, s...), nil
	case float64:
		if math.IsInf(t, 0) || math.IsNaN(t) {
			return nil, fmt.Errorf("non-finite number in a JSON body")
		}
		return append(b, pyFloatRepr(t)...), nil
	case int:
		return strconv.AppendInt(b, int64(t), 10), nil
	case int64:
		return strconv.AppendInt(b, t, 10), nil
	case []string:
		b = append(b, '[')
		for i, e := range t {
			if i > 0 {
				b = append(b, ',')
			}
			b = appendPyString(b, e)
		}
		return append(b, ']'), nil
	case []any:
		b = append(b, '[')
		for i, e := range t {
			if i > 0 {
				b = append(b, ',')
			}
			var err error
			if b, err = appendPyValue(b, e); err != nil {
				return nil, err
			}
		}
		return append(b, ']'), nil
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b = append(b, '{')
		for i, k := range keys {
			if i > 0 {
				b = append(b, ',')
			}
			b = appendPyString(b, k)
			b = append(b, ':')
			var err error
			if b, err = appendPyValue(b, t[k]); err != nil {
				return nil, err
			}
		}
		return append(b, '}'), nil
	}
	return nil, fmt.Errorf("unsupported JSON value %T", v)
}

// pyNumber re-spells a JSON number literal as Python's json.dumps(json.loads)
// does: a literal with '.', 'e' or 'E' is a float (repr), anything else an
// int ("-0" becomes "0"; big ints keep every digit).
func pyNumber(lit string) (string, error) {
	if strings.ContainsAny(lit, ".eE") {
		f, err := strconv.ParseFloat(lit, 64)
		if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
			return "", fmt.Errorf("number %q is not a finite float", lit)
		}
		return pyFloatRepr(f), nil
	}
	digits := strings.TrimPrefix(lit, "-")
	if digits == "" || strings.Trim(digits, "0123456789") != "" {
		return "", fmt.Errorf("number %q is not a JSON number", lit)
	}
	if strings.Trim(digits, "0") == "" {
		return "0", nil
	}
	return lit, nil
}

// pyFloatRepr is Python's repr(float) (float_repr_style "short"): the
// shortest round-tripping digits, in fixed notation when the decimal
// exponent is in [-4, 16), else d.ddde±XX; a fixed integral value keeps ".0".
func pyFloatRepr(f float64) string {
	if f == 0 {
		if math.Signbit(f) {
			return "-0.0"
		}
		return "0.0"
	}
	s := strconv.FormatFloat(f, 'e', -1, 64) // [-]d[.ddd]e±XX
	neg := s[0] == '-'
	if neg {
		s = s[1:]
	}
	epos := strings.IndexByte(s, 'e')
	mant, expPart := s[:epos], s[epos+1:]
	exp, _ := strconv.Atoi(expPart)
	digits := strings.Replace(mant, ".", "", 1)
	var out string
	if exp >= -4 && exp < 16 {
		decpt := exp + 1
		switch {
		case decpt <= 0:
			out = "0." + strings.Repeat("0", -decpt) + digits
		case decpt >= len(digits):
			out = digits + strings.Repeat("0", decpt-len(digits)) + ".0"
		default:
			out = digits[:decpt] + "." + digits[decpt:]
		}
	} else {
		out = digits[:1]
		if len(digits) > 1 {
			out += "." + digits[1:]
		}
		sign := "+"
		if exp < 0 {
			sign = "-"
			exp = -exp
		}
		e := strconv.Itoa(exp)
		if len(e) < 2 {
			e = "0" + e
		}
		out += "e" + sign + e
	}
	if neg {
		return "-" + out
	}
	return out
}

// pyRepr is Python's repr() of a str, for messages that quote a value the
// way Python's f"{x!r}" does: single quotes unless the text has a single
// quote and no double quote; backslash, the quote, \t \n \r and other
// non-printable characters escaped.
func pyRepr(s string) string {
	q := byte('\'')
	if strings.ContainsRune(s, '\'') && !strings.ContainsRune(s, '"') {
		q = '"'
	}
	var b strings.Builder
	b.WriteByte(q)
	for _, r := range s {
		switch {
		case r == rune(q) || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte(q)
	return b.String()
}
