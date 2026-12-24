package registry

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSQLiteCurrentMatchesPython(t *testing.T) {
	for label, dir := range fixtureDirs(t) {
		t.Run(label, func(t *testing.T) {
			tmp := copyFixture(t, dir, "sqlite_current.db")
			path := filepath.Join(tmp, "sqlite_current.db")
			before, _ := os.ReadFile(path)
			s := openSQLiteStore(t, path)
			assertMatchesPython(t, s.Snapshot(), filepath.Join(dir, "sqlite_current.db.expected.json"))
			if _, ok := s.Snapshot().Get(ReservedID); ok {
				t.Error("the legacy 'default' row was served")
			}
			if e, ok := s.Snapshot().Get("bibliothèque-数据-🧬"); !ok || e.Label != "Ünïcödé label ✓" {
				t.Errorf("unicode id: %v %+v", ok, e)
			}
			s.Close()
			after, _ := os.ReadFile(path)
			if !bytes.Equal(before, after) {
				t.Error("reading changed the database file")
			}
		})
	}
}

// TestSQLiteWALPending: the last commits exist only in the -wal file (a
// crashed writer's image). The reader must recover the WAL and see them;
// mode=ro could not.
func TestSQLiteWALPending(t *testing.T) {
	for label, dir := range fixtureDirs(t) {
		t.Run(label, func(t *testing.T) {
			tmp := copyFixture(t, dir, "sqlite_wal_pending.db", "sqlite_wal_pending.db-wal")
			if _, err := os.Stat(filepath.Join(tmp, "sqlite_wal_pending.db-wal")); err != nil {
				t.Fatal("fixture has no -wal file")
			}
			s := openSQLiteStore(t, filepath.Join(tmp, "sqlite_wal_pending.db"))
			assertMatchesPython(t, s.Snapshot(), filepath.Join(dir, "sqlite_wal_pending.db.expected.json"))
			if e, _ := s.Snapshot().Get("minimal"); e == nil || e.State != StateLost {
				t.Errorf("a WAL-only state change was not seen: %+v", e)
			}
		})
	}
}

func TestSQLiteShapes(t *testing.T) {
	for label, dir := range fixtureDirs(t) {
		t.Run(label, func(t *testing.T) {
			tmp := copyFixture(t, dir, "sqlite_empty.db", "sqlite_no_table.db",
				"sqlite_v1_3_0.db", "sqlite_v1_6_26.db")
			s := openSQLiteStore(t, filepath.Join(tmp, "sqlite_empty.db"))
			if s.Snapshot().Len() != 0 {
				t.Errorf("fresh schema: %d entries", s.Snapshot().Len())
			}
			for name, wantMissing := range map[string][]string{
				"sqlite_no_table.db": nil,
				// v1.3.0: before max_chunks, the lifecycle and every v1.6.27 column.
				"sqlite_v1_3_0.db": {"archive_pending", "embedding_output_dim", "max_chunks",
					"state", "vector_datatype"},
				// v1.6.26: before the input-policy, vector_datatype and role columns.
				"sqlite_v1_6_26.db": {"embedding_extra_body", "embedding_output_dim",
					"embedding_query_prefix", "vector_datatype"},
			} {
				_, err := Open(context.Background(), Config{Backend: "sqlite",
					SQLitePath: filepath.Join(tmp, name), Logger: quietLog()})
				var se *SchemaError
				if !errors.As(err, &se) {
					t.Errorf("%s: want a SchemaError, got %v", name, err)
					continue
				}
				if wantMissing == nil && len(se.Missing) != 0 {
					t.Errorf("%s: %v", name, err)
				}
				for _, c := range wantMissing {
					if !strings.Contains(err.Error(), c+" (added in ragstack ") {
						t.Errorf("%s: error does not name %s: %v", name, c, err)
					}
				}
				if name == "sqlite_v1_6_26.db" && strings.Contains(err.Error(), "max_chunks") {
					t.Errorf("v1.6.26 has max_chunks: %v", err)
				}
			}
		})
	}
}

