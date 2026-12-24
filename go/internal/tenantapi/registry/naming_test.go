package registry

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"
)

func optStr(v any) *string {
	if v == nil {
		return nil
	}
	s := v.(string)
	return &s
}

func optInt(t *testing.T, v any) *int {
	t.Helper()
	if v == nil {
		return nil
	}
	n, err := laxInt(v)
	if err != nil {
		t.Fatal(err)
	}
	return &n
}

// TestNamingGolden replays naming_golden.json, written by the Python
// collection_name, chunk_descriptor, role_identity and spec_hash.
func TestNamingGolden(t *testing.T) {
	for label, dir := range fixtureDirs(t) {
		t.Run(label, func(t *testing.T) {
			g := loadJSONFile(t, filepath.Join(dir, "naming_golden.json")).(map[string]any)
			names := g["collection_name"].([]any)
			if len(names) < 200 {
				t.Fatalf("golden table has %d names, want >= 200", len(names))
			}
			for _, c := range names {
				m := c.(map[string]any)
				dim, _ := laxInt(m["dim"])
				got := CollectionName(NameInput{
					Base: m["base"].(string), Model: optStr(m["model"]), Dim: dim,
					Chunk: optStr(m["chunk"]), Name: optStr(m["name"]), Embed: optStr(m["embed"]),
				})
				if got != m["out"] {
					t.Errorf("collection_name(%v) = %q, Python %q", m, got, m["out"])
				}
			}
			for _, c := range g["chunk_descriptor"].([]any) {
				m := c.(map[string]any)
				params, _ := m["params"].(map[string]any)
				got, err := ChunkDescriptor(m["method"].(string), optInt(t, m["size"]),
					optInt(t, m["overlap"]), params)
				if err != nil || got != m["out"] {
					t.Errorf("chunk_descriptor(%v) = %q (%v), Python %q", m, got, err, m["out"])
				}
			}
			for _, c := range g["role_identity"].([]any) {
				m := c.(map[string]any)
				f, _ := m["fields"].(map[string]any)
				var rf RoleFields
				if f != nil {
					rf.QueryPrefix = optStr(f["embedding_query_prefix"])
					rf.PassagePrefix = optStr(f["embedding_passage_prefix"])
					rf.QueryExtraBody, _ = f["embedding_query_extra_body"].(map[string]any)
					rf.OutputDim = optInt(t, f["embedding_output_dim"])
				}
				got, err := RoleIdentity(rf)
				if err != nil || got != m["out"] {
					t.Errorf("role_identity(%v) = %q (%v), Python %q", f, got, err, m["out"])
				}
			}
			for _, c := range g["spec_hash"].([]any) {
				m := c.(map[string]any)
				dim, _ := laxInt(m["dim"])
				got := SpecHash(m["model"].(string), dim, m["chunk"].(string), m["embed"].(string))
				if got != m["out"] {
					t.Errorf("spec_hash(%v) = %q, Python %q", m, got, m["out"])
				}
			}
		})
	}
}

func TestDerivedNames(t *testing.T) {
	size, overlap := 512, 64
	got, err := DerivedCollectionName(DerivedInput{Base: "ragstack", Model: "m", Dim: 8,
		IncludeChunk: true, ChunkMethod: "fixed", ChunkSize: &size, ChunkOverlap: &overlap})
	if err != nil {
		t.Fatal(err)
	}
	chunk := "fixed/512/64"
	m := "m"
	if want := CollectionName(NameInput{Base: "ragstack", Model: &m, Dim: 8, Chunk: &chunk}); got != want {
		t.Errorf("derived %q, want %q", got, want)
	}
	if got, _ := DerivedCollectionName(DerivedInput{Explicit: "pinned", Base: "x"}); got != "pinned" {
		t.Errorf("explicit pin ignored: %q", got)
	}
	if DerivedTextIndex("pinned", "ragstack", "ragstack") != "pinned" ||
		DerivedTextIndex("pinned", "own", "ragstack") != "own" ||
		DerivedTextIndex("", "ragstack", "ragstack") != "ragstack" {
		t.Error("DerivedTextIndex does not follow _es_index_name")
	}
}

func TestPyFloatRepr(t *testing.T) {
	for f, want := range map[float64]string{
		1: "1.0", 0.1: "0.1", 1e-05: "1e-05", 0.0001: "0.0001", 1234567: "1234567.0",
		1e16: "1e+16", 1e15: "1000000000000000.0", 1.5e300: "1.5e+300", -2.5: "-2.5",
		0.30000000000000004: "0.30000000000000004", 2.5e-300: "2.5e-300", 123.456: "123.456",
	} {
		if got := pyFloatRepr(f); got != want {
			t.Errorf("repr(%v) = %q, want %q", f, got, want)
		}
	}
}

func TestDecodeJSONCanonicalNumbers(t *testing.T) {
	v, err := decodeJSON(`{"a": 1.50, "b": 1E2, "c": -0, "d": 12345678901234567890, "e": [0.0]}`)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"a": json.Number("1.5"), "b": json.Number("100.0"),
		"c": json.Number("0"), "d": json.Number("12345678901234567890"),
		"e": []any{json.Number("0.0")}}
	if !reflect.DeepEqual(v, want) {
		t.Errorf("got %#v", v)
	}
	if _, err := decodeJSON(`[1e400]`); err == nil {
		t.Error("an overflowing float was accepted")
	}
	if _, err := decodeJSON(`[1] [2]`); err == nil {
		t.Error("trailing data was accepted")
	}
}
