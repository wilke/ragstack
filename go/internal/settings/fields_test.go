package settings

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// configPy is python/ragstack/config.py, from this package's directory.
const configPy = "../../../python/ragstack/config.py"

// configPyHelper reads config.py by AST only (no import of ragstack, no
// third-party module, Python 3.8+) and prints every Settings field's name,
// line, annotation (source text) and default (evaluated: literals, module
// constants, Field(default=...|default_factory=...), a lambda's literal body,
// and + * on literals), plus the module-level literal constants.
const configPyHelper = `
import ast, json, sys
src = open(sys.argv[1], encoding="utf-8").read()
mod = ast.parse(src)
consts = {}
def ev(n):
    if isinstance(n, ast.Constant):
        return n.value
    if isinstance(n, (ast.List, ast.Tuple)):
        return [ev(e) for e in n.elts]
    if isinstance(n, ast.Dict):
        return {ev(k): ev(v) for k, v in zip(n.keys, n.values)}
    if isinstance(n, ast.UnaryOp) and isinstance(n.op, ast.USub):
        return -ev(n.operand)
    if isinstance(n, ast.BinOp) and isinstance(n.op, ast.Mult):
        return ev(n.left) * ev(n.right)
    if isinstance(n, ast.BinOp) and isinstance(n.op, ast.Add):
        return ev(n.left) + ev(n.right)
    if isinstance(n, ast.Name):
        if n.id in consts:
            return consts[n.id]
        if n.id == "list":
            return []
        if n.id == "dict":
            return {}
    if isinstance(n, ast.Lambda):
        return ev(n.body)
    if isinstance(n, ast.Call) and isinstance(n.func, ast.Name) and n.func.id == "Field":
        kw = {k.arg: k.value for k in n.keywords}
        if "default" in kw:
            return ev(kw["default"])
        if "default_factory" in kw:
            return ev(kw["default_factory"])
    raise ValueError("cannot evaluate the expression at line %d" % n.lineno)
fields = []
for n in mod.body:
    target = None
    if isinstance(n, ast.Assign) and len(n.targets) == 1 and isinstance(n.targets[0], ast.Name):
        target = n.targets[0].id
    if isinstance(n, ast.AnnAssign) and isinstance(n.target, ast.Name) and n.value is not None:
        target = n.target.id
    if target is not None:
        try:
            consts[target] = ev(n.value)
        except Exception:
            pass
    if isinstance(n, ast.ClassDef) and n.name == "Settings":
        for s in n.body:
            if isinstance(s, ast.AnnAssign) and isinstance(s.target, ast.Name) and not s.target.id.startswith("_"):
                fields.append({"name": s.target.id.upper(), "line": s.lineno,
                               "annotation": " ".join(ast.get_source_segment(src, s.annotation).split()),
                               "default": ev(s.value)})
json.dump({"fields": fields, "consts": {k: v for k, v in consts.items() if isinstance(v, (list, str, int, float))}}, sys.stdout)
`

type pyField struct {
	Name       string `json:"name"`
	Line       int    `json:"line"`
	Annotation string `json:"annotation"`
	Default    any    `json:"default"`
}

type pyConfig struct {
	Fields []pyField      `json:"fields"`
	Consts map[string]any `json:"consts"`
}

// pythons are the interpreters tried, in order (the ctl tests' convention).
var pythons = []string{"/rag/envs/ragstack/bin/python", "python3"}

