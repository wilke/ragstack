package vector

import (
	"errors"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ragstack/ragstack/internal/tenantapi/filters"
)

// ErrNonFinite is returned for a NaN or infinite query vector component or
// score threshold. pydantic-core would write null and Qdrant would answer
// 400; Go refuses before sending.
var ErrNonFinite = errors.New("vector: a NaN or infinite float cannot be sent to Qdrant")

// appendPyFloat writes f as pydantic-core (serde_json) does: plain decimal
// for 1e-5 <= |f| < 1e16 with a ".0" on integral values, otherwise the
// shortest scientific form with an explicit exponent sign and no padding
// (1e-7, 1.5e+16). The digits are the shortest round-trip digits, which Go's
// strconv and Python's repr agree on.
func appendPyFloat(b []byte, f float64) ([]byte, error) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return b, ErrNonFinite
	}
	if f == 0 {
		if math.Signbit(f) {
			return append(b, "-0.0"...), nil
		}
		return append(b, "0.0"...), nil
	}
	s := strconv.FormatFloat(f, 'e', -1, 64) // [-]d[.ddd]e±XX
	neg := s[0] == '-'
	if neg {
		s = s[1:]
	}
	ePos := strings.IndexByte(s, 'e')
	mant, expText := s[:ePos], s[ePos+1:]
	exp, _ := strconv.Atoi(expText)
	digits := strings.Replace(mant, ".", "", 1)
	if neg {
		b = append(b, '-')
	}
	if exp >= -5 && exp <= 15 {
		if exp >= 0 {
			if len(digits) <= exp+1 {
				b = append(b, digits...)
				b = append(b, strings.Repeat("0", exp+1-len(digits))...)
				return append(b, ".0"...), nil
			}
			b = append(b, digits[:exp+1]...)
			b = append(b, '.')
			return append(b, digits[exp+1:]...), nil
		}
		b = append(b, "0."...)
		b = append(b, strings.Repeat("0", -exp-1)...)
		return append(b, digits...), nil
	}
	b = append(b, digits[0])
	if len(digits) > 1 {
		b = append(b, '.')
		b = append(b, digits[1:]...)
	}
	b = append(b, 'e')
	if exp >= 0 {
		b = append(b, '+')
	} else {
		b = append(b, '-')
		exp = -exp
	}
	return strconv.AppendInt(b, int64(exp), 10), nil
}

const hexDigits = "0123456789abcdef"

// appendPyString writes s as serde_json does: '"' and '\\' escaped, \b \f
// \n \r \t, other C0 controls as \u00xx (lower-case hex), everything else
// (DEL, U+2028, '<', '&', non-ASCII) raw UTF-8. Invalid UTF-8 is written as
// U+FFFD (a Go string from encoding/json never holds any). Parity note: for
// a lone surrogate Python raises (pydantic-core / httpx cannot encode it)
// and the request fails, where Go sends U+FFFD; see the package doc.
func appendPyString(b []byte, s string) []byte {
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
			b = utf8.AppendRune(b, utf8.RuneError)
		} else {
			b = append(b, s[i:i+size]...)
		}
		i += size
	}
	return append(b, '"')
}

func appendScalar(b []byte, v filters.Scalar) []byte {
	switch v.Kind() {
	case filters.KindString:
		return appendPyString(b, v.Str())
	case filters.KindInt:
		return append(b, v.IntText()...)
	case filters.KindBool:
		return strconv.AppendBool(b, v.Bool())
	}
	return append(b, "null"...) // unreachable: filters never builds one
}

func appendCond(b []byte, c filters.Cond) []byte {
	b = append(b, `{"key":`...)
	b = appendPyString(b, c.Key())
	if c.Op() == filters.In {
		b = append(b, `,"match":{"any":[`...)
		for i, v := range c.Values() {
			if i > 0 {
				b = append(b, ',')
			}
			b = appendScalar(b, v)
		}
		return append(b, "]}}"...)
	}
	b = append(b, `,"match":{"value":`...)
	b = appendScalar(b, c.Value())
	return append(b, "}}"...)
}

// appendFilter is _build_filter over a Scoped: must from Clauses' must,
// must_not from its mustNot, omitted when empty. The Scoped's error
// (filters.ErrUnscoped) is returned and nothing is written. Parity note: Go
// is stricter than _build_filter on two shapes. An empty filter dict is
// filter=None in Python (an unfiltered read) and a negation-only dict is a
// must_not-only Filter (no tenant clause); here an empty must is refused
// with ErrUnscoped, and neither shape can be a Scoped. See the package doc.
func appendFilter(b []byte, scope filters.Scoped) ([]byte, error) {
	must, mustNot, err := scope.Clauses()
	if err != nil {
		return b, err
	}
	if len(must) == 0 {
		// Clauses guarantees the tenant condition; re-assert, fail closed.
		return b, filters.ErrUnscoped
	}
	b = append(b, `{"must":[`...)
	for i, c := range must {
		if i > 0 {
			b = append(b, ',')
		}
		b = appendCond(b, c)
	}
	b = append(b, ']')
	if len(mustNot) > 0 {
		b = append(b, `,"must_not":[`...)
		for i, c := range mustNot {
			if i > 0 {
				b = append(b, ',')
			}
			b = appendCond(b, c)
		}
		b = append(b, ']')
	}
	return append(b, '}'), nil
}

// searchBody is QueryRequest(query=vector, filter, params, score_threshold,
// limit, with_vector=False, with_payload=True) in pydantic field order.
func searchBody(scope filters.Scoped, q Query, hnswEF *int) ([]byte, error) {
	b := make([]byte, 0, 64+len(q.Vector)*20)
	b = append(b, `{"query":{"nearest":[`...)
	var err error
	for i, f := range q.Vector {
		if i > 0 {
			b = append(b, ',')
		}
		if b, err = appendPyFloat(b, f); err != nil {
			return nil, err
		}
	}
	b = append(b, `]},"filter":`...)
	if b, err = appendFilter(b, scope); err != nil {
		return nil, err
	}
	if hnswEF != nil {
		b = append(b, `,"params":{"hnsw_ef":`...)
		b = strconv.AppendInt(b, int64(*hnswEF), 10)
		b = append(b, '}')
	}
	if q.ScoreThreshold != nil {
		b = append(b, `,"score_threshold":`...)
		if b, err = appendPyFloat(b, *q.ScoreThreshold); err != nil {
			return nil, err
		}
	}
	b = append(b, `,"limit":`...)
	b = strconv.AppendInt(b, int64(q.TopK), 10)
	return append(b, `,"with_vector":false,"with_payload":true}`...), nil
}

// retrieveBody is PointRequest(ids, with_payload=True, with_vector=False).
func retrieveBody(ids []string) []byte {
	b := append(make([]byte, 0, 16+len(ids)*39), `{"ids":[`...)
	for i, id := range ids {
		if i > 0 {
			b = append(b, ',')
		}
		b = appendPyString(b, id)
	}
	return append(b, `],"with_payload":true,"with_vector":false}`...)
}

// countBody is CountRequest(filter, exact).
func countBody(scope filters.Scoped, exact bool) ([]byte, error) {
	b, err := appendFilter(append(make([]byte, 0, 96), `{"filter":`...), scope)
	if err != nil {
		return nil, err
	}
	b = append(b, `,"exact":`...)
	b = strconv.AppendBool(b, exact)
	return append(b, '}'), nil
}
