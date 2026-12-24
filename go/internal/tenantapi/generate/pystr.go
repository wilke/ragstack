package generate

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Python string behaviour the ported messages and text handling depend on.
// Lengths and offsets are in code points, as Python's len() and slicing
// count them.

// pyRepr is CPython's repr() of a str (unicode_repr): single quotes unless
// the text contains a single quote and no double quote; backslash, the
// chosen quote, \t, \n and \r escaped; other non-printable code points as
// \xhh, \uhhhh or \Uhhhhhhhh. (The same function as authz's and
// lifecycle's, which are unexported.)
func pyRepr(s string) string {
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

// pyListRepr is repr() of a list of str: "['a', 'b']".
func pyListRepr(items []string) string {
	parts := make([]string, len(items))
	for i, s := range items {
		parts[i] = pyRepr(s)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// pyIsSpace is str.isspace() for one code point.
func pyIsSpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0x1c, 0x1d, 0x1e, 0x1f, 0x85, 0xa0,
		0x1680, 0x2028, 0x2029, 0x202f, 0x205f, 0x3000:
		return true
	}
	return r >= 0x2000 && r <= 0x200a
}

// pyStrip is str.strip() with no argument.
func pyStrip(s string) string { return strings.TrimFunc(s, pyIsSpace) }

// pySplitLines is str.splitlines() (no keepends): \n, \r, \r\n, \v, \f,
// \x1c, \x1d, \x1e, \x85, U+2028 and U+2029 end a line; a trailing line end
// does not produce an empty last line.
func pySplitLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch r {
		case '\n', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
			out = append(out, s[start:i])
			i += size
			start = i
			continue
		case '\r':
			out = append(out, s[start:i])
			i += size
			if i < len(s) && s[i] == '\n' {
				i++
			}
			start = i
			continue
		}
		i += size
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

// runeLen is len() of a str.
func runeLen(s string) int { return utf8.RuneCountInString(s) }

// pyPrefix is s[:n] on code points with Python's slice rules (a negative n
// counts from the end).
func pyPrefix(s string, n int) string {
	r := []rune(s)
	n = clampIndex(n, len(r))
	return string(r[:n])
}

// pySuffix is s[-n:] for n > 0 on code points (n larger than the string is
// the whole string).
func pySuffix(s string, n int) string {
	r := []rune(s)
	start := clampIndex(-n, len(r))
	return string(r[start:])
}

// clampIndex resolves a Python slice bound i against a sequence of length n.
func clampIndex(i, n int) int {
	if i < 0 {
		i += n
		if i < 0 {
			i = 0
		}
	}
	if i > n {
		i = n
	}
	return i
}

// floorDiv is Python's // on ints.
func floorDiv(a, b int) int {
	q := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		q--
	}
	return q
}

// reasonMaxChars is observability.fallbacks.REASON_MAX_CHARS.
const reasonMaxChars = 200

var userinfoRE = regexp.MustCompile(`(\w+://)[^/\s@]+@`)

// DegradedReason is observability.fallbacks.degraded_reason for an error of
// this package: "Class: first line of the message", URL userinfo replaced
// by "***", control characters removed, at most 200 characters with an
// ellipsis. An error that is not this package's is named by its kind only
// ("Error:"), never by its text.
func DegradedReason(err error) string {
	class, msg := "Error", ""
	if e, ok := asError(err); ok {
		class, msg = e.Class, e.Msg
	}
	first := ""
	if t := pyStrip(msg); t != "" {
		if lines := pySplitLines(t); len(lines) > 0 {
			first = pyStrip(lines[0])
		}
	}
	first = stripControl(userinfoRE.ReplaceAllString(first, "${1}***@"))
	reason := class + ":"
	if first != "" {
		reason = class + ": " + first
	}
	if runeLen(reason) > reasonMaxChars {
		reason = pyPrefix(reason, reasonMaxChars-1) + "…"
	}
	return reason
}

// boundReason is _degrade's reason handling: reason[:200], then with a
// prefix f"{prefix}: {reason}"[:200].
func boundReason(prefix, reason string) string {
	reason = pyPrefix(reason, reasonMaxChars)
	if prefix != "" {
		reason = pyPrefix(prefix+": "+reason, reasonMaxChars)
	}
	return reason
}

// stripControl removes control characters and the Unicode line and
// paragraph separators from text that came from upstream.
func stripControl(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == 0x2028 || r == 0x2029 {
			return -1
		}
		return r
	}, s)
}
