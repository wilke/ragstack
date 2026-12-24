package generate

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// Prompt templates: python/ragstack/prompts.py (ADR-0008). A port of the
// whole mechanism — load and validate a file, render a selected template
// against the caller's values, project a template onto the wire — and
// nothing more.
//
// # The template language
//
// Python's renderer is hand-rolled, not a templating library, and so is
// this one. It knows exactly three markers in a `user` body, with no
// whitespace inside the braces:
//
//	{{name}}            the value of a declared slot, or of a reserved name
//	                    (context, columns, label)
//	{{#name}}...{{/name}} the enclosed nodes, rendered only when the slot's
//	                    value is not empty (sections nest; a reserved name
//	                    cannot open one)
//
// where name matches [a-z][a-z0-9_]*. Any other "{{" — a near-marker such as
// "{{ name }}" or "{{Name}}", triple braces, an unclosed or mismatched
// section — is refused when the file is LOADED, so a server whose file
// passes the load can never meet an unknown construct at request time. The
// `system` message may contain no "{{" at all and is sent verbatim.
//
// Values are data. The body is parsed once into nodes and rendering only
// appends values to an output buffer: a value is never scanned for markers,
// evaluated, used as a path or looked up, so "{{context}}" or any other text
// inside a template_vars value reaches the model as that text. Only declared
// slots may be set; the reserved names come from the server.
//
// # Files
//
// PROMPT_TEMPLATES_FILE names a .json file (a list of template records, or
// null for none). DELIBERATE DIFFERENCE FROM PYTHON: Python also reads .yaml
// and .yml (through PyYAML); this build has no YAML parser and refuses to
// start on such a file rather than guess at YAML's rules. Convert the file
// to JSON (the same records) before the tenant moves to Go.

// Reserved names resolve from server state, never from template_vars.
var reservedNames = map[string]bool{"context": true, "columns": true, "label": true}

var (
	idPattern       = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	slotNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
)

// Python's patterns as its messages print them.
const (
	idPatternText   = `^[a-z0-9][a-z0-9_-]{0,63}$`
	slotPatternText = `^[a-z][a-z0-9_]*$`
)

const maxOutputTokensCeiling = 100_000

var templateKeys = map[string]bool{"id": true, "version": true, "label": true, "output": true,
	"columns": true, "slots": true, "system": true, "user": true, "max_output_tokens": true}

var slotKeys = map[string]bool{"name": true, "required": true, "max_len": true, "label": true}

// Slot is one declared template_vars key.
type Slot struct {
	Name     string
	Required bool
	MaxLen   int
	Label    *string
}

// Template is a loaded, validated template. Treat it as immutable.
type Template struct {
	ID              string
	Version         int
	Label           string
	Output          string // wire.OutputText | wire.OutputTable
	Columns         []string
	Slots           []Slot
	System          string
	User            string
	Hash            string
	MaxOutputTokens *int

	nodes []node
}

// TemplateSet is the tenant's templates by id.
type TemplateSet struct{ byID map[string]*Template }

// Get returns the template named id.
func (s *TemplateSet) Get(id string) (*Template, bool) {
	if s == nil {
		return nil, false
	}
	t, ok := s.byID[id]
	return t, ok
}

// UnknownTemplateDetail is query._resolve_template's 404 detail.
func UnknownTemplateDetail(name string) string { return "unknown prompt template: " + pyRepr(name) }

// Len is the number of templates.
func (s *TemplateSet) Len() int {
	if s == nil {
		return 0
	}
	return len(s.byID)
}

// Wire is GET /v1/prompt-templates: every template's declaration, ordered
// by id, never its system or user body.
func (s *TemplateSet) Wire() wire.PromptTemplatesResponse {
	out := wire.PromptTemplatesResponse{Templates: []wire.PromptTemplate{}}
	if s == nil {
		return out
	}
	ids := make([]string, 0, len(s.byID))
	for id := range s.byID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		out.Templates = append(out.Templates, s.byID[id].ToWire())
	}
	return out
}