func TestJSONRegistryMatchesPython(t *testing.T) {
	for label, dir := range fixtureDirs(t) {
		t.Run(label, func(t *testing.T) {
			tmp := copyFixture(t, dir, "registry.json", "registry.json.lifecycle.json", "registry.json.lock")
			s, err := Open(context.Background(), Config{Backend: "json",
				CollectionsFile: filepath.Join(tmp, "registry.json"), Logger: quietLog()})
			if err != nil {
				t.Fatal(err)
			}
			assertMatchesPython(t, s.Snapshot(), filepath.Join(dir, "registry.json.expected.json"))
		})
	}
}

// TestReadOnlyConnection proves the pool cannot write: query_only refuses
// DML, DDL and writing pragmas.
func TestReadOnlyConnection(t *testing.T) {
	tmp := copyFixture(t, committedFixtures, "sqlite_current.db")
	src, err := openSQLite(context.Background(), filepath.Join(tmp, "sqlite_current.db"), false, quietLog())
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	for _, stmt := range []string{
		"UPDATE collections SET label = 'x'",
		"DELETE FROM collections",
		"CREATE TABLE t (x INTEGER)",
		"ALTER TABLE collections ADD COLUMN z TEXT",
		"PRAGMA journal_mode=DELETE",
		"PRAGMA user_version=7",
	} {
		if _, err := src.db.Exec(stmt); err == nil {
			t.Errorf("%q succeeded on the read pool", stmt)
		}
	}
	var mode string
	if err := src.db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
		t.Errorf("journal mode %q (%v)", mode, err)
	}
}

func TestSQLiteAbsentIsNotCreated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nope.db")
	_, err := Open(context.Background(), Config{Backend: "sqlite", SQLitePath: path, Logger: quietLog()})
	if err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("want a does-not-exist error, got %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Error("Open created the database file")
	}
}

func TestSQLiteDirectoryNotWritable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	tmp := copyFixture(t, committedFixtures, "sqlite_current.db")
	if err := os.Chmod(tmp, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(tmp, 0o755) })
	_, err := Open(context.Background(), Config{Backend: "sqlite",
		SQLitePath: filepath.Join(tmp, "sqlite_current.db"), Logger: quietLog()})
	if err == nil || !strings.Contains(err.Error(), "not writable") {
		t.Fatalf("want a not-writable error, got %v", err)
	}
}

func TestSQLiteDSN(t *testing.T) {
	got := sqliteDSN("/a b/c?d#e%f.db")
	want := "file:/a b/c%3fd%23e%25f.db?mode=rw&_pragma=busy_timeout(10000)&_pragma=query_only(1)"
	if got != want {
		t.Errorf("dsn %q", got)
	}
	if strings.Contains(got, "mode=ro") || strings.Contains(got, "immutable") ||
		strings.Contains(got, "journal_mode") {
		t.Error("forbidden DSN option")
	}
}

func TestOtherBackends(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, Config{Backend: "MEMORY", Logger: quietLog()})
	if err != nil || s.Snapshot().Len() != 0 {
		t.Fatalf("memory: %v", err)
	}
	// Absent COLLECTIONS_FILE = empty registry (read_json_file), not an error.
	s, err = Open(ctx, Config{Backend: "json", CollectionsFile: filepath.Join(t.TempDir(), "none.json"),
		Logger: quietLog()})
	if err != nil || s.Snapshot().Len() != 0 {
		t.Fatalf("absent json: %v", err)
	}
	// Unknown backend falls back to json, as make_collection_store does.
	rows, _ := os.ReadFile(filepath.Join(committedFixtures, "registry.json"))
	s, err = Open(ctx, Config{Backend: "bogus", CollectionsJSON: string(rows), Logger: quietLog()})
	if err != nil || s.Snapshot().Len() != 4 {
		t.Fatalf("inline via fallback: %v", err)
	}
	if _, err := Open(ctx, Config{Backend: "json", CollectionsJSON: "{}", Logger: quietLog()}); err == nil {
		t.Error("inline object accepted")
	}
	if s, err := Open(ctx, Config{Backend: "json", CollectionsJSON: "  ", Logger: quietLog()}); err != nil || s.Snapshot().Len() != 0 {
		t.Errorf("blank inline: %v", err)
	}
	if _, err := Open(ctx, Config{Backend: "postgres", Logger: quietLog()}); err == nil {
		t.Error("postgres with no DSN opened")
	}
}
