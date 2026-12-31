package jobstore

import (
	"bufio"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestReadsNeverChangeFiles: on the wal-pending image (commits only in the
// -wal) and on a single-file database, Open + many reads + Close leave the
// database and the -wal byte-identical, the -wal in place, no database
// created where there was none, and no file held open afterwards.
func TestReadsNeverChangeFiles(t *testing.T) {
	for label, dir := range fixtureDirs(t) {
		for _, name := range []string{"jobs_wal_pending.db", "jobs_current.db"} {
			t.Run(label+"/"+name, func(t *testing.T) {
				path := copyFixture(t, dir, name)
				before := hashFiles(t, path)
				if name == "jobs_wal_pending.db" && before.wal == "" {
					t.Fatal("fixture has no -wal")
				}
				s := openStore(t, path)
				ctx := context.Background()
				cs := loadCases(t, filepath.Join(dir, map[string]string{
					"jobs_wal_pending.db": "jobs_wal_pending.db.cases.json",
					"jobs_current.db":     "jobs_current.db.cases.json"}[name]))
				for i := 0; i < 5; i++ {
					for _, id := range cs.JobIDs {
						if _, err := s.Get(ctx, id, CallerScope(tenantA, false)); err != nil {
							t.Fatal(err)
						}
					}
					if _, err := s.List(ctx, MaxLimit); err != nil {
						t.Fatal(err)
					}
				}
				if open := openFilesUnder(t, filepath.Dir(path)); len(open) > 0 {
					t.Errorf("files held open between reads: %v", open)
				}
				s.Close()
				after := hashFiles(t, path)
				if after.db != before.db {
					t.Error("the database file changed")
				}
				if before.wal != "" && after.wal != before.wal {
					t.Errorf("the -wal changed or was removed (%q -> %q)", before.wal, after.wal)
				}
			})
		}
	}
}

// TestWALPendingRowsAreSeen: the wal-pending image's last commits (a failed
// item, a status change) are only in the -wal; the reader must see them.
func TestWALPendingRowsAreSeen(t *testing.T) {
	path := copyFixture(t, committedFixtures, "jobs_wal_pending.db")
	cs := loadCases(t, committedFixtures+"/jobs_wal_pending.db.cases.json")
	s := openStore(t, path)
	j, err := s.GetJob(context.Background(), cs.JobIDs[0], Unscoped())
	if err != nil || j == nil || j.Status != StatusFailed {
		t.Fatalf("a WAL-only update was not seen: %+v %v", j, err)
	}
	r, err := s.Get(context.Background(), cs.JobIDs[1], CallerScope(tenantA, false))
	if err != nil || r.Items == nil || r.Items.Failed != 1 || r.Items.Total != 2 {
		t.Fatalf("WAL-only items not seen: %+v %v", r, err)
	}
}

func TestShapeRefusals(t *testing.T) {
	for label, dir := range fixtureDirs(t) {
		t.Run(label, func(t *testing.T) {
			for name, want := range map[string]struct {
				table    string
				missing  []string // each must be named with its release
				absent   []string // must not be named
				notTable string
			}{
				"jobs_v0_5_0.db": {table: "jobs", missing: []string{
					"tenant_id (added in ragstack v1.4.0)", "archive_ref (added in ragstack v1.4.0)",
					"updated_at (added in ragstack v1.4.0)", "collection_id (added in ragstack v1.4.0)",
					"kind (added in ragstack v1.4.0)", "warnings (added in ragstack v1.6.21)"}},
				"jobs_v1_6_20.db": {table: "jobs", missing: []string{"warnings (added in ragstack v1.6.21)"},
					absent: []string{"tenant_id", "kind"}},
				"jobs_no_table.db": {table: "jobs"},
				"jobs_view.db":     {table: "jobs", notTable: "view"},
				"jobs_no_items.db": {table: "job_items"},
			} {
				path := copyFixture(t, dir, name)
				before := hashFiles(t, path)
				_, err := Open(context.Background(), Config{Backend: "sqlite", SQLitePath: path,
					Logger: quietLog()})
				var se *SchemaError
				if !errors.As(err, &se) {
					t.Errorf("%s: want a SchemaError, got %v", name, err)
					continue
				}
				if se.Table != want.table || se.NotTable != want.notTable {
					t.Errorf("%s: %+v", name, se)
				}
				if want.missing == nil && len(se.Missing) != 0 {
					t.Errorf("%s: %v", name, err)
				}
				for _, m := range want.missing {
					if !strings.Contains(err.Error(), m) {
						t.Errorf("%s: error does not name %q: %v", name, m, err)
					}
				}
				for _, m := range want.absent {
					if strings.Contains(err.Error(), m) {
						t.Errorf("%s: error names %q, which the file has: %v", name, m, err)
					}
				}
				if after := hashFiles(t, path); after.db != before.db {
					t.Errorf("%s: refusing changed the file (DDL?)", name)
				}
			}
		})
	}
}

// TestFailClosed: a store that cannot be read is an error, never an empty
// list and never "unknown".
func TestFailClosed(t *testing.T) {
	ctx := context.Background()
	t.Run("backends", func(t *testing.T) {
		for backend, want := range map[string]string{
			"memory": "cannot see them", "": "cannot see them", "MEMORY": "cannot see them",
			"postgres": "not supported in this build", "redis": "not a backend",
		} {
			_, err := Open(ctx, Config{Backend: backend, SQLitePath: "/nonexistent", Logger: quietLog()})
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%q: %v", backend, err)
			}
		}
	})
	t.Run("missing file is never created", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "jobs.db")
		if _, err := Open(ctx, Config{Backend: "sqlite", SQLitePath: path, Logger: quietLog()}); err == nil ||
			!strings.Contains(err.Error(), "does not exist") {
			t.Errorf("%v", err)
		}
		if _, err := Open(ctx, Config{Backend: "sqlite", Logger: quietLog()}); err == nil {
			t.Error("empty JOB_STORE_PATH accepted")
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a database was created: %v", err)
		}
	})
	t.Run("file removed after open", func(t *testing.T) {
		path := copyFixture(t, committedFixtures, "jobs_current.db")
		s := openStore(t, path)
		cs := loadCases(t, committedFixtures+"/jobs_current.db.cases.json")
		for _, suffix := range []string{"", "-wal", "-shm"} {
			os.Remove(path + suffix)
		}
		if r, err := s.Get(ctx, cs.JobIDs[0], CallerScope(tenantA, false)); !errors.Is(err, ErrUnavailable) {
			t.Errorf("get on a vanished file: %+v %v", r, err)
		}
		if r, err := s.List(ctx, 10); !errors.Is(err, ErrUnavailable) || r.Jobs != nil {
			t.Errorf("list on a vanished file: %+v %v", r, err)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a read re-created the database: %v", err)
		}
	})
	t.Run("file replaced by an older shape", func(t *testing.T) {
		path := copyFixture(t, committedFixtures, "jobs_current.db")
		s := openStore(t, path)
		old := copyFixture(t, committedFixtures, "jobs_v1_6_20.db")
		if err := os.Rename(old, path); err != nil {
			t.Fatal(err)
		}
		_, err := s.Get(ctx, "x", CallerScope(tenantA, false))
		var se *SchemaError
		if !errors.Is(err, ErrUnavailable) || !errors.As(err, &se) {
			t.Errorf("want unavailable(SchemaError): %v", err)
		}
	})
	t.Run("unreadable file", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads anything")
		}
		path := copyFixture(t, committedFixtures, "jobs_current.db")
		os.Chmod(path, 0)
		defer os.Chmod(path, 0o644)
		if _, err := Open(ctx, Config{Backend: "sqlite", SQLitePath: path, Logger: quietLog()}); err == nil ||
			!strings.Contains(err.Error(), "not readable") {
			t.Errorf("%v", err)
		}
	})
	t.Run("directory not writable and no -shm", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root writes anything")
		}
		path := copyFixture(t, committedFixtures, "jobs_current.db")
		dir := filepath.Dir(path)
		os.Chmod(dir, 0o555)
		defer os.Chmod(dir, 0o755)
		_, err := Open(ctx, Config{Backend: "sqlite", SQLitePath: path, Logger: quietLog()})
		if err == nil || !strings.Contains(err.Error(), "not writable") {
			t.Errorf("want the directory explanation: %v", err)
		}
	})
	t.Run("limits", func(t *testing.T) {
		s := openStore(t, copyFixture(t, committedFixtures, "jobs_current.db"))
		for _, l := range []int{0, -1, MaxLimit + 1} {
			var le *LimitError
			if _, err := s.List(ctx, l); !errors.As(err, &le) {
				t.Errorf("limit %d: %v", l, err)
			}
			if _, err := s.ListJobs(ctx, l); !errors.As(err, &le) {
				t.Errorf("ListJobs limit %d: %v", l, err)
			}
		}
	})
	t.Run("closed", func(t *testing.T) {
		s := openStore(t, copyFixture(t, committedFixtures, "jobs_current.db"))
		s.Close()
		if _, err := s.Get(ctx, "x", CallerScope(tenantA, false)); !errors.Is(err, ErrUnavailable) {
			t.Errorf("%v", err)
		}
	})
	t.Run("cancelled context", func(t *testing.T) {
		s := openStore(t, copyFixture(t, committedFixtures, "jobs_current.db"))
		c, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := s.List(c, 10); !errors.Is(err, context.Canceled) {
			t.Errorf("%v", err)
		}
	})
}

