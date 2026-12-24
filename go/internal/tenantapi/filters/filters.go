package filters

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"sort"
	"strconv"
	"strings"
)

// OwnerField is the per-chunk tenant key (tenancy.OWNER_FIELD). A caller may
// send it; its value is validated and then replaced by the scope.
const OwnerField = "tenant_id"

// BoilerplateKey is the one key the server negates (ingestion/boilerplate.py).
const BoilerplateKey = "is_boilerplate"

// KnownIntFields are metadata fields whose values must be integers
// (metadata_schema.KNOWN_INT_FIELDS): a string or a bool is refused, never
// coerced.
var KnownIntFields = map[string]bool{"year": true}

// PayloadReserved are the Chunk fields popped out of a Qdrant payload before
// it becomes Chunk.metadata (stores/filters.py PAYLOAD_RESERVED).
var PayloadReserved = map[string]bool{
	"chunk_id": true, "doc_id": true, "content": true, "start_char": true, "end_char": true,
}

// refusedChunkKeys is PAYLOAD_RESERVED | {"library_id"}: refused by get_chunks.
func refusedChunkKey(k string) bool { return PayloadReserved[k] || k == "library_id" }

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
)

// Error is a client error. Both kinds are answered 400 with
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
// integers of any size, so this may not fit in 64 bits; see Int64.
func (v Scalar) IntText() string { return v.s }

// Int64 is the integer value and whether it fits in an int64.
func (v Scalar) Int64() (int64, bool) {
	i, err := strconv.ParseInt(v.s, 10, 64)
	return i, v.kind == KindInt && err == nil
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
// clause and cannot reach a store until Scope adds one. The zero Expr is the
// empty filter.
type Expr struct {
	conds []Cond
}

// Conds returns the caller's conditions in order, without the tenant slot.
func (e Expr) Conds() []Cond {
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
// json.loads does). Absent or empty raw is the empty filter. A non-object is
// a plain error: the wire decoder answers that with a 422 first. Every
// grammar refusal is an *Error.
func Parse(raw json.RawMessage) (Expr, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return Expr{}, nil
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	n, err := readNode(d)
	if err != nil {
		return Expr{}, fmt.Errorf("filters: %w", err)
	}
	if _, err := d.Token(); err != io.EOF {
		return Expr{}, errors.New("filters: trailing data after the object")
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
func FromMap(m map[string]any) (Expr, error) {
	n, err := nodeOf(m)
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
	if KnownIntFields[key] && v.t != nInt {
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

func readNode(d *json.Decoder) (node, error) {
	tok, err := d.Token()
	if err != nil {
		return node{}, err
	}
	return nodeFromToken(d, tok)
}

func nodeFromToken(d *json.Decoder, tok json.Token) (node, error) {
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '[':
			n := node{t: nList, list: []node{}}
			for d.More() {
				e, err := readNode(d)
				if err != nil {
					return node{}, err
				}
				n.list = append(n.list, e)
			}
			_, err := d.Token()
			return n, err
		case '{':
			n := node{t: nObj, obj: []pair{}}
			idx := map[string]int{}
			for d.More() {
				kt, err := d.Token()
				if err != nil {
					return node{}, err
				}
				k, _ := kt.(string)
				v, err := readNode(d)
				if err != nil {
					return node{}, err
				}
				if i, dup := idx[k]; dup {
					n.obj[i].v = v // last value, first position
					continue
				}
				idx[k] = len(n.obj)
				n.obj = append(n.obj, pair{k, v})
			}
			_, err := d.Token()
			return n, err
		}
		return node{}, fmt.Errorf("unexpected %v", t)
	case string:
		return node{t: nStr, s: t}, nil
	case bool:
		return node{t: nBool, b: t}, nil
	case nil:
		return node{t: nNull}, nil
	case json.Number:
		return numberNode(t)
	}
	return node{}, fmt.Errorf("unexpected token %v", tok)
}

// numberNode classifies a literal the way json.loads does: an int when it has
// no '.', 'e' or 'E' (any size), otherwise a float (overflow → ±inf).
func numberNode(n json.Number) (node, error) {
	lit := n.String()
	if !strings.ContainsAny(lit, ".eE") {
		i, ok := new(big.Int).SetString(lit, 10)
		if !ok {
			return node{}, fmt.Errorf("bad number %q", lit)
		}
		return node{t: nInt, s: i.String()}, nil
	}
	f, err := strconv.ParseFloat(lit, 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return node{}, fmt.Errorf("bad number %q", lit)
	}
	return node{t: nFloat, f: f}, nil
}

// nodeOf converts a decoded Go value. float64 is accepted (a decoder without
// UseNumber) and is always a float, which is what such a decoder has made of
// it; that loses the 2025 / 2025.0 distinction, so wire uses UseNumber.
func nodeOf(v any) (node, error) {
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
		n := node{t: nList, list: make([]node, 0, len(t))}
		for _, e := range t {
			c, err := nodeOf(e)
			if err != nil {
				return node{}, err
			}
			n.list = append(n.list, c)
		}
		return n, nil
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		n := node{t: nObj, obj: make([]pair, 0, len(t))}
		for _, k := range keys {
			c, err := nodeOf(t[k])
			if err != nil {
				return node{}, err
			}
			n.obj = append(n.obj, pair{k, c})
		}
		return n, nil
	}
	return node{}, fmt.Errorf("filters: unsupported Go type %T", v)
}
