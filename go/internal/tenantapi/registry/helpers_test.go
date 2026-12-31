package registry

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
)

const committedFixtures = "testdata/fixtures"

func TestMain(m *testing.M) {
	if path := os.Getenv("REGISTRY_LOCK_PROBE"); path != "" {
		os.Exit(runLockProbe(path, os.Getenv("REGISTRY_LOCK_PROBE_RANGES")))
	}
	code := m.Run()
	if freshDir != "" {
		os.RemoveAll(freshDir)
	}
	os.Exit(code)
}

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("../../../..")
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// pythonCmd returns the interpreter that runs the generator, or "" when it
// is unavailable. RAGSTACK_PYTHON overrides the shared env's interpreter.
func pythonCmd() string {
	if p := os.Getenv("RAGSTACK_PYTHON"); p != "" {
		return p
	}
	const shared = "/rag/envs/ragstack/bin/python"
	if _, err := os.Stat(shared); err == nil {
		return shared
	}
	if p, err := exec.LookPath("python3"); err == nil {
		return p
	}
	return ""
}

// generator returns a command running testdata/gen_fixtures.py with args,
// or skips the test LOUDLY when Python or the ragstack package is missing.
func generator(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	py := pythonCmd()
	root := repoRoot(t)
	if py != "" {
		probe := exec.Command(py, "-c", "import ragstack.collection_store")
		probe.Env = append(os.Environ(), "PYTHONPATH="+filepath.Join(root, "python"))
		if out, err := probe.CombinedOutput(); err != nil {
			t.Logf("python probe failed: %v\n%s", err, out)
			py = ""
		}
	}
	if py == "" {
		t.Skip("SKIPPED — NO PYTHON: this test drives the PYTHON collection store " +
			"(testdata/gen_fixtures.py). Set RAGSTACK_PYTHON to an interpreter with " +
			"ragstack's dependencies to run it.")
	}
	gen, _ := filepath.Abs("testdata/gen_fixtures.py")
	cmd := exec.Command(py, append([]string{gen}, args...)...)
	cmd.Env = append(os.Environ(), "PYTHONPATH="+filepath.Join(root, "python"))
	cmd.Dir = root
	return cmd
}

var (
	freshOnce sync.Once
	freshDir  string
	freshErr  string
)

// fixtureDirs is the committed fixture set plus, when Python is available,
// a set the generator writes now (so the reader is also checked against
// what the CURRENT Python code writes, not only what it wrote when the
// fixtures were committed).
func fixtureDirs(t *testing.T) map[string]string {
	t.Helper()
	dirs := map[string]string{"committed": committedFixtures}
	freshOnce.Do(func() {
		if pythonCmd() == "" {
			freshErr = "no python"
			return
		}
		dir, err := os.MkdirTemp("", "registry-fixtures-")
		if err != nil {
			freshErr = err.Error()
			return
		}
		cmd := exec.Command(pythonCmd(), "testdata/gen_fixtures.py", "fixtures", dir)
		root, _ := filepath.Abs("../../../..")
		cmd.Env = append(os.Environ(), "PYTHONPATH="+filepath.Join(root, "python"))
		if out, err := cmd.CombinedOutput(); err != nil {
			freshErr = err.Error() + "\n" + string(out)
			os.RemoveAll(dir)
			return
		}
		freshDir = dir
	})
	if freshDir != "" {
		dirs["fresh"] = freshDir
	} else {
		t.Logf("NOTE: fresh fixtures not generated (%s); testing the committed set only", freshErr)
	}
	return dirs
}

// copyFixture copies the named files from dir into a new temp dir (the
// reader may create -shm/-wal next to a database, and must never run on the
// committed copy) and returns the temp dir.
func copyFixture(t *testing.T, dir string, names ...string) string {
	t.Helper()
	dst := t.TempDir()
	for _, n := range names {
		b, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst, n), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dst
}

// pyDump renders e as CollectionRecord.model_dump(mode="json").
func pyDump(e *Entry) map[string]any {
	opt := func(p *int) any {
		if p == nil {
			return nil
		}
		return *p
	}
	optS := func(p *string) any {
		if p == nil {
			return nil
		}
		return *p
	}
	optM := func(m map[string]any) any {
		if m == nil {
			return nil
		}
		return m
	}
	var norm any
	if e.EmbeddingInputNormalize != nil {
		norm = e.EmbeddingInputNormalize
	}
	return map[string]any{
		"spec": map[string]any{
			"id": e.ID, "label": e.Label, "owner": e.Owner, "collection": e.Collection,
			"text_index": e.TextIndex, "embedding_api": e.EmbeddingAPI,
			"embedding_model": e.EmbeddingModel, "embedding_model_dim": e.EmbeddingModelDim,
			"embedding_endpoints": e.EmbeddingEndpoints, "embedding_sidecar_url": e.EmbeddingSidecarURL,
			"chunk_method": e.ChunkMethod, "chunk_size": opt(e.ChunkSize),
			"chunk_overlap": opt(e.ChunkOverlap), "chunk_params": e.ChunkParams,
			"max_chunks": opt(e.MaxChunks), "embedding_extra_body": optM(e.EmbeddingExtraBody),
			"embedding_input_normalize":  norm,
			"embedding_max_input_chars":  opt(e.EmbeddingMaxInputChars),
			"embedding_input_overflow":   optS(e.EmbeddingInputOverflow),
			"vector_datatype":            optS(e.VectorDatatype),
			"embedding_query_prefix":     optS(e.EmbeddingQueryPrefix),
			"embedding_passage_prefix":   optS(e.EmbeddingPassagePrefix),
			"embedding_query_extra_body": optM(e.EmbeddingQueryExtraBody),
			"embedding_output_dim":       opt(e.EmbeddingOutputDim),
		},
		"spec_hash": e.SpecHash, "created_at": e.CreatedAt, "updated_at": e.UpdatedAt,
		"state": e.State, "state_reason": e.StateReason, "state_changed_at": e.StateChangedAt,
		"versions": e.Versions, "archive_pending": e.ArchivePending,
		"last_accessed_at": e.LastAccessedAt, "graph_archived_versions": e.GraphArchivedVersions,
	}
}

// canon round-trips v through JSON into decodeJSON's canonical form so a
// Go value and a Python-written expectation compare with reflect.DeepEqual.
func canon(t *testing.T, v any) any {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		t.Fatal(err)
	}
	out, err := decodeJSON(buf.String())
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func loadJSONFile(t *testing.T, path string) any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	v, err := decodeJSON(string(b))
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return v
}

// assertMatchesPython compares a snapshot with Python's list_records().
func assertMatchesPython(t *testing.T, snap *Snapshot, expectedPath string) {
	t.Helper()
	want := loadJSONFile(t, expectedPath).([]any)
	got := make([]any, 0, snap.Len())
	for i := range snap.Entries() {
		got = append(got, pyDump(&snap.Entries()[i]))
	}
	g := canon(t, got).([]any)
	if len(g) != len(want) {
		t.Fatalf("%d entries, Python lists %d", len(g), len(want))
	}
	for i := range want {
		if !reflect.DeepEqual(g[i], want[i]) {
			gj, _ := json.MarshalIndent(g[i], "", " ")
			wj, _ := json.MarshalIndent(want[i], "", " ")
			t.Errorf("entry %d differs from Python\n go: %s\npy: %s", i, gj, wj)
		}
	}
}

func openSQLiteStore(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(context.Background(), Config{Backend: "sqlite", SQLitePath: path, Logger: quietLog()})
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}
