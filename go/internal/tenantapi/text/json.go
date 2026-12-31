package text

import (
	"encoding/json"
	"strconv"
	"unicode/utf8"
)

// The request bodies are written by hand, not by encoding/json, so that they
// are byte-equal to what elasticsearch-py sends: its JsonSerializer is
// json.dumps(data, ensure_ascii=False, separators=(",", ":")), with the
// body's keys in the order the Python code (and the client's generated
// search() signature) inserts them. encoding/json cannot do that: it sorts
// map keys and always escapes U+2028, U+2029 (and, by default, <, > and &).

// obj is a JSON object whose keys are written in slice order.
type obj []kv

type kv struct {
	k string
	v any
}

// arr is a JSON array.
type arr []any

// encode writes v. Supported: obj, arr, []string, string, bool, int,
// int64, json.Number (written verbatim) and nil.
func encode(v any) []byte {
	return appendValue(make([]byte, 0, 256), v)
}

func appendValue(b []byte, v any) []byte {
	switch t := v.(type) {
	case obj:
		b = append(b, '{')
		for i, p := range t {
			if i > 0 {
				b = append(b, ',')
			}
			b = appendString(b, p.k)
			b = append(b, ':')
			b = appendValue(b, p.v)
		}
		return append(b, '}')
	case arr:
		b = append(b, '[')
		for i, e := range t {
			if i > 0 {
				b = append(b, ',')
			}
			b = appendValue(b, e)
		}
		return append(b, ']')
	case []string:
		b = append(b, '[')
		for i, e := range t {
			if i > 0 {
				b = append(b, ',')
			}
			b = appendString(b, e)
		}
		return append(b, ']')
	case string:
		return appendString(b, t)
	case bool:
		if t {
			return append(b, "true"...)
		}
		return append(b, "false"...)
	case int:
		return strconv.AppendInt(b, int64(t), 10)
	case int64:
		return strconv.AppendInt(b, t, 10)
	case json.Number:
		return append(b, t...)
	case nil:
		return append(b, "null"...)
	}
	panic("text: unsupported JSON value type")
}

const hexDigits = "0123456789abcdef"

// appendString is json.dumps' py_encode_basestring (ensure_ascii=False):
// `"` `\` and the five short escapes \b \f \n \r \t, every other byte below
// 0x20 as \u00xx with lower-case hex, everything else raw UTF-8. Invalid
// UTF-8 is written as U+FFFD (Python would send a lone surrogate's
// surrogatepass bytes; Go strings decoded from JSON cannot hold one).
func appendString(b []byte, s string) []byte {
	b = append(b, '"')
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			switch c {
			case '"':
				b = append(b, '\\', '"')
			case '\\':
				b = append(b, '\\', '\\')
			case '\b':
				b = append(b, '\\', 'b')
			case '\f':
				b = append(b, '\\', 'f')
			case '\n':
				b = append(b, '\\', 'n')
			case '\r':
				b = append(b, '\\', 'r')
			case '\t':
				b = append(b, '\\', 't')
			default:
				if c < 0x20 {
					b = append(b, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&0xf])
				} else {
					b = append(b, c)
				}
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			b = append(b, "�"...)
		} else {
			b = append(b, s[i:i+size]...)
		}
		i += size
	}
	return append(b, '"')
}