func readConfigPy(t *testing.T) pyConfig {
	t.Helper()
	if _, err := os.Stat(configPy); err != nil {
		// Not a skip: a guard that silently vanishes when the path moves is
		// the failure mode this test exists to prevent.
		t.Fatalf("read %s: %v", configPy, err)
	}
	var lastErr error
	for _, py := range pythons {
		bin, err := exec.LookPath(py)
		if err != nil {
			lastErr = err
			continue
		}
		var stdout, stderr bytes.Buffer
		cmd := exec.Command(bin, "-I", "-c", configPyHelper, configPy)
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			lastErr = err
			t.Logf("%s: %v: %s", bin, err, stderr.String())
			continue
		}
		var cfg pyConfig
		if err := json.Unmarshal(stdout.Bytes(), &cfg); err != nil {
			t.Fatalf("%s: helper output: %v", bin, err)
		}
		if len(cfg.Fields) < 50 {
			t.Fatalf("%s: parsed only %d Settings fields — the helper no longer matches the file", configPy, len(cfg.Fields))
		}
		return cfg
	}
	t.Fatalf("no Python 3.8+ interpreter could read %s (tried %v): %v", configPy, pythons, lastErr)
	return pyConfig{}
}

// annotation is the config.py annotation a Go field's Kind stands for.
func annotation(f Field) string {
	switch f.Kind {
	case String, Enum, Prefix:
		return "str"
	case Int, Float, Bool:
		a := map[Kind]string{Int: "int", Float: "float", Bool: "bool"}[f.Kind]
		if f.Optional {
			a += " | None"
		}
		return a
	case JSONList:
		return "list[str]"
	case JSONMap:
		return "dict[str, str]"
	case JSONListMap:
		return "dict[str, list[str]]"
	case SplitList, Normalize:
		return "Annotated[list[str], NoDecode]"
	case ExtraBody:
		return "Annotated[dict[str, Any], NoDecode]"
	}
	return "?"
}