// ToWire is prompts.to_wire.
func (t *Template) ToWire() wire.PromptTemplate {
	w := wire.PromptTemplate{ID: t.ID, Version: t.Version, Hash: t.Hash, Label: t.Label, Output: t.Output,
		Slots: make([]wire.TemplateSlot, 0, len(t.Slots))}
	if t.Columns != nil {
		w.Columns = append([]string{}, t.Columns...)
	}
	if t.MaxOutputTokens != nil {
		n := *t.MaxOutputTokens
		w.MaxOutputTokens = &n
	}
	for _, s := range t.Slots {
		ws := wire.TemplateSlot{Name: s.Name, Required: s.Required, MaxLen: s.MaxLen}
		if s.Label != nil {
			l := *s.Label
			ws.Label = &l
		}
		w.Slots = append(w.Slots, ws)
	}
	return w
}

// ---------------------------------------------------------------- parsing

type nodeKind int

const (
	nodeText nodeKind = iota
	nodeVar
	nodeSection
)

type node struct {
	kind nodeKind
	text string // nodeText
	name string // nodeVar, nodeSection
	body []node // nodeSection
}

// matchToken is _TOKEN_RE.match(body, j): "{{" then an optional "#" or "/",
// a name [a-z][a-z0-9_]*, then "}}". It returns the marker kind (0, '#',
// '/'), the name and the end offset.
func matchToken(body string, j int) (kind byte, name string, end int, ok bool) {
	i := j + 2
	if i < len(body) && (body[i] == '#' || body[i] == '/') {
		kind = body[i]
		i++
	}
	start := i
	if i >= len(body) || body[i] < 'a' || body[i] > 'z' {
		return 0, "", 0, false
	}
	i++
	for i < len(body) && (body[i] >= 'a' && body[i] <= 'z' || body[i] >= '0' && body[i] <= '9' || body[i] == '_') {
		i++
	}
	name = body[start:i]
	if !strings.HasPrefix(body[i:], "}}") {
		return 0, "", 0, false
	}
	return kind, name, i + 2, true
}

// parse is prompts._parse. Offsets in messages are code points.
func parse(body string) ([]node, error) {
	type frame struct {
		name  string
		open  bool
		nodes []node
	}
	stack := []*frame{{}}
	i := 0
	for {
		rel := strings.Index(body[i:], "{{")
		if rel < 0 {
			if i < len(body) {
				top := stack[len(stack)-1]
				top.nodes = append(top.nodes, node{kind: nodeText, text: body[i:]})
			}
			break
		}
		j := i + rel
		if j > i {
			top := stack[len(stack)-1]
			top.nodes = append(top.nodes, node{kind: nodeText, text: body[i:j]})
		}
		kind, name, end, ok := matchToken(body, j)
		if !ok {
			at := runeLen(body[:j])
			return nil, fmt.Errorf("unparsable substitution marker at offset %d: %s "+
				"(expected {{name}}, {{#name}} or {{/name}}, name matching [a-z][a-z0-9_]*)",
				at, pyRepr(pyPrefix(body[j:], 24)))
		}
		switch kind {
		case '#':
			if reservedNames[name] {
				return nil, fmt.Errorf("reserved name %s cannot open a conditional section", pyRepr(name))
			}
			stack = append(stack, &frame{name: name, open: true})
		case '/':
			top := stack[len(stack)-1]
			if !top.open {
				return nil, fmt.Errorf("{{/%s}} closes a section that was never opened", name)
			}
			if top.name != name {
				return nil, fmt.Errorf("{{/%s}} closes section %s", name, pyRepr(top.name))
			}
			stack = stack[:len(stack)-1]
			parent := stack[len(stack)-1]
			parent.nodes = append(parent.nodes, node{kind: nodeSection, name: name, body: top.nodes})
		default:
			top := stack[len(stack)-1]
			top.nodes = append(top.nodes, node{kind: nodeVar, name: name})
		}
		i = end
	}
	if len(stack) > 1 {
		return nil, fmt.Errorf("section %s is never closed", pyRepr(stack[len(stack)-1].name))
	}
	return stack[0].nodes, nil
}

func referenced(nodes []node, seen map[string]bool) {
	for _, n := range nodes {
		switch n.kind {
		case nodeVar:
			seen[n.name] = true
		case nodeSection:
			seen[n.name] = true
			referenced(n.body, seen)
		}
	}
}

// ---------------------------------------------------------------- hash

