package filters

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// OwnerField is the per-chunk tenant key (tenancy.OWNER_FIELD). A caller may
// send it; its value is validated and then replaced by the scope.
const OwnerField = "tenant_id"

// BoilerplateKey is the one key the server negates (ingestion/boilerplate.py).
const BoilerplateKey = "is_boilerplate"

// knownIntFields are metadata fields whose values must be integers
// (metadata_schema.KNOWN_INT_FIELDS): a string or a bool is refused, never
// coerced. Unexported so that no caller can change the grammar at run time.
var knownIntFields = map[string]bool{"year": true}

// payloadReserved are the Chunk fields popped out of a Qdrant payload before
// it becomes Chunk.metadata (stores/filters.py PAYLOAD_RESERVED).
var payloadReserved = map[string]bool{
	"chunk_id": true, "doc_id": true, "content": true, "start_char": true, "end_char": true,
}

// IsPayloadReserved reports whether key is one of PAYLOAD_RESERVED, the Chunk
// fields a get_chunks reader removes from a payload before calling Matches.
func IsPayloadReserved(key string) bool { return payloadReserved[key] }

// refusedChunkKeys is PAYLOAD_RESERVED | {"library_id"}: refused by get_chunks.
func refusedChunkKey(k string) bool { return payloadReserved[k] || k == "library_id" }

// MaxIntDigits is CPython's default int_max_str_digits: json.loads refuses an
// integer literal with more digits (sign excluded), and FastAPI answers that
// ValueError with 400 "There was an error parsing the body". The cap is
// applied before any big-number conversion, which is quadratic in the length.
const MaxIntDigits = 4300

// MaxDepth is the deepest nesting Parse and FromMap accept, counting the
// filters object itself as 1. Python's json.loads stops near the same depth
// with a RecursionError (it is C-stack bound; 9,997 measured for a bare
// filters object on CPython 3.12) and Go's encoding/json, which decodes the
// request body, stops at 10,000. Beyond it the answer is Python's
// RecursionError answer, a parse 400 (see Unparseable). Below it a nested
// value is still parsed in full, because the 400 text quotes its repr.
const MaxDepth = 10000

// parseBodyText is FastAPI's detail for a body json.loads raised a
// non-JSONDecodeError on (fastapi/routing.py), verbatim.
const parseBodyText = "There was an error parsing the body"

func unparseable() *Error { return &Error{Kind: Unparseable, msg: parseBodyText} }

// grammar is the sentence every value refusal ends with (_GRAMMAR), verbatim.
const grammar = "a filter value must be a string, an integer or a boolean, " +
	"or a list of strings or a list of integers — one type per list, booleans only " +
	"as scalars, an empty list matches nothing; floats, nulls, objects and nested " +
	"lists are not supported, and neither are range operators such as " +
	"{'gte': ...} — use exact values"

// ErrorKind tells the two Python exception types apart.
type ErrorKind uint8

const (
	// InvalidValue is InvalidFilterValue: a value outside the grammar.
	InvalidValue ErrorKind = iota + 1
	// UnknownKey is UnknownFilterKey: a key get_chunks can never match.
	UnknownKey
	// Unparseable is a filter Python's json.loads itself refuses with an
	// exception other than JSONDecodeError: an integer above MaxIntDigits
	// digits or nesting beyond MaxDepth. FastAPI answers 400 with the
	// detail "There was an error parsing the body"; Key is "".
	Unparseable
)

// Error is a client error. Every kind is answered 400 with
// {"detail": Error()} and no location; Key is the blamed key.
type Error struct {
	Kind ErrorKind
	Key  string
	msg  string
}

func (e *Error) Error() string { return e.msg }

// Status is the HTTP status the API answers with.
func (e *Error) Status() int { return 400 }

func invalid(key, reason string) *Error {
	return &Error{Kind: InvalidValue, Key: key,
		msg: "unsupported filter value for " + pyStr(key) + ": " + reason + "; " + grammar}
}

