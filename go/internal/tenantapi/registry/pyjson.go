package registry

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
)

// Python-compatible JSON. The registry's identity strings (chunk descriptor,
// role identity, spec hash, physical collection names) are hashes over
// json.dumps output, so Go must produce the same bytes Python does: Python's
// float repr, Python's escaping, sorted keys. Values come from decodeJSON,
// which keeps numbers as json.Number in Python's canonical spelling.

// decodeJSON parses one JSON document the way json.loads does for the values
// the registry stores: objects become map[string]any, arrays []any, numbers a
// json.Number spelled as Python would re-serialise it (an int literal stays an
// int; anything with '.', 'e' or 'E' is a float, re-spelled with repr). A
// float literal that overflows to infinity is refused: every registry writer
// serialises with allow_nan=False or validates finiteness.
func decodeJSON(text string) (any, error) {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, fmt.Errorf("extra data after the JSON value")
	}
	return canonNumbers(v)
}

func canonNumbers(v any) (any, error) {
	switch t := v.(type) {
	case json.Number:
		return canonNumber(t)
	case []any:
		for i := range t {
			c, err := canonNumbers(t[i])
			if err != nil {
				return nil, err
			}
			t[i] = c
		}
		return t, nil
	case map[string]any:
		for k, e := range t {
			c, err := canonNumbers(e)
			if err != nil {
				return nil, err
			}
			t[k] = c
		}
		return t, nil
	}
	return v, nil
}

func canonNumber(n json.Number) (json.Number, error) {
	s := string(n)
	if !strings.ContainsAny(s, ".eE") {
		if s == "-0" {
			return "0", nil
		}
		return n, nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsInf(f, 0) {
		return "", fmt.Errorf("number %s is not a finite float", s)
	}
	return json.Number(pyFloatRepr(f)), nil
}

// isIntNumber reports whether n is a JSON number Python decodes as int.
func isIntNumber(n json.Number) bool { return !strings.ContainsAny(string(n), ".eE") }

// pyFloatRepr is Python's repr(float): the shortest round-tripping digits,
// fixed notation for decimal exponents in [-4, 16), scientific otherwise
// with an exponent of at least two digits.
func pyFloatRepr(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	}
	e := strconv.FormatFloat(f, 'e', -1, 64) // [-]d[.ddd]e±XX
	neg := strings.HasPrefix(e, "-")
	if neg {
		e = e[1:]
	}
	mant, expStr, _ := strings.Cut(e, "e")
	exp, _ := strconv.Atoi(expStr)
	digits := strings.Replace(mant, ".", "", 1)
	var out string
	if exp >= -4 && exp < 16 {
		if exp >= 0 {
			if len(digits) <= exp+1 {
				out = digits + strings.Repeat("0", exp+1-len(digits)) + ".0"
			} else {
				out = digits[:exp+1] + "." + digits[exp+1:]
			}
		} else {
			out = "0." + strings.Repeat("0", -exp-1) + digits
		}
	} else {
		out = digits[:1]
		if len(digits) > 1 {
			out += "." + digits[1:]
		}
		sign := "+"
		if exp < 0 {
			sign, exp = "-", -exp
		}
		out += fmt.Sprintf("e%s%02d", sign, exp)
	}
	if neg {
		return "-" + out
	}
	return out
}

// pyDumps is json.dumps(v, sort_keys=sortKeys, separators=(",", ":"),
// ensure_ascii=ensureASCII) for the value shapes decodeJSON produces (plus
// Go ints and float64s, which the naming helpers pass).
func pyDumps(v any, sortKeys, ensureASCII bool) (string, error) {
	var b bytes.Buffer
	if err := pyEncode(&b, v, sortKeys, ensureASCII); err != nil {
		return "", err
	}
	return b.String(), nil
}

func pyEncode(b *bytes.Buffer, v any, sortKeys, ensureASCII bool) error {
	switch t := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if t {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case string:
		pyEncodeString(b, t, ensureASCII)
	case json.Number:
		if isIntNumber(t) {
			b.WriteString(string(t))
		} else {
			f, err := strconv.ParseFloat(string(t), 64)
			if err != nil {
				return err
			}
			b.WriteString(pyFloatRepr(f))
		}
	case int:
		b.WriteString(strconv.Itoa(t))
	case int64:
		b.WriteString(strconv.FormatInt(t, 10))
	case float64:
		b.WriteString(pyFloatRepr(t))
	case []any:
		b.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				b.WriteByte(',')
			}
			if err := pyEncode(b, e, sortKeys, ensureASCII); err != nil {
				return err
			}
		}
		b.WriteByte(']')
	case []string:
		b.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				b.WriteByte(',')
			}
			pyEncodeString(b, e, ensureASCII)
		}
		b.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		if sortKeys {
			sort.Strings(keys) // byte order of UTF-8 == code point order == Python's
		}
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			pyEncodeString(b, k, ensureASCII)
			b.WriteByte(':')
			if err := pyEncode(b, t[k], sortKeys, ensureASCII); err != nil {
				return err
			}
		}
		b.WriteByte('}')
	default:
		return fmt.Errorf("pyDumps: unsupported type %T", v)
	}
	return nil
}

func pyEncodeString(b *bytes.Buffer, s string, ensureASCII bool) {
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			switch {
			case r < 0x20:
				fmt.Fprintf(b, `\u%04x`, r)
			case ensureASCII && r > 0x7e:
				if r > 0xffff {
					hi, lo := utf16.EncodeRune(r)
					fmt.Fprintf(b, `\u%04x\u%04x`, hi, lo)
				} else {
					fmt.Fprintf(b, `\u%04x`, r)
				}
			default:
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
}
