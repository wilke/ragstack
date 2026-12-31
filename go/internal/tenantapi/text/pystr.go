package text

import (
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
)

// Python's str() and int() over a json.loads value, as the store applies
// them to _source fields (str(src.get("chunk_id", ...)), int(... or 0)).
// Values are decoded with UseNumber, so numbers arrive as json.Number.

var errNotInt = errors.New("not convertible to int")

// pyStr is str(v) for the scalar JSON values; an object or array (which a
// well-formed index never holds in these fields) is written as JSON, where
// Python would write its repr.
func pyStr(v any) string {
	switch t := v.(type) {
	case nil:
		return "None"
	case string:
		return t
	case bool:
		if t {
			return "True"
		}
		return "False"
	case json.Number:
		lit := t.String()
		if !strings.ContainsAny(lit, ".eE") {
			return canonicalInt(lit)
		}
		f, err := strconv.ParseFloat(lit, 64)
		if err != nil && !errors.Is(err, strconv.ErrRange) {
			return lit
		}
		return pyFloatRepr(f)
	case float64:
		return pyFloatRepr(t)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

// canonicalInt is str(int(lit)) for a JSON integer literal: "-0" → "0".
func canonicalInt(lit string) string {
	neg := strings.HasPrefix(lit, "-")
	d := strings.TrimLeft(strings.TrimPrefix(lit, "-"), "0")
	if d == "" {
		return "0"
	}
	if neg {
		return "-" + d
	}
	return d
}

// pyFloatRepr is repr(float): the shortest round-trip digits, positional
// for decimal exponents -4..15 (with ".0" when integral), else d.ddde±XX.
func pyFloatRepr(f float64) string {
	switch {
	case math.IsNaN(f):
		return "nan"
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	}
	e := strconv.FormatFloat(f, 'e', -1, 64) // -d.dddde±XX
	mant, exp, _ := strings.Cut(e, "e")
	x, _ := strconv.Atoi(exp)
	if x < -4 || x >= 16 {
		sign := "+"
		if x < 0 {
			sign, x = "-", -x
		}
		xs := strconv.Itoa(x)
		if len(xs) < 2 {
			xs = "0" + xs
		}
		return mant + "e" + sign + xs
	}
	s := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.Contains(s, ".") {
		s += ".0"
	}
	return s
}

// pyTruthy is Python's truthiness of a decoded JSON value.
func pyTruthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case string:
		return t != ""
	case json.Number:
		f, err := strconv.ParseFloat(t.String(), 64)
		return err != nil || f != 0
	case float64:
		return t != 0
	case []any:
		return len(t) > 0
	case map[string]any:
		return len(t) > 0
	}
	return true
}

// pyIntOr0 is int(v or 0): a falsy value is 0; a bool, an integer, a float
// (truncated) or a decimal string converts; anything else is an error
// (Python's ValueError/TypeError, a 500).
func pyIntOr0(v any) (int64, error) {
	if !pyTruthy(v) {
		return 0, nil
	}
	switch t := v.(type) {
	case bool:
		return 1, nil // falsy False was handled above
	case json.Number:
		lit := t.String()
		if !strings.ContainsAny(lit, ".eE") {
			i, err := strconv.ParseInt(lit, 10, 64)
			if err != nil {
				return 0, errNotInt
			}
			return i, nil
		}
		f, err := strconv.ParseFloat(lit, 64)
		if err != nil || math.IsInf(f, 0) || math.IsNaN(f) || math.Abs(f) >= 9.2e18 {
			return 0, errNotInt
		}
		return int64(f), nil
	case string:
		s := strings.TrimSpace(t)
		i, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return 0, errNotInt
		}
		return i, nil
	}
	return 0, errNotInt
}