// ---------------------------------------------------------------------------
// Typed values

// Kind is a scalar's type.
type Kind uint8

const (
	KindNone Kind = iota // the element kind of an empty list
	KindString
	KindInt
	KindBool
)

// Scalar is one validated filter value: a string, an integer or a boolean.
type Scalar struct {
	kind Kind
	s    string // the string, or an integer's canonical decimal ("-0" → "0")
	b    bool
}

func (v Scalar) Kind() Kind { return v.kind }

// Str is the string value (KindString).
func (v Scalar) Str() string { return v.s }

// Bool is the boolean value (KindBool).
func (v Scalar) Bool() bool { return v.b }

// IntText is an integer's canonical decimal text (KindInt). Python admits
// integers of any size up to MaxIntDigits digits and passes them to the stores
// unchanged, and so does this package: the text may not fit in 64 bits (see
// Int64), and JSON() emits it verbatim. What a store does with such a value
// (Qdrant and ES refuse or clamp it) is the store's answer, as in Python.
func (v Scalar) IntText() string { return v.s }

// Int64 is the integer value and true when v is an integer that fits in an
// int64. Otherwise, including a KindInt beyond the int64 range, it is (0,
// false), never a clamped or truncated value.
func (v Scalar) Int64() (int64, bool) {
	if v.kind != KindInt {
		return 0, false
	}
	i, err := strconv.ParseInt(v.s, 10, 64)
	if err != nil {
		return 0, false
	}
	return i, true
}

// JSON is the value for a request body: string, json.Number or bool.
func (v Scalar) JSON() any {
	switch v.kind {
	case KindString:
		return v.s
	case KindInt:
		return json.Number(v.s)
	}
	return v.b
}

// StringScalar, IntScalar and BoolScalar build values for server-side use
// and tests; they cannot produce a tenant clause or a negation.
func StringScalar(s string) Scalar { return Scalar{kind: KindString, s: s} }
func IntScalar(i int64) Scalar     { return Scalar{kind: KindInt, s: strconv.FormatInt(i, 10)} }
func BoolScalar(b bool) Scalar     { return Scalar{kind: KindBool, b: b} }

// Op is a condition's operator.
type Op uint8

const (
	Eq    Op = iota + 1 // scalar equality (Qdrant match.value, ES term)
	In                  // list membership (Qdrant match.any, ES terms); empty matches nothing
	NotEq               // server-built negation (Qdrant/ES must_not); never from the wire

	opTenantSlot Op = 0x80 // where the caller put tenant_id; filled by Scope
)

// Cond is one condition. Fields are unexported so that no caller can build a
// tenant clause or a negation by hand.
type Cond struct {
	key  string
	op   Op
	val  Scalar
	vals []Scalar
	elem Kind
}

func (c Cond) Key() string { return c.key }
func (c Cond) Op() Op      { return c.op }

// Value is the scalar of an Eq or NotEq condition.
func (c Cond) Value() Scalar { return c.val }

// Values is a copy of an In condition's list (possibly empty, never nil).
func (c Cond) Values() []Scalar { return append([]Scalar{}, c.vals...) }

// ElemKind is an In list's element kind; KindNone for an empty list.
func (c Cond) ElemKind() Kind { return c.elem }

// Expr is a validated caller filter, in request key order. It has no tenant
// clause and cannot reach a store until Scope adds one: it exposes no
// conditions, so nothing a builder consumes can be had from it. The zero Expr
// is the empty filter.
type Expr struct {
	conds []Cond
}

// callerConds is the caller's conditions in order, without the tenant slot:
// an unscoped view, for this package's tests only.
func (e Expr) callerConds() []Cond {
	out := make([]Cond, 0, len(e.conds))
	for _, c := range e.conds {
		if c.op != opTenantSlot {
			out = append(out, c)
		}
	}
	return out
}