// asJSON normalises a value to what encoding/json makes of it.
func asJSON(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %v: %v", v, err)
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestFieldsMatchConfigPy is the parity test of plan section 3.2: every
// config.py Settings field is in the Go table with the same env name,
// annotation kind and default, and every non-GoOnly Go field is in config.py.
func TestFieldsMatchConfigPy(t *testing.T) {
	cfg := readConfigPy(t)
	py := map[string]pyField{}
	for _, f := range cfg.Fields {
		py[f.Name] = f
	}
	goFields := map[string]Field{}
	for _, f := range Fields() {
		goFields[f.Name] = f
	}
	for _, p := range cfg.Fields {
		g, ok := goFields[p.Name]
		if !ok {
			t.Errorf("%s (config.py:%d) is not in the Go table: add it to fields.go, with Phase 0 if the Go API does not read it", p.Name, p.Line)
			continue
		}
		if g.GoOnly {
			t.Errorf("%s is GoOnly but config.py defines it (line %d)", p.Name, p.Line)
		}
		if a := annotation(g); a != p.Annotation {
			t.Errorf("%s: Go kind %v means %q, config.py:%d says %q", p.Name, g.Kind, a, p.Line, p.Annotation)
		}
		// The Go default, decoded by the Go parser, equals Python's default.
		var got any
		if !(g.Optional && g.Default == "") {
			v, err := parseField(g, g.Default)
			if err != nil {
				t.Errorf("%s: Default %q does not parse: %v", p.Name, g.Default, err)
				continue
			}
			got = v
		}
		if want := asJSON(t, p.Default); !reflect.DeepEqual(asJSON(t, got), want) {
			t.Errorf("%s: Go default %q decodes to %v, config.py:%d default is %v", p.Name, g.Default, asJSON(t, got), p.Line, want)
		}
	}
	for name, g := range goFields {
		if _, ok := py[name]; !ok && !g.GoOnly {
			t.Errorf("Go table field %s is not a config.py Settings field (mark it GoOnly or drop it)", name)
		}
	}
	// Enum values that config.py spells as module constants.
	for name, constName := range map[string]string{
		"QDRANT_VECTOR_DATATYPE": "QDRANT_VECTOR_DATATYPES",
		"RERANKER_PROVIDER":      "RERANKER_PROVIDERS",
		"RERANKER_FALLBACK":      "RERANKER_FALLBACKS",
	} {
		g, _ := Lookup(name)
		want := asJSON(t, cfg.Consts[constName])
		if !reflect.DeepEqual(asJSON(t, g.Allowed), want) {
			t.Errorf("%s: Allowed %v, config.py %s = %v", name, g.Allowed, constName, want)
		}
	}
	// Bounds that config.py spells as module constants.
	for _, b := range []struct {
		field, constName string
		max              bool
	}{
		{"QDRANT_SEARCH_HNSW_EF", "QDRANT_SEARCH_HNSW_EF_MAX", true},
		{"QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING", "QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING_MIN", false},
		{"QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING", "QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING_MAX", true},
	} {
		g, _ := Lookup(b.field)
		has, bound := g.Range.HasMin && !g.Range.MinExclusive, g.Range.Min
		if b.max {
			has, bound = g.Range.HasMax, g.Range.Max
		}
		want, ok := cfg.Consts[b.constName]
		if !ok {
			t.Errorf("config.py has no constant %s", b.constName)
			continue
		}
		if !has || asJSON(t, bound) != asJSON(t, want) {
			t.Errorf("%s bound %v (set %v), config.py %s = %v", b.field, bound, has, b.constName, want)
		}
	}
}

// TestFieldTableShape checks the table against itself and against Settings.
func TestFieldTableShape(t *testing.T) {
	seen := map[string]bool{}
	members := memberIndex()
	st := reflect.TypeOf(Settings{})
	phase1 := 0
	for _, f := range Fields() {
		if seen[f.Name] {
			t.Errorf("%s is listed twice", f.Name)
		}
		seen[f.Name] = true
		if f.Name != strings.ToUpper(f.Name) {
			t.Errorf("%s: env names are upper-case", f.Name)
		}
		if (f.Kind == Enum) != (len(f.Allowed) > 0) {
			t.Errorf("%s: Allowed is for Enum fields only, and every Enum needs it", f.Name)
		}
		if f.Source == "" || f.GoOnly != (f.Source == "go") {
			t.Errorf("%s: Source %q / GoOnly %v disagree", f.Name, f.Source, f.GoOnly)
		}
		if f.GoDefault != "" {
			if _, err := parseField(f, f.GoDefault); err != nil {
				t.Errorf("%s: GoDefault %q does not parse: %v", f.Name, f.GoDefault, err)
			}
		}
		idx, has := members[f.Name]
		if f.Phase >= 1 {
			phase1++
			if !has {
				t.Errorf("%s is Phase 1 but Settings has no member tagged env:%q", f.Name, f.Name)
				continue
			}
			typ := st.Field(idx).Type
			hidden := strings.HasPrefix(typ.Name(), "Hidden[")
			if hidden != (f.Class == Secret) {
				t.Errorf("%s: class %v but member type %v (Secret-class members are Hidden[T], others are not)", f.Name, f.Class, typ)
			}
		} else if has {
			t.Errorf("%s is Phase 0 but Settings has a member for it", f.Name)
		}
	}
	for tag := range members {
		if !seen[tag] {
			t.Errorf("Settings member tagged env:%q is not in the table", tag)
		}
	}
	if len(members) != phase1 {
		t.Errorf("%d Phase-1 fields, %d Settings members", phase1, len(members))
	}
}

// pythonWithSettings returns an interpreter that can import ragstack.config
// from this checkout, or "" (the cross-check is then skipped: it needs
// pydantic-settings, which a Go-only CI runner may not have).
func pythonWithSettings(t *testing.T) (bin, pyPath string) {
	t.Helper()
	pyPath, err := filepath.Abs("../../../python")
	if err != nil {
		t.Fatal(err)
	}
	for _, py := range pythons {
		b, err := exec.LookPath(py)
		if err != nil {
			continue
		}
		cmd := exec.Command(b, "-I", "-c", "import sys; sys.path.insert(0, sys.argv[1]); import pydantic_settings, ragstack.config", pyPath)
		cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + t.TempDir()}
		cmd.Dir = t.TempDir()
		if cmd.Run() == nil {
			return b, pyPath
		}
	}
	return "", ""
}
