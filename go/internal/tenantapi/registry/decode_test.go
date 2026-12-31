package registry

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"
)

// TestJSONRowCasesMatchPython replays json_cases.json: each row (and
// lifecycle sidecar entry) was fed by the generator to
// CollectionSpec.model_validate and with_lifecycle; Go must accept exactly
// the rows Python accepts and produce the same record.
func TestJSONRowCasesMatchPython(t *testing.T) {
	for label, dir := range fixtureDirs(t) {
		t.Run(label, func(t *testing.T) {
			cases := loadJSONFile(t, filepath.Join(dir, "json_cases.json")).([]any)
			if len(cases) < 80 {
				t.Fatalf("only %d cases", len(cases))
			}
			for _, c := range cases {
				m := c.(map[string]any)
				name := m["name"].(string)
				lc, _ := m["lifecycle"].(map[string]any)
				e, err := entryFromJSON(m["row"], lc, nil)
				want := m["expect"].(map[string]any)
				if perr, isErr := want["error"]; isErr {
					if err == nil {
						t.Errorf("%s: Go accepted a row Python rejects (%v)", name, perr)
					}
					continue
				}
				if err != nil {
					t.Errorf("%s: Go rejected a row Python accepts: %v", name, err)
					continue
				}
				got := canon(t, pyDump(&e))
				if !reflect.DeepEqual(got, want) {
					gj, _ := json.Marshal(got)
					wj, _ := json.Marshal(want)
					t.Errorf("%s: differs from Python\n go: %s\npy: %s", name, gj, wj)
				}
			}
		})
	}
}

func TestSQLRowSemantics(t *testing.T) {
	base := func() []any {
		row := make([]any, len(sqlColumns))
		vals := map[string]any{
			"id": "x", "label": "", "collection": "c", "text_index": "", "embedding_api": "openai",
			"embedding_model": "", "embedding_model_dim": int64(8), "embedding_endpoints": "[]",
			"embedding_sidecar_url": "", "chunk_method": "", "chunk_params": "{}", "spec_hash": "h",
			"created_at": "t0", "updated_at": "t1", "owner": "", "state": "active",
			"state_reason": "", "state_changed_at": "", "versions": "[]", "archive_pending": int64(0),
			"last_accessed_at": "", "graph_archived_versions": "[]",
		}
		for i, c := range sqlColumns {
			row[i] = vals[c]
		}
		return row
	}
	set := func(row []any, col string, v any) []any {
		for i, c := range sqlColumns {
			if c == col {
				row[i] = v
			}
		}
		return row
	}
	// Python's `x or default` on the NOT NULL columns, int() on the three
	// integer overrides (a REAL truncates), json.loads on JSON text.
	e, err := entryFromSQL(set(set(set(set(base(), "owner", nil), "state", ""), "max_chunks", 3.9),
		"embedding_endpoints", ""), nil)
	if err != nil {
		t.Fatal(err)
	}
	if e.Owner != "" || e.State != StateActive || *e.MaxChunks != 3 || len(e.EmbeddingEndpoints) != 0 {
		t.Errorf("got %+v", e)
	}
	if e.SpecHash != "h" || e.CreatedAt != "t0" {
		t.Errorf("stored stamps not used: %+v", e)
	}
	// A NULL JSON policy column is None (inherit); '[]' is a value.
	e, _ = entryFromSQL(set(base(), "embedding_input_normalize", "[]"), nil)
	if e.EmbeddingInputNormalize == nil || len(e.EmbeddingInputNormalize) != 0 || e.EmbeddingExtraBody != nil {
		t.Errorf("normalize/extra body: %+v", e)
	}
	// '' in a nullable JSON column is json.loads('') in Python: an error.
	if _, err := entryFromSQL(set(base(), "embedding_extra_body", ""), nil); err == nil {
		t.Error("empty JSON text accepted")
	}
	// An unknown state reads as active, with a warning.
	var warned string
	e, _ = entryFromSQL(set(base(), "state", "frozen"), func(s string) { warned = s })
	if e.State != StateActive || warned == "" {
		t.Errorf("unknown state: %q warned=%q", e.State, warned)
	}
	// NULL label is a validation error in Python (label=None → str expected).
	if _, err := entryFromSQL(set(base(), "label", nil), nil); err == nil {
		t.Error("NULL label accepted")
	}
	// int32 from pgx behaves like int64.
	e, err = entryFromSQL(set(set(base(), "embedding_model_dim", int32(16)), "archive_pending", int32(1)), nil)
	if err != nil || e.EmbeddingModelDim != 16 || !e.ArchivePending {
		t.Errorf("int32: %+v %v", e, err)
	}
}

func TestSecretLike(t *testing.T) {
	for k, want := range map[string]bool{
		"accessToken": true, "api-secret": true, "Authorization": true, "key": true,
		"APIKey": true, "x-api-key": true, "keyboard": false, "monkey": false, "tokens": false,
		" token ": true, "HTTPHeader": false, "myKEYValue": false, "clientSecret": true,
	} {
		if got := secretLike(k); got != want {
			t.Errorf("secretLike(%q) = %v, want %v", k, got, want)
		}
	}
}