// Len is the number of keys the caller sent, tenant_id included.
func (e Expr) Len() int { return len(e.conds) }

// WithExcludeBoilerplate returns e plus `is_boilerplate != true`, the
// server-built condition of exclude_boilerplate (query.py
// _exclude_boilerplate). Like Python's {**filters, key: Not(True)}, a
// caller's own is_boilerplate condition is replaced in its position;
// otherwise the negation is appended.
func (e Expr) WithExcludeBoilerplate() Expr {
	not := Cond{key: BoilerplateKey, op: NotEq, val: BoolScalar(true)}
	out := append([]Cond{}, e.conds...)
	for i, c := range out {
		if c.key == BoilerplateKey {
			out[i] = not
			return Expr{out}
		}
	}
	return Expr{append(out, not)}
}

// ---------------------------------------------------------------------------
// Parsing

// Parse validates the raw JSON of a request's `filters` object, keeping key
// order (a repeated key keeps its first position and its last value, as
// json.loads does). Absent or empty raw is the empty filter.
//
// It reads JSON as json.loads does, not as encoding/json: the literals NaN,
// Infinity and -Infinity are floats, so they get the grammar's 400 like any
// float. An integer above MaxIntDigits digits or nesting beyond MaxDepth is an
// Unparseable *Error, found without converting the number and without
// descending further. Strings are decoded as encoding/json decodes them:
// invalid UTF-8 and lone surrogate escapes become U+FFFD where Python would
// keep a lone surrogate; such a value can only fail to match.
//
// Malformed JSON and a non-object are plain errors: the wire decoder answers
// those with a 422 first. Every grammar refusal is an *Error.
//
// Parse bounds depth and integer size, not the total input size: the plan
// sets no request-body limit, so that bound belongs to the HTTP layer
// (http.MaxBytesReader); Parse's work is linear in len(raw).
func Parse(raw json.RawMessage) (Expr, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return Expr{}, nil
	}
	p := &parser{b: raw}
	n, err := p.value(0)
	if err != nil {
		return Expr{}, err
	}
	p.skipWS()
	if p.i != len(p.b) {
		return Expr{}, p.syntax("trailing data after the value")
	}
	if n.t != nObj {
		return Expr{}, errors.New("filters: not a JSON object")
	}
	return fromPairs(n.obj)
}

// FromMap validates an already-decoded filters map, as wire.QueryRequest
// carries it (values string, json.Number, bool, nil, []any, map[string]any).
// A Go map has lost the request's key order, so keys are taken in sorted
// order: with two or more bad keys the blamed key can differ from Python's,
// and an object value's repr lists its keys sorted. Prefer Parse.
//
// The same MaxIntDigits and MaxDepth caps apply as in Parse.
func FromMap(m map[string]any) (Expr, error) {
	n, err := nodeOf(m, 0)
	if err != nil {
		return Expr{}, err
	}
	return fromPairs(n.obj)
}

func fromPairs(pairs []pair) (Expr, error) {
	conds := make([]Cond, 0, len(pairs))
	for _, p := range pairs {
		c, err := condOf(p.k, p.v)
		if err != nil {
			return Expr{}, err
		}
		conds = append(conds, c)
	}
	return Expr{conds}, nil
}

// condOf is validate_filter_values for one key: lists through _check_list,
// everything else through _check_value.
func condOf(key string, v node) (Cond, error) {
	if v.t == nList {
		vals, elem, err := checkList(key, v.list)
		if err != nil {
			return Cond{}, err
		}
		c := Cond{key: key, op: In, vals: vals, elem: elem}
		if key == OwnerField {
			c = Cond{key: key, op: opTenantSlot}
		}
		return c, nil
	}
	s, err := checkValue(key, v, false)
	if err != nil {
		return Cond{}, err
	}
	if key == OwnerField {
		return Cond{key: key, op: opTenantSlot}, nil
	}
	return Cond{key: key, op: Eq, val: s}, nil
}

