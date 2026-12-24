// Package schematest is a small JSON Schema (2020-12 subset) validator for
// tests. It exists so the wire types can be proven against
// contracts/schemas/*.json without a third-party dependency (plan Q3).
//
// Supported keywords: $ref (sibling file "x.json" or local "#/a/b" pointer),
// $defs, type (string or array of strings), enum, const, required,
// properties, additionalProperties (bool or schema), items (schema), minItems,
// maxItems, uniqueItems, minimum, maximum, maxLength, pattern, anyOf, allOf,
// if/then/else, not. Annotation keywords ($schema, $id, title, description,
// default, deprecated, examples) are accepted and ignored.
//
// Any other keyword makes validation fail with an "unsupported keyword" error,
// so a schema that grows a keyword is noticed rather than silently unchecked.
package schematest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var annotations = map[string]bool{
	"$schema": true, "$id": true, "title": true, "description": true,
	"default": true, "deprecated": true, "examples": true, "$defs": true,
	"components": true, // container used when validating against openapi.yaml
}

var supported = map[string]bool{
	"$ref": true, "type": true, "enum": true, "const": true, "required": true,
	"properties": true, "additionalProperties": true, "items": true,
	"minItems": true, "maxItems": true, "uniqueItems": true, "minimum": true,
	"maximum": true, "maxLength": true, "pattern": true, "anyOf": true,
	"allOf": true, "if": true, "then": true, "else": true, "not": true,
}

// Loader resolves schema files from a directory and validates documents.
type Loader struct {
	dir   string
	cache map[string]any
}

// NewLoader returns a Loader rooted at dir (e.g. contracts/schemas).
func NewLoader(dir string) *Loader {
	return &Loader{dir: dir, cache: map[string]any{}}
}

func decode(b []byte) (any, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return nil, err
	}
	if d.More() {
		return nil, fmt.Errorf("trailing data after JSON value")
	}
	return v, nil
}

func (l *Loader) load(name string) (any, error) {
	if v, ok := l.cache[name]; ok {
		return v, nil
	}
	b, err := os.ReadFile(filepath.Join(l.dir, name))
	if err != nil {
		return nil, err
	}
	v, err := decode(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	l.cache[name] = v
	return v, nil
}

// Validate checks doc against the schema file name (relative to the loader's
// directory). The returned error lists every violation found.
func (l *Loader) Validate(name string, doc []byte) error {
	root, err := l.load(name)
	if err != nil {
		return err
	}
	return l.ValidateSchema(root, doc)
}

// ValidateSchema checks doc against an already-decoded schema (decoded with
// json.Number, see Parse). Local $refs resolve against schema itself.
func (l *Loader) ValidateSchema(schema any, doc []byte) error {
	v, err := decode(doc)
	if err != nil {
		return fmt.Errorf("document is not JSON: %w", err)
	}
	c := &ctx{l: l}
	c.validate(schema, schema, v, "$")
	if len(c.errs) == 0 {
		return nil
	}
	return fmt.Errorf("%d schema violation(s):\n  %s", len(c.errs), strings.Join(c.errs, "\n  "))
}

// Parse decodes schema JSON the way the validator expects.
func Parse(b []byte) (any, error) { return decode(b) }

type ctx struct {
	l    *Loader
	errs []string
}

func (c *ctx) fail(path, f string, a ...any) {
	c.errs = append(c.errs, path+": "+fmt.Sprintf(f, a...))
}

// check runs validate on a scratch ctx and reports whether it passed.
func (c *ctx) check(root, schema, v any, path string) (bool, []string) {
	sub := &ctx{l: c.l}
	sub.validate(root, schema, v, path)
	return len(sub.errs) == 0, sub.errs
}

func (c *ctx) validate(root, schema, v any, path string) {
	switch s := schema.(type) {
	case bool:
		if !s {
			c.fail(path, "schema is false")
		}
		return
	case map[string]any:
		c.object(root, s, v, path)
	default:
		c.fail(path, "schema is neither object nor bool")
	}
}

func (c *ctx) object(root any, s map[string]any, v any, path string) {
	keys := make([]string, 0, len(s))
	for k := range s {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !supported[k] && !annotations[k] {
			c.fail(path, "unsupported keyword %q in schema", k)
		}
	}
	if ref, ok := s["$ref"].(string); ok {
		r, nr, err := c.resolve(root, ref)
		if err != nil {
			c.fail(path, "%v", err)
		} else {
			c.validate(nr, r, v, path)
		}
	}
	if t, ok := s["type"]; ok {
		if !typeOK(t, v) {
			c.fail(path, "type %v expected, got %s", t, kind(v))
			return // further keywords would only repeat the mismatch
		}
	}
	if e, ok := s["enum"].([]any); ok {
		found := false
		for _, x := range e {
			if equal(x, v) {
				found = true
			}
		}
		if !found {
			c.fail(path, "value %s not in enum %v", show(v), e)
		}
	}
	if k, ok := s["const"]; ok && !equal(k, v) {
		c.fail(path, "value %s != const %s", show(v), show(k))
	}
	switch x := v.(type) {
	case map[string]any:
		c.objectKeywords(root, s, x, path)
	case []any:
		c.arrayKeywords(root, s, x, path)
	case string:
		if n, ok := num(s["maxLength"]); ok && float64(len([]rune(x))) > n {
			c.fail(path, "string longer than maxLength %v", n)
		}
		if p, ok := s["pattern"].(string); ok {
			re, err := regexp.Compile(p)
			switch {
			case err != nil:
				c.fail(path, "bad pattern %q: %v", p, err)
			case !re.MatchString(x):
				c.fail(path, "%q does not match pattern %s", x, p)
			}
		}
	case json.Number:
		f, _ := strconv.ParseFloat(string(x), 64)
		if n, ok := num(s["minimum"]); ok && f < n {
			c.fail(path, "%s < minimum %v", x, n)
		}
		if n, ok := num(s["maximum"]); ok && f > n {
			c.fail(path, "%s > maximum %v", x, n)
		}
	}
	if a, ok := s["allOf"].([]any); ok {
		for _, sub := range a {
			c.validate(root, sub, v, path)
		}
	}
	if a, ok := s["anyOf"].([]any); ok {
		any1 := false
		for _, sub := range a {
			if ok, _ := c.check(root, sub, v, path); ok {
				any1 = true
				break
			}
		}
		if !any1 {
			c.fail(path, "value %s matches none of anyOf", show(v))
		}
	}
	if n, ok := s["not"]; ok {
		if ok, _ := c.check(root, n, v, path); ok {
			c.fail(path, "value matches a schema under not")
		}
	}
	if cond, ok := s["if"]; ok {
		if ok, _ := c.check(root, cond, v, path); ok {
			if th, has := s["then"]; has {
				c.validate(root, th, v, path)
			}
		} else if el, has := s["else"]; has {
			c.validate(root, el, v, path)
		}
	}
}

func (c *ctx) objectKeywords(root any, s map[string]any, m map[string]any, path string) {
	if req, ok := s["required"].([]any); ok {
		for _, r := range req {
			if _, has := m[r.(string)]; !has {
				c.fail(path, "missing required property %q", r)
			}
		}
	}
	props, _ := s["properties"].(map[string]any)
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		if ps, ok := props[k]; ok {
			c.validate(root, ps, m[k], path+"."+k)
			continue
		}
		switch ap := s["additionalProperties"].(type) {
		case bool:
			if !ap {
				c.fail(path, "additional property %q not allowed", k)
			}
		case map[string]any:
			c.validate(root, ap, m[k], path+"."+k)
		}
	}
}