// TestDecode pins _row_to_job's decoding on values no fixture can hold
// (every column is NOT NULL in every DDL Python shipped).
func TestDecode(t *testing.T) {
	base := func() row {
		return row{"j", "running", "src", `["a"]`, "", "t", "", "", "", "graph", `["w"]`}
	}
	for name, tc := range map[string]struct {
		col     int
		val     any
		wantErr string // column named in the DecodeError; "" = decodes
		check   func(*Job) bool
	}{
		"kind NULL is \"\"":   {9, nil, "", func(j *Job) bool { return j.Kind == "" }},
		"warnings NULL is []": {10, nil, "", func(j *Job) bool { return j.Warnings != nil && len(j.Warnings) == 0 }},
		"warnings '' is []":   {10, "", "", func(j *Job) bool { return j.Warnings != nil && len(j.Warnings) == 0 }},
		"chunk_ids spaces":    {3, ` [ "x" , "y" ] `, "", func(j *Job) bool { return len(j.ChunkIDs) == 2 }},
		"chunk_ids []":        {3, `[]`, "", func(j *Job) bool { return j.ChunkIDs != nil && len(j.ChunkIDs) == 0 }},
		"chunk_ids blob":      {3, []byte(`["b"]`), "", func(j *Job) bool { return j.ChunkIDs[0] == "b" }},
		"chunk_ids ''":        {3, "", "chunk_ids", nil},
		"chunk_ids NULL":      {3, nil, "chunk_ids", nil},
		"chunk_ids null":      {3, "null", "chunk_ids", nil},
		"chunk_ids object":    {3, `{"a":1}`, "chunk_ids", nil},
		"chunk_ids numbers":   {3, `[1,2]`, "chunk_ids", nil},
		"chunk_ids nested":    {3, `[["a"]]`, "chunk_ids", nil},
		"chunk_ids string":    {3, `"a"`, "chunk_ids", nil},
		"chunk_ids trailing":  {3, `["a"] x`, "chunk_ids", nil},
		"warnings null":       {10, "null", "warnings", nil},
		"status NULL":         {1, nil, "status", nil},
		"source integer":      {2, int64(3), "source", nil},
		"tenant_id NULL":      {5, nil, "tenant_id", nil},
		"error not UTF-8":     {4, "\xff\xfe", "error", nil},
		"collection_id NULL":  {8, nil, "collection_id", nil},
		"updated_at float":    {7, 1.5, "updated_at", nil},
		"archive_ref NULL":    {6, nil, "archive_ref", nil},
		"kind integer":        {9, int64(1), "kind", nil},
		"chunk_ids unicode":   {3, `["数据-🧠"]`, "", func(j *Job) bool { return j.ChunkIDs[0] == "数据-🧠" }},
	} {
		r := base()
		r[tc.col] = tc.val
		j, err := r.decode("test")
		var de *DecodeError
		if tc.wantErr != "" {
			if !errors.As(err, &de) || de.Column != tc.wantErr {
				t.Errorf("%s: want a DecodeError on %s, got %v %+v", name, tc.wantErr, err, j)
			}
			continue
		}
		if err != nil || !tc.check(j) {
			t.Errorf("%s: %+v %v", name, j, err)
		}
	}
}