// checkValue is _check_value, check for check and in the same order.
func checkValue(key string, v node, inList bool) (Scalar, error) {
	where := pyRepr(v)
	if inList {
		where = "list element " + where
	}
	if v.t == nObj {
		return Scalar{}, invalid(key, where+" is an object — range operators are not supported")
	}
	if v.t != nStr && v.t != nInt && v.t != nBool {
		return Scalar{}, invalid(key, where+" has unsupported type "+pyTypeName(v))
	}
	if knownIntFields[key] && v.t != nInt {
		return Scalar{}, invalid(key, where+" is a "+pyTypeName(v)+" but "+pyStr(key)+
			" is an integer field (values are matched by type, not coerced)")
	}
	switch v.t {
	case nStr:
		return StringScalar(v.s), nil
	case nInt:
		return Scalar{kind: KindInt, s: v.s}, nil
	}
	return BoolScalar(v.b), nil
}

// checkList is _check_list.
func checkList(key string, items []node) ([]Scalar, Kind, error) {
	out := make([]Scalar, 0, len(items))
	seen := map[string]bool{}
	for _, it := range items {
		s, err := checkValue(key, it, true)
		if err != nil {
			return nil, 0, err
		}
		if it.t == nBool {
			return nil, 0, invalid(key, "list element "+pyRepr(it)+" is a bool — booleans are scalar-only")
		}
		seen[pyTypeName(it)] = true
		out = append(out, s)
	}
	if len(seen) > 1 {
		kinds := make([]string, 0, len(seen))
		for k := range seen {
			kinds = append(kinds, k)
		}
		sort.Strings(kinds)
		return nil, 0, invalid(key, "list mixes "+strings.Join(kinds, " and ")+
			" values — a list must be all strings or all integers")
	}
	elem := KindNone
	if len(out) > 0 {
		elem = out[0].kind
	}
	return out, elem, nil
}

// ---------------------------------------------------------------------------
// The JSON tree, as json.loads would build it

type nodeType uint8

const (
	nStr nodeType = iota + 1
	nInt
	nFloat
	nBool
	nNull
	nList
	nObj
)

type pair struct {
	k string
	v node
}

type node struct {
	t    nodeType
	s    string // string value, or an integer's canonical decimal
	f    float64
	b    bool
	list []node
	obj  []pair
}

// parser reads one JSON value with json.loads's grammar: RFC 8259 plus the
// NaN, Infinity and -Infinity literals. Containers recurse at most MaxDepth
// deep; the depth is checked before a container is entered.
type parser struct {
	b []byte
	i int
}

func (p *parser) syntax(what string) error {
	return fmt.Errorf("filters: invalid JSON at offset %d: %s", p.i, what)
}

func (p *parser) skipWS() {
	for p.i < len(p.b) {
		switch p.b[p.i] {
		case ' ', '\t', '\n', '\r':
			p.i++
		default:
			return
		}
	}
}

func (p *parser) peek() byte {
	if p.i < len(p.b) {
		return p.b[p.i]
	}
	return 0
}

func (p *parser) value(depth int) (node, error) {
	p.skipWS()
	c := p.peek()
	switch {
	case c == '{' || c == '[':
		if depth+1 > MaxDepth {
			return node{}, unparseable()
		}
		if c == '{' {
			return p.object(depth + 1)
		}
		return p.array(depth + 1)
	case c == '"':
		s, err := p.str()
		return node{t: nStr, s: s}, err
	case c == 't':
		return p.lit("true", node{t: nBool, b: true})
	case c == 'f':
		return p.lit("false", node{t: nBool})
	case c == 'n':
		return p.lit("null", node{t: nNull})
	case c == 'N':
		return p.lit("NaN", node{t: nFloat, f: math.NaN()})
	case c == 'I':
		return p.lit("Infinity", node{t: nFloat, f: math.Inf(1)})
	case c == '-' && p.i+1 < len(p.b) && p.b[p.i+1] == 'I':
		return p.lit("-Infinity", node{t: nFloat, f: math.Inf(-1)})
	case c == '-' || isDigit(c):
		return p.number()
	case c == 0 && p.i == len(p.b):
		return node{}, p.syntax("unexpected end of input")
	}
	return node{}, p.syntax(fmt.Sprintf("unexpected character %q", c))
}