func (c *ctx) arrayKeywords(root any, s map[string]any, a []any, path string) {
	if n, ok := num(s["minItems"]); ok && float64(len(a)) < n {
		c.fail(path, "array has %d items, minItems %v", len(a), n)
	}
	if n, ok := num(s["maxItems"]); ok && float64(len(a)) > n {
		c.fail(path, "array has %d items, maxItems %v", len(a), n)
	}
	if u, ok := s["uniqueItems"].(bool); ok && u {
		for i := range a {
			for j := i + 1; j < len(a); j++ {
				if equal(a[i], a[j]) {
					c.fail(path, "items %d and %d are equal (uniqueItems)", i, j)
				}
			}
		}
	}
	if it, ok := s["items"]; ok {
		for i, e := range a {
			c.validate(root, it, e, fmt.Sprintf("%s[%d]", path, i))
		}
	}
}

// resolve follows a $ref. It returns the target and the root that local
// pointers inside the target resolve against.
func (c *ctx) resolve(root any, ref string) (target, newRoot any, err error) {
	file, frag, _ := strings.Cut(ref, "#")
	if file != "" {
		r, err := c.l.load(file)
		if err != nil {
			return nil, nil, fmt.Errorf("$ref %q: %w", ref, err)
		}
		root = r
	}
	cur := root
	if frag != "" {
		for _, part := range strings.Split(strings.TrimPrefix(frag, "/"), "/") {
			part = strings.NewReplacer("~1", "/", "~0", "~").Replace(part)
			m, ok := cur.(map[string]any)
			if !ok {
				return nil, nil, fmt.Errorf("$ref %q: cannot descend into %q", ref, part)
			}
			if cur, ok = m[part]; !ok {
				return nil, nil, fmt.Errorf("$ref %q: no %q", ref, part)
			}
		}
	}
	return cur, root, nil
}

func typeOK(t any, v any) bool {
	switch x := t.(type) {
	case string:
		return isType(x, v)
	case []any:
		for _, e := range x {
			if s, ok := e.(string); ok && isType(s, v) {
				return true
			}
		}
	}
	return false
}

func isType(t string, v any) bool {
	switch t {
	case "null":
		return v == nil
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "string":
		_, ok := v.(string)
		return ok
	case "object":
		_, ok := v.(map[string]any)
		return ok
	case "array":
		_, ok := v.([]any)
		return ok
	case "number":
		_, ok := v.(json.Number)
		return ok
	case "integer":
		n, ok := v.(json.Number)
		if !ok {
			return false
		}
		f, err := strconv.ParseFloat(string(n), 64)
		return err == nil && f == math.Trunc(f) && !math.IsInf(f, 0)
	}
	return false
}

func kind(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case json.Number:
		return "number"
	case map[string]any:
		return "object"
	case []any:
		return "array"
	}
	return fmt.Sprintf("%T", v)
}

func num(v any) (float64, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	f, err := strconv.ParseFloat(string(n), 64)
	return f, err == nil
}

func equal(a, b any) bool {
	an, aok := a.(json.Number)
	bn, bok := b.(json.Number)
	if aok && bok {
		x, _ := strconv.ParseFloat(string(an), 64)
		y, _ := strconv.ParseFloat(string(bn), 64)
		return x == y
	}
	return reflect.DeepEqual(a, b)
}

func show(v any) string {
	b, _ := json.Marshal(v)
	if len(b) > 80 {
		b = append(b[:77], "..."...)
	}
	return string(b)
}