// TestConcurrentPythonWriter runs the PYTHON job store as a writer
// (create, add_items, mark_item, update in a loop, a connection per
// operation as the API does) while Go reads as fast as it can. Required:
// Python never errors, every Go read succeeds, the job count never goes
// backwards, and Go ends with every job Python wrote.
func TestConcurrentPythonWriter(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.db")
	cmd := generator(t, "writer", "--path", path, "--seconds", "3")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("writer never created the store")
		}
		time.Sleep(10 * time.Millisecond)
	}
	var s *Store
	for s == nil {
		s, err = Open(context.Background(), Config{Backend: "sqlite", SQLitePath: path, Logger: quietLog()})
		if err != nil {
			if time.Now().After(deadline) {
				t.Fatal(err)
			}
			s = nil
			time.Sleep(10 * time.Millisecond)
		}
	}
	defer s.Close()
	done := make(chan struct{})
	var n int
	var waitErr error
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			n, _ = strconv.Atoi(strings.TrimSpace(sc.Text()))
		}
		waitErr = cmd.Wait()
		close(done)
	}()
	reads, last := 0, 0
loop:
	for {
		select {
		case <-done:
			break loop
		default:
		}
		r, err := s.List(context.Background(), MaxLimit)
		if err != nil {
			t.Fatalf("read %d: %v", reads, err)
		}
		if len(r.Jobs) < last {
			t.Fatalf("the job count went backwards: %d -> %d", last, len(r.Jobs))
		}
		last = len(r.Jobs)
		if len(r.Jobs) > 0 {
			if _, err := s.Get(context.Background(), r.Jobs[0].JobID, CallerScope(tenantA, false)); err != nil {
				t.Fatalf("get: %v", err)
			}
		}
		reads++
	}
	if waitErr != nil {
		t.Fatalf("python writer failed: %v\n%s", waitErr, stderr.String())
	}
	if n == 0 {
		t.Fatalf("the writer wrote nothing\n%s", stderr.String())
	}
	r, err := s.List(context.Background(), MaxLimit)
	if err != nil {
		t.Fatal(err)
	}
	want := n
	if want > MaxLimit {
		want = MaxLimit
	}
	if len(r.Jobs) != want {
		t.Errorf("go sees %d jobs, python wrote %d", len(r.Jobs), n)
	}
	t.Logf("python wrote %d jobs; go made %d reads", n, reads)
}