func (p *parser) lit(word string, n node) (node, error) {
	if !bytes.HasPrefix(p.b[p.i:], []byte(word)) {
		return node{}, p.syntax("invalid literal")
	}
	p.i += len(word)
	return n, nil
}

func (p *parser) array(depth int) (node, error) {
	p.i++ // '['
	n := node{t: nList, list: []node{}}
	p.skipWS()
	if p.peek() == ']' {
		p.i++
		return n, nil
	}
	for {
		e, err := p.value(depth)
		if err != nil {
			return node{}, err
		}
		n.list = append(n.list, e)
		p.skipWS()
		switch p.peek() {
		case ',':
			p.i++
		case ']':
			p.i++
			return n, nil
		default:
			return node{}, p.syntax("expected ',' or ']'")
		}
	}
}

func (p *parser) object(depth int) (node, error) {
	p.i++ // '{'
	n := node{t: nObj, obj: []pair{}}
	p.skipWS()
	if p.peek() == '}' {
		p.i++
		return n, nil
	}
	idx := map[string]int{}
	for {
		p.skipWS()
		if p.peek() != '"' {
			return node{}, p.syntax("expected a string key")
		}
		k, err := p.str()
		if err != nil {
			return node{}, err
		}
		p.skipWS()
		if p.peek() != ':' {
			return node{}, p.syntax("expected ':'")
		}
		p.i++
		v, err := p.value(depth)
		if err != nil {
			return node{}, err
		}
		if i, dup := idx[k]; dup {
			n.obj[i].v = v // last value, first position
		} else {
			idx[k] = len(n.obj)
			n.obj = append(n.obj, pair{k, v})
		}
		p.skipWS()
		switch p.peek() {
		case ',':
			p.i++
		case '}':
			p.i++
			return n, nil
		default:
			return node{}, p.syntax("expected ',' or '}'")
		}
	}
}

// str reads a string token. The common case (no escape, valid UTF-8) is a
// copy; otherwise encoding/json decodes the token, so escapes, invalid UTF-8
// and lone surrogates are handled exactly as the wire decoder handles them.
func (p *parser) str() (string, error) {
	b, start := p.b, p.i
	plain := true
	for i := start + 1; i < len(b); i++ {
		switch c := b[i]; {
		case c == '"':
			p.i = i + 1
			tok := b[start:p.i]
			if plain && utf8.Valid(tok) {
				return string(tok[1 : len(tok)-1]), nil
			}
			var s string
			if err := json.Unmarshal(tok, &s); err != nil {
				return "", p.syntax("invalid string")
			}
			return s, nil
		case c == '\\':
			plain = false
			i++
		case c < 0x20:
			p.i = i
			return "", p.syntax("control character in string")
		}
	}
	p.i = len(b)
	return "", p.syntax("unterminated string")
}

func isDigit(c byte) bool { return '0' <= c && c <= '9' }

// skipDigits returns the index of the first non-digit at or after i.
func skipDigits(b []byte, i int) int {
	for i < len(b) && isDigit(b[i]) {
		i++
	}
	return i
}