// contentHash is prompts.content_hash: sha256 over sort_keys JSON of the
// template's content, first 16 hex characters.
func contentHash(t *Template) string {
	slots := make([]any, len(t.Slots))
	for i, s := range t.Slots {
		slots[i] = map[string]any{"name": s.Name, "required": s.Required, "max_len": s.MaxLen}
	}
	payload := map[string]any{"version": t.Version, "label": t.Label, "output": t.Output,
		"system": t.System, "user": t.User, "slots": slots, "columns": nil}
	if t.Columns != nil {
		cols := make([]any, len(t.Columns))
		for i, c := range t.Columns {
			cols[i] = c
		}
		payload["columns"] = cols
	}
	if t.MaxOutputTokens != nil {
		payload["max_output_tokens"] = *t.MaxOutputTokens
	}
	b, err := appendPyValue(nil, payload)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])[:16]
}

// ---------------------------------------------------------------- loading

// ValidationError is prompts.TemplateValidationError: the file cannot be
// served, and the server must not start.
type ValidationError struct{ Msg string }

func (e *ValidationError) Error() string { return e.Msg }

func fail(where, field, msg string) error {
	return &ValidationError{Msg: fmt.Sprintf("%s: field %s: %s", where, pyRepr(field), msg)}
}

// pyTypeName is type(x).__name__ for a decoded JSON value.
func pyTypeName(v any) string {
	switch t := v.(type) {
	case nil:
		return "NoneType"
	case bool:
		return "bool"
	case string:
		return "str"
	case json.Number:
		if strings.ContainsAny(t.String(), ".eE") {
			return "float"
		}
		return "int"
	case []any:
		return "list"
	case map[string]any:
		return "dict"
	}
	return "object"
}

