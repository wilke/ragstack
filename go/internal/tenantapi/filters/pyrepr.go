package filters

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The refusal texts embed Python's repr() of the offending key and value
// (`{key!r}`, `{value!r}` in stores/filters.py), so the value as Python's
// json.loads would have produced it is rendered here the way CPython 3.12
// renders it. Go 1.23 and CPython 3.12 both use Unicode 15.0, and
// unicode.IsPrint (L, M, N, P, S, plus U+0020) is the same class as
// str.isprintable, so string escapes agree code point for code point.

// pyRepr renders a parsed JSON node as Python's repr of the json.loads value.
func pyRepr(n node) string {
	var b strings.Builder
	writeRepr(&b, n)
	return b.String()
}

func writeRepr(b *strings.Builder, n node) {
	switch n.t {
	case nStr:
		b.WriteString(pyStr(n.s))
	case nInt:
		b.WriteString(n.s) // canonical decimal, already normalised
	case nFloat:
		b.WriteString(pyFloat(n.f))
	case nBool:
		if n.b {
			b.WriteString("True")
		} else {
			b.WriteString("False")
		}
	case nNull:
		b.WriteString("None")
	case nList:
		b.WriteByte('[')
		for i, e := range n.list {
			if i > 0 {
				b.WriteString(", ")
			}
			writeRepr(b, e)
		}
		b.WriteByte(']')
	case nObj:
		b.WriteByte('{')
		for i, p := range n.obj {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(pyStr(p.k))
			b.WriteString(": ")
			writeRepr(b, p.v)
		}
		b.WriteByte('}')
	}
}

// pyTypeName is type(value).__name__ for the json.loads value.
func pyTypeName(n node) string {
	switch n.t {
	case nStr:
		return "str"
	case nInt:
		return "int"
	case nFloat:
		return "float"
	case nBool:
		return "bool"
	case nNull:
		return "NoneType"
	case nList:
		return "list"
	}
	return "dict"
}

// pyStr is CPython's unicode_repr: single quotes unless the text contains a
// single quote and no double quote; \\, the chosen quote, \t, \n and \r
// escaped; other non-printable code points as \xhh, \uhhhh or \Uhhhhhhhh.
func pyStr(s string) string {
	quote := byte('\'')
	if strings.IndexByte(s, '\'') >= 0 && strings.IndexByte(s, '"') < 0 {
		quote = '"'
	}
	var b strings.Builder
	b.WriteByte(quote)
	for _, r := range s {
		switch {
		case r == rune(quote) || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r < ' ' || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		case r < utf8.RuneSelf:
			b.WriteRune(r)
		case unicode.IsPrint(r):
			b.WriteRune(r)
		case r <= 0xff:
			fmt.Fprintf(&b, `\x%02x`, r)
		case r <= 0xffff:
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			fmt.Fprintf(&b, `\U%08x`, r)
		}
	}
	b.WriteByte(quote)
	return b.String()
}

// pyFloat is CPython's float repr: the shortest round-tripping digits, fixed
// notation with a ".0" when the decimal exponent is in [-4, 16), otherwise
// scientific with a signed, at-least-two-digit exponent.
func pyFloat(f float64) string {
	switch {
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	case math.IsNaN(f):
		return "nan"
	}
	e := strconv.FormatFloat(f, 'e', -1, 64) // e.g. "-1.5e-05", "1e+16"
	i := strings.IndexByte(e, 'e')
	exp, _ := strconv.Atoi(e[i+1:])
	if exp < -4 || exp >= 16 {
		return e // Go's 'e' form already matches: "1e+16", "5e-324"
	}
	s := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.ContainsAny(s, ".") {
		s += ".0"
	}
	return s
}