// number reads a number token (-?(0|[1-9]\d*)(\.\d+)?([eE][-+]?\d+)?, the
// grammar of json.loads's NUMBER_RE) and classifies it with numberNode.
func (p *parser) number() (node, error) {
	b, i := p.b, p.i
	start := i
	if b[i] == '-' {
		i++
	}
	switch {
	case i < len(b) && b[i] == '0':
		i++
	case i < len(b) && isDigit(b[i]):
		i = skipDigits(b, i)
	default:
		p.i = i
		return node{}, p.syntax("invalid number")
	}
	if i < len(b) && b[i] == '.' {
		i++
		if i >= len(b) || !isDigit(b[i]) {
			p.i = i
			return node{}, p.syntax("invalid number")
		}
		i = skipDigits(b, i)
	}
	if i < len(b) && (b[i] == 'e' || b[i] == 'E') {
		i++
		if i < len(b) && (b[i] == '+' || b[i] == '-') {
			i++
		}
		if i >= len(b) || !isDigit(b[i]) {
			p.i = i
			return node{}, p.syntax("invalid number")
		}
		i = skipDigits(b, i)
	}
	p.i = i
	return numberNode(json.Number(b[start:i]))
}

// numberNode classifies a literal the way json.loads does: an int when it has
// no '.', 'e' or 'E' (at most MaxIntDigits digits; more is Unparseable),
// otherwise a float (overflow → ±inf). NaN, Infinity and -Infinity are the
// float literals json.loads also accepts.
func numberNode(n json.Number) (node, error) {
	lit := n.String()
	switch lit {
	case "NaN":
		return node{t: nFloat, f: math.NaN()}, nil
	case "Infinity":
		return node{t: nFloat, f: math.Inf(1)}, nil
	case "-Infinity":
		return node{t: nFloat, f: math.Inf(-1)}, nil
	}
	// IndexByte, not ContainsAny: it is the fast path on a huge literal.
	if strings.IndexByte(lit, '.') < 0 && strings.IndexByte(lit, 'e') < 0 && strings.IndexByte(lit, 'E') < 0 {
		digits := len(lit)
		if digits > 0 && (lit[0] == '-' || lit[0] == '+') {
			digits--
		}
		if digits > MaxIntDigits {
			return node{}, unparseable()
		}
		i, ok := new(big.Int).SetString(lit, 10)
		if !ok {
			return node{}, fmt.Errorf("filters: bad number %q", lit)
		}
		return node{t: nInt, s: i.String()}, nil
	}
	f, err := strconv.ParseFloat(lit, 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return node{}, fmt.Errorf("filters: bad number %q", lit)
	}
	return node{t: nFloat, f: f}, nil
}

// nodeOf converts a decoded Go value. float64 is accepted (a decoder without
// UseNumber) and is always a float, which is what such a decoder has made of
// it; that loses the 2025 / 2025.0 distinction, so wire uses UseNumber.
// depth is the nesting depth of v's parent; a container beyond MaxDepth is
// Unparseable (this also stops a self-referencing []any).
func nodeOf(v any, depth int) (node, error) {
	switch t := v.(type) {
	case string:
		return node{t: nStr, s: t}, nil
	case bool:
		return node{t: nBool, b: t}, nil
	case nil:
		return node{t: nNull}, nil
	case json.Number:
		return numberNode(t)
	case float64:
		return node{t: nFloat, f: t}, nil
	case int:
		return node{t: nInt, s: strconv.Itoa(t)}, nil
	case int64:
		return node{t: nInt, s: strconv.FormatInt(t, 10)}, nil
	case []any:
		if depth+1 > MaxDepth {
			return node{}, unparseable()
		}
		n := node{t: nList, list: make([]node, 0, len(t))}
		for _, e := range t {
			c, err := nodeOf(e, depth+1)
			if err != nil {
				return node{}, err
			}
			n.list = append(n.list, c)
		}
		return n, nil
	case map[string]any:
		if depth+1 > MaxDepth {
			return node{}, unparseable()
		}
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		n := node{t: nObj, obj: make([]pair, 0, len(t))}
		for _, k := range keys {
			c, err := nodeOf(t[k], depth+1)
			if err != nil {
				return node{}, err
			}
			n.obj = append(n.obj, pair{k, c})
		}
		return n, nil
	}
	return node{}, fmt.Errorf("filters: unsupported Go type %T", v)
}