// pyValueRepr is repr() of a decoded JSON value, for messages.
func pyValueRepr(v any) string {
	switch t := v.(type) {
	case nil:
		return "None"
	case bool:
		if t {
			return "True"
		}
		return "False"
	case string:
		return pyRepr(t)
	case json.Number:
		return pyStr(t)
	case []any:
		parts := make([]string, len(t))
		for i, e := range t {
			parts[i] = pyValueRepr(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, len(keys))
		for i, k := range keys {
			parts[i] = pyRepr(k) + ": " + pyValueRepr(t[k])
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	return "?"
}

// asInt is isinstance(v, int) and not isinstance(v, bool), for the values
// this build can hold; big is true for an integer literal outside int64
// (Python has no bound).
func asInt(v any) (n int, ok, big bool) {
	num, isNum := v.(json.Number)
	if !isNum || strings.ContainsAny(num.String(), ".eE") {
		return 0, false, false
	}
	i, err := num.Int64()
	if err != nil {
		return 0, false, true
	}
	return int(i), true, false
}

// LoadTemplates is deps.load_prompt_templates + prompts.load_templates: an
// empty path is no templates; anything the file holds that Python would
// refuse at boot is a *ValidationError (this server must not start).
func LoadTemplates(path string, log *slog.Logger) (*TemplateSet, error) {
	set := &TemplateSet{byID: map[string]*Template{}}
	if path == "" {
		return set, nil
	}
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() {
		return nil, &ValidationError{Msg: path + ": prompt template file not found"}
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".json":
	case ".yaml", ".yml":
		return nil, &ValidationError{Msg: path + ": this build of the Go API reads prompt template files as JSON only " +
			"(no YAML parser); write the same records as a .json file and point PROMPT_TEMPLATES_FILE at it"}
	default:
		return nil, &ValidationError{Msg: fmt.Sprintf("%s: unsupported template file suffix %s (expected .yaml, .yml or .json)",
			path, pyRepr(filepath.Ext(path)))}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, &ValidationError{Msg: path + ": prompt template file unreadable"}
	}
	records, err := readRecords(path, data)
	if err != nil {
		return nil, err
	}
	for n, raw := range records {
		t, err := loadOne(fmt.Sprintf("%s record #%d", path, n), raw, log)
		if err != nil {
			return nil, err
		}
		if _, dup := set.byID[t.ID]; dup {
			return nil, &ValidationError{Msg: fmt.Sprintf("%s: duplicate template id %s", path, pyRepr(t.ID))}
		}
		set.byID[t.ID] = t
	}
	if log != nil {
		log.Info(fmt.Sprintf("loaded %d prompt template(s) from %s", len(set.byID), path))
	}
	return set, nil
}

func readRecords(path string, data []byte) ([]any, error) {
	if !json.Valid(data) {
		return nil, &ValidationError{Msg: path + ": not valid JSON"}
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, &ValidationError{Msg: path + ": not valid JSON"}
	}
	if v == nil {
		return nil, nil
	}
	list, ok := v.([]any)
	if !ok {
		return nil, &ValidationError{Msg: fmt.Sprintf("%s: expected a list of template records at the top level, got %s",
			path, pyTypeName(v))}
	}
	return list, nil
}

func unknownKeys(m map[string]any, allowed map[string]bool) []string {
	var extra []string
	for k := range m {
		if !allowed[k] {
			extra = append(extra, k)
		}
	}
	sort.Strings(extra)
	return extra
}

func loadSlots(where string, raw any) ([]Slot, error) {
	if raw == nil {
		raw = []any{}
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, fail(where, "slots", "expected a list, got "+pyTypeName(raw))
	}
	slots := []Slot{}
	seen := map[string]bool{}
	for n, r := range list {
		at := fmt.Sprintf("%s: slot #%d", where, n)
		m, ok := r.(map[string]any)
		if !ok {
			return nil, &ValidationError{Msg: fmt.Sprintf("%s: expected a mapping, got %s", at, pyTypeName(r))}
		}
		if extra := unknownKeys(m, slotKeys); len(extra) > 0 {
			return nil, &ValidationError{Msg: fmt.Sprintf("%s: unknown key(s) %s", at, pyListRepr(extra))}
		}
		name, ok := m["name"].(string)
		if !ok || !slotNamePattern.MatchString(name) {
			return nil, fail(at, "name", fmt.Sprintf("must match %s, got %s", slotPatternText, pyValueRepr(m["name"])))
		}
		if reservedNames[name] {
			return nil, fail(at, "name", pyRepr(name)+" is reserved and cannot be a slot")
		}
		if seen[name] {
			return nil, fail(at, "name", "duplicate slot name "+pyRepr(name))
		}
		seen[name] = true
		required := false
		if v, present := m["required"]; present {
			b, ok := v.(bool)
			if !ok {
				return nil, fail(at, "required", "must be a boolean, got "+pyValueRepr(v))
			}
			required = b
		}
		maxLen, ok, big := asInt(m["max_len"])
		if big && !strings.HasPrefix(m["max_len"].(json.Number).String(), "-") {
			maxLen, ok = int(^uint(0)>>1), true // no value can be longer
		}
		if !ok || maxLen < 1 {
			return nil, fail(at, "max_len", "every slot must declare an integer cap >= 1 (ADR-0008 decision 3 rule 2), got "+
				pyValueRepr(m["max_len"]))
		}
		var label *string
		if v, present := m["label"]; present && v != nil {
			s, ok := v.(string)
			if !ok {
				return nil, fail(at, "label", "must be a string, got "+pyValueRepr(v))
			}
			label = &s
		}
		slots = append(slots, Slot{Name: name, Required: required, MaxLen: maxLen, Label: label})
	}
	return slots, nil
}

func loadOne(where string, raw any, log *slog.Logger) (*Template, error) {
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, &ValidationError{Msg: fmt.Sprintf("%s: expected a mapping, got %s", where, pyTypeName(raw))}
	}
	if extra := unknownKeys(m, templateKeys); len(extra) > 0 {
		return nil, &ValidationError{Msg: fmt.Sprintf("%s: unknown key(s) %s", where, pyListRepr(extra))}
	}
	tid, ok := m["id"].(string)
	if !ok || tid == "" || tid != pyStrip(tid) {
		return nil, fail(where, "id", "must be a non-empty string without surrounding whitespace, got "+pyValueRepr(m["id"]))
	}
	if !idPattern.MatchString(tid) {
		return nil, fail(where, "id", pyRepr(tid)+" does not match "+idPatternText)
	}
	where = where + " template " + pyRepr(tid)
	t := &Template{ID: tid}

	version, ok, big := asInt(m["version"])
	if big {
		return nil, fail(where, "version", "is larger than this build can hold")
	}
	if !ok || version < 1 {
		return nil, fail(where, "version", "must be an integer >= 1, got "+pyValueRepr(m["version"]))
	}
	t.Version = version

	if v, present := m["max_output_tokens"]; present && v != nil {
		n, ok, big := asInt(v)
		if big && !strings.HasPrefix(v.(json.Number).String(), "-") {
			return nil, fail(where, "max_output_tokens", fmt.Sprintf("%s exceeds the sanity ceiling of %d",
				v.(json.Number).String(), maxOutputTokensCeiling))
		}
		if !ok || n < 1 {
			return nil, fail(where, "max_output_tokens", "must be an integer >= 1, got "+pyValueRepr(v))
		}
		if n > maxOutputTokensCeiling {
			return nil, fail(where, "max_output_tokens", fmt.Sprintf("%d exceeds the sanity ceiling of %d", n, maxOutputTokensCeiling))
		}
		t.MaxOutputTokens = &n
	}

	label, ok := m["label"].(string)
	if !ok || label == "" {
		return nil, fail(where, "label", "must be a non-empty string, got "+pyValueRepr(m["label"]))
	}
	t.Label = label

	output, _ := m["output"].(string)
	if output != wire.OutputText && output != wire.OutputTable {
		return nil, fail(where, "output", "must be one of ['text', 'table'], got "+pyValueRepr(m["output"]))
	}
	t.Output = output

	colsRaw, hasCols := m["columns"]
	if output == wire.OutputTable {
		list, ok := colsRaw.([]any)
		if !ok || len(list) == 0 {
			return nil, fail(where, "columns", "output 'table' requires a non-empty list of column names")
		}
		cols := make([]string, len(list))
		for i, c := range list {
			s, ok := c.(string)
			if !ok || s == "" {
				return nil, fail(where, "columns", "every column must be a non-empty string, got "+pyValueRepr(colsRaw))
			}
			cols[i] = s
		}
		seen := map[string]bool{}
		for _, c := range cols {
			if strings.Contains(c, "\t") {
				return nil, fail(where, "columns", "column "+pyRepr(c)+" contains a tab")
			}
		}
		for _, c := range cols {
			if seen[c] {
				return nil, fail(where, "columns", "column names must be unique, got "+pyValueRepr(colsRaw))
			}
			seen[c] = true
		}
		t.Columns = cols
	} else if hasCols && colsRaw != nil {
		return nil, fail(where, "columns", "output 'text' must not declare columns")
	}

	system, ok := m["system"].(string)
	if !ok || system == "" {
		return nil, fail(where, "system", "must be a non-empty string, got "+pyValueRepr(m["system"]))
	}
	user, ok := m["user"].(string)
	if !ok || user == "" {
		return nil, fail(where, "user", "must be a non-empty string, got "+pyValueRepr(m["user"]))
	}
	if strings.Contains(system, "{{") {
		return nil, fail(where, "system", "must contain no substitution markers — the system message is rendered "+
			"with no substitution at all (ADR-0008 decision 3 rule 4)")
	}
	t.System, t.User = system, user

	slots, err := loadSlots(where, m["slots"])
	if err != nil {
		return nil, err
	}
	t.Slots = slots

	nodes, err := parse(user)
	if err != nil {
		return nil, fail(where, "user", err.Error())
	}
	declared := map[string]bool{}
	for _, s := range slots {
		declared[s.Name] = true
	}
	used := map[string]bool{}
	referenced(nodes, used)
	var undeclared, unreferenced, declaredList []string
	for n := range used {
		if !declared[n] && !reservedNames[n] {
			undeclared = append(undeclared, n)
		}
	}
	for n := range declared {
		declaredList = append(declaredList, n)
		if !used[n] {
			unreferenced = append(unreferenced, n)
		}
	}
	sort.Strings(undeclared)
	sort.Strings(unreferenced)
	sort.Strings(declaredList)
	if len(undeclared) > 0 {
		return nil, fail(where, "user", fmt.Sprintf("references undeclared slot(s) %s; declared: %s",
			pyListRepr(undeclared), pyListRepr(declaredList)))
	}
	if len(unreferenced) > 0 {
		return nil, fail(where, "slots", fmt.Sprintf("slot(s) %s are declared but never referenced in 'user' — "+
			"delete them or reference them; an advertised slot that does nothing "+
			"is a silently wrong prompt for whoever fills it", pyListRepr(unreferenced)))
	}
	if used["columns"] && t.Columns == nil {
		return nil, fail(where, "user", "references {{columns}} but output is 'text' (no columns declared)")
	}
	if !used["context"] && log != nil {
		log.Warn(fmt.Sprintf("prompt template %s does not reference {{context}}: retrieved passages "+
			"will not reach the model", pyRepr(tid)))
	}
	t.nodes = nodes
	t.Hash = contentHash(t)
	return t, nil
}

// ---------------------------------------------------------------- render

// RenderError is prompts.TemplateRenderError: the caller's values do not
// fit the template (the API answers 422).
type RenderError struct {
	Msg  string
	Slot string
}

func (e *RenderError) Error() string { return e.Msg }

// Render is prompts.render: (system, user). vars are the caller's values,
// context the formatted passages. The checks, in Python's order: a key the
// template does not declare (all of them, sorted, reserved names included);
// then, slot by slot in declaration order, a required slot without a
// non-empty value, or a value longer than max_len code points.
func (t *Template) Render(vars map[string]string, context string) (string, string, error) {
	declared := map[string]bool{}
	names := make([]string, 0, len(t.Slots))
	for _, s := range t.Slots {
		declared[s.Name] = true
		names = append(names, s.Name)
	}
	var unknown []string
	for k := range vars {
		if !declared[k] {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		sorted := append([]string(nil), names...)
		sort.Strings(sorted)
		return "", "", &RenderError{Slot: unknown[0], Msg: fmt.Sprintf("template %s does not declare %s; declared slots: %s",
			pyRepr(t.ID), pyListRepr(unknown), pyListRepr(sorted))}
	}
	values := map[string]string{}
	for _, s := range t.Slots {
		raw, ok := vars[s.Name]
		if !ok || raw == "" {
			if s.Required {
				return "", "", &RenderError{Slot: s.Name, Msg: fmt.Sprintf("template %s requires a non-empty value for slot %s",
					pyRepr(t.ID), pyRepr(s.Name))}
			}
			values[s.Name] = ""
			continue
		}
		if n := runeLen(raw); n > s.MaxLen {
			return "", "", &RenderError{Slot: s.Name, Msg: fmt.Sprintf("template %s slot %s is %d characters, over its declared max_len of %d",
				pyRepr(t.ID), pyRepr(s.Name), n, s.MaxLen)}
		}
		values[s.Name] = raw
	}
	values["context"] = context
	values["columns"] = strings.Join(t.Columns, "\t")
	values["label"] = t.Label
	var b strings.Builder
	emit(t.nodes, values, &b)
	return t.System, b.String(), nil
}

// emit appends the rendered nodes; the only place values are written, and
// they are written, never read again.
func emit(nodes []node, values map[string]string, b *strings.Builder) {
	for _, n := range nodes {
		switch n.kind {
		case nodeText:
			b.WriteString(n.text)
		case nodeVar:
			b.WriteString(values[n.name])
		case nodeSection:
			if values[n.name] != "" {
				emit(n.body, values, b)
			}
		}
	}
}

// Writes reports whether rendering vars (with context) writes the value of
// a slot in names: a variable node of such a slot with a non-empty value,
// outside any section that is off. Render must have accepted vars.
func (t *Template) Writes(vars map[string]string, context string, names map[string]bool) bool {
	if len(names) == 0 {
		return false
	}
	values := map[string]string{}
	for k, v := range vars {
		values[k] = v
	}
	values["context"] = context
	values["columns"] = strings.Join(t.Columns, "\t")
	values["label"] = t.Label
	return writes(t.nodes, values, names)
}

func writes(nodes []node, values map[string]string, names map[string]bool) bool {
	for _, n := range nodes {
		switch n.kind {
		case nodeVar:
			if names[n.name] && values[n.name] != "" {
				return true
			}
		case nodeSection:
			if values[n.name] != "" && writes(n.body, values, names) {
				return true
			}
		}
	}
	return false
}
