package registry

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func flockEx(f *os.File) error { return unix.Flock(int(f.Fd()), unix.LOCK_EX) }
func flockUn(f *os.File) error { return unix.Flock(int(f.Fd()), unix.LOCK_UN) }

// TestConcurrentPythonWriter runs the PYTHON collection store as a writer
// (create, set_state, touch_accessed, put, in a loop, one connection per
// operation as the API does) while the Go reader refreshes as fast as it
// can. Required: Python never errors (a Go reader must not block or lock
// out the writer), every Go refresh succeeds, the entry count never goes
// backwards (no half-read state), and Go ends up with every row.
func TestConcurrentPythonWriter(t *testing.T) {
	for _, backend := range []string{"sqlite", "json"} {
		t.Run(backend, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "registry."+backend)
			cmd := generator(t, "writer", "--backend", backend, "--path", path, "--seconds", "3")
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			var stderr strings.Builder
			cmd.Stderr = &stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			lines := bufio.NewScanner(stdout)
			if !lines.Scan() || lines.Text() != "ready" {
				cmd.Wait()
				t.Fatalf("writer did not start: %s", stderr.String())
			}
			cfg := Config{Backend: backend, SQLitePath: path, CollectionsFile: path, Logger: quietLog()}
			s, err := Open(context.Background(), cfg)
			if err != nil {
				cmd.Process.Kill()
				cmd.Wait()
				t.Fatal(err)
			}
			defer s.Close()
			result := make(chan string, 1)
			go func() {
				out := ""
				for lines.Scan() {
					out = lines.Text()
				}
				result <- out
			}()
			var refreshes, failures, last int
			var final string
		loop:
			for {
				select {
				case final = <-result:
					break loop
				default:
				}
				if err := s.Refresh(context.Background()); err != nil {
					failures++
					t.Errorf("refresh during writes: %v", err)
				}
				refreshes++
				n := s.Snapshot().Len()
				if n < last {
					t.Fatalf("entry count went backwards: %d after %d", n, last)
				}
				last = n
				time.Sleep(time.Millisecond)
			}
			if err := cmd.Wait(); err != nil {
				t.Fatalf("writer: %v\n%s", err, stderr.String())
			}
			var res struct {
				Created, Ops, Errors int
				LastError            string `json:"last_error"`
			}
			if err := json.Unmarshal([]byte(final), &res); err != nil {
				t.Fatalf("writer result %q: %v", final, err)
			}
			if res.Errors != 0 {
				t.Errorf("the Python writer failed %d times beside the Go reader; last: %s",
					res.Errors, res.LastError)
			}
			if err := s.Refresh(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := s.Snapshot().Len(); got != res.Created {
				t.Errorf("Go sees %d entries, Python created %d", got, res.Created)
			}
			e, ok := s.Snapshot().Get("w00001")
			if !ok || e.State != StateDormant || !strings.HasSuffix(e.Label, "updated") ||
				e.LastAccessedAt == "" {
				t.Errorf("w00001 after the run: %+v", e)
			}
			t.Logf("%s: python created %d (%d ops), go refreshed %d times, %d failures",
				backend, res.Created, res.Ops, refreshes, failures)
			if backend == "sqlite" {
				// The -wal/-shm the reader keeps open carry the database's mode
				// (SQLite copies it), so the other process can still write them.
				db, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				for _, suffix := range []string{"-wal", "-shm"} {
					if st, err := os.Stat(path + suffix); err == nil && st.Mode().Perm() != db.Mode().Perm() {
						t.Errorf("%s mode %v, database %v", suffix, st.Mode().Perm(), db.Mode().Perm())
					}
				}
			}
		})
	}
}

// TestPostgresMatchesPython runs only with RAGSTACK_TEST_POSTGRES_DSN (a
// scratch database: the generator DELETEs every row of its collections
// table). The Python store creates and fills the table; Go reads it.
func TestPostgresMatchesPython(t *testing.T) {
	dsn := os.Getenv("RAGSTACK_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("SKIPPED — set RAGSTACK_TEST_POSTGRES_DSN to a SCRATCH database to run the " +
			"postgres reader against rows written by the Python store")
	}
	cmd := generator(t, "postgres", "--dsn", dsn)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("generator: %v", err)
	}
	expected := filepath.Join(t.TempDir(), "pg.expected.json")
	if err := os.WriteFile(expected, out, 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := Open(context.Background(), Config{Backend: "postgres", PostgresDSN: dsn, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	assertMatchesPython(t, s.Snapshot(), expected)
	if _, err := s.src.(*pgSource).pool.Exec(context.Background(),
		"UPDATE collections SET label = 'x'"); err == nil {
		t.Error("the read-only pool wrote")
	}
}
