package registry

import (
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// fileHashes is the sha256 of the database and its -wal ("" = absent).
type fileHashes struct{ db, wal string }

func hashFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func hashFiles(t *testing.T, path string) fileHashes {
	t.Helper()
	return fileHashes{db: hashFile(t, path), wal: hashFile(t, path+"-wal")}
}

// assertFilesUnchanged: the database is byte-identical and, when a -wal
// existed before, it still exists and is byte-identical.
func assertFilesUnchanged(t *testing.T, path string, before fileHashes) {
	t.Helper()
	after := hashFiles(t, path)
	if after.db != before.db {
		t.Errorf("the database file changed (sha256 %.12s -> %.12s)", before.db, after.db)
	}
	if before.wal != "" && after.wal == "" {
		t.Errorf("the -wal was removed")
	} else if before.wal != "" && after.wal != before.wal {
		t.Errorf("the -wal changed (sha256 %.12s -> %.12s)", before.wal, after.wal)
	}
}

// openFilesUnder lists this process's open file descriptors whose target is
// inside dir (including "(deleted)" targets of a renamed-over file).
func openFilesUnder(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skipf("no /proc/self/fd: %v", err)
	}
	var out []string
	for _, e := range ents {
		target, err := os.Readlink(filepath.Join("/proc/self/fd", e.Name()))
		if err == nil && strings.HasPrefix(target, dir+string(os.PathSeparator)) {
			out = append(out, target)
		}
	}
	return out
}

// heldBesidesShm is openFilesUnder without the change token's two read-only
// descriptors: on the -shm and on the -wal that path names now (the -wal is
// held like the -shm since the descriptor rule: the token closes nothing
// itself, sqliteread/gate.go). A descriptor on a removed or replaced file
// ("... (deleted)") is reported, and so is any descriptor on the database.
func heldBesidesShm(t *testing.T, dir, path string) []string {
	t.Helper()
	var out []string
	for _, f := range openFilesUnder(t, dir) {
		if f != path+"-shm" && f != path+"-wal" {
			out = append(out, f)
		}
	}
	return out
}

// assertOnlyCurrentSidecars: of this process's descriptors on files in dir,
// at most two remain, one on the inode path-wal names NOW and one on the
// inode path-shm names now; none on a replaced or removed file (compared by
// inode, not by name).
func assertOnlyCurrentSidecars(t *testing.T, dir, path string) {
	t.Helper()
	cur := map[uint64]string{}
	for _, suf := range []string{"-wal", "-shm"} {
		if st, err := os.Stat(path + suf); err == nil {
			cur[st.Sys().(*syscall.Stat_t).Ino] = suf
		}
	}
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skipf("no /proc/self/fd: %v", err)
	}
	seen := map[uint64]int{}
	n := 0
	for _, e := range ents {
		fd := filepath.Join("/proc/self/fd", e.Name())
		target, err := os.Readlink(fd)
		if err != nil || !strings.HasPrefix(target, dir+string(os.PathSeparator)) {
			continue
		}
		st, err := os.Stat(fd)
		if err != nil {
			continue // closed meanwhile
		}
		n++
		ino := st.Sys().(*syscall.Stat_t).Ino
		if _, ok := cur[ino]; !ok {
			t.Errorf("descriptor %s on %s (inode %d): not a file the path's -wal or -shm names now", e.Name(), target, ino)
		}
		if seen[ino]++; seen[ino] > 1 {
			t.Errorf("a second descriptor on %s (inode %d)", target, ino)
		}
	}
	if n > 2 {
		t.Errorf("%d descriptors on files in %s, want at most 2", n, dir)
	}
}

// TestSQLiteReaderNeverChangesFiles (finding 1): on the wal-pending image
// (rows only in the -wal), Open + several refreshes + Close leave the
// database and the -wal byte-identical and the -wal in place. A mode=rw
// reader failed this: its Close checkpointed the WAL into the database and
// deleted the -wal. A read-only close never checkpoints, which is what makes
// the per-refresh open of finding 2 safe.
func TestSQLiteReaderNeverChangesFiles(t *testing.T) {
	for label, dir := range fixtureDirs(t) {
		t.Run(label, func(t *testing.T) {
			tmp := copyFixture(t, dir, "sqlite_wal_pending.db", "sqlite_wal_pending.db-wal")
			path := filepath.Join(tmp, "sqlite_wal_pending.db")
			before := hashFiles(t, path)
			if before.wal == "" {
				t.Fatal("fixture has no -wal")
			}
			s := openSQLiteStore(t, path)
			for i := 0; i < 5; i++ {
				if err := s.Refresh(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			snap, err := s.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			if e, _ := snap.Get("minimal"); e == nil || e.State != StateLost {
				t.Errorf("WAL-only rows not read: %+v", e)
			}
			s.Close()
			assertFilesUnchanged(t, path, before)
			// What may exist now: the database, the -wal, the -shm. Nothing else.
			ents, _ := os.ReadDir(tmp)
			for _, e := range ents {
				switch e.Name() {
				case "sqlite_wal_pending.db", "sqlite_wal_pending.db-wal", "sqlite_wal_pending.db-shm":
				default:
					t.Errorf("the reader created %s", e.Name())
				}
			}
		})
	}
}

// TestSQLiteReaderBesideLivePythonWriter (finding 1, live): a Python process
// holds the registry open with commits pending in the -wal (no checkpoint),
// and writes again mid-test. Go's opens, refreshes and Close never change
// the database or the -wal, and Go sees both Python commits.
func TestSQLiteReaderBesideLivePythonWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.db")
	cmd := generator(t, "hold", "--path", path)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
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
	expect := func(want string) {
		t.Helper()
		if !lines.Scan() || lines.Text() != want {
			stdin.Close()
			cmd.Wait()
			t.Fatalf("python holder: want %q, got %q: %s", want, lines.Text(), stderr.String())
		}
	}
	defer func() {
		stdin.Close()
		cmd.Wait()
	}()
	expect("ready")
	before := hashFiles(t, path)
	if before.wal == "" {
		t.Fatal("the holder left no -wal")
	}
	s := openSQLiteStore(t, path)
	for i := 0; i < 5; i++ {
		if err := s.Refresh(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if n := s.LastGood().Len(); n != 2 {
		t.Fatalf("%d entries, want 2", n)
	}
	assertFilesUnchanged(t, path, before)

	io.WriteString(stdin, "write\n")
	expect("wrote")
	afterWrite := hashFiles(t, path)
	if afterWrite.wal == before.wal {
		t.Fatal("the Python write did not reach the -wal")
	}
	for i := 0; i < 5; i++ {
		if err := s.Refresh(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if e, _ := s.LastGood().Get("minimal"); e == nil || e.State != StateLost {
		t.Errorf("the live Python commit was not seen: %+v", e)
	}
	s.Close()
	assertFilesUnchanged(t, path, afterWrite)
	io.WriteString(stdin, "quit\n")
	expect("done")
}

// TestSQLiteFollowsRenamedFile (finding 2): a restore renames another
// database over the path. The next refresh serves the new content, and
// between refreshes Go holds no descriptor on the database (the pinned
// connection held it and the sidecars, so a replaced file stayed open and
// its sidecars stayed alive). The descriptors it keeps are the two read-only
// ones the change token reads the -wal header and the wal-index header
// through, and only on the files the path names NOW, never on a removed one
// (token.go, "What is opened"): after the next call at most those two remain,
// checked by inode.
func TestSQLiteFollowsRenamedFile(t *testing.T) {
	ctx := context.Background()

	t.Run("sidecars removed", func(t *testing.T) {
		tmp := copyFixture(t, committedFixtures, "sqlite_wal_pending.db", "sqlite_wal_pending.db-wal",
			"sqlite_current.db")
		path := filepath.Join(tmp, "sqlite_wal_pending.db")
		s := openSQLiteStore(t, path)
		if s.LastGood().Len() != 2 {
			t.Fatalf("%d entries", s.LastGood().Len())
		}
		if fds := heldBesidesShm(t, tmp, path); len(fds) != 0 {
			t.Fatalf("files held open between refreshes: %v", fds)
		}
		os.Remove(path + "-wal")
		os.Remove(path + "-shm")
		if err := os.Rename(filepath.Join(tmp, "sqlite_current.db"), path); err != nil {
			t.Fatal(err)
		}
		if err := s.Refresh(ctx); err != nil {
			t.Fatal(err)
		}
		snap, err := s.Snapshot()
		if err != nil || snap.Len() != 4 {
			t.Fatalf("after the restore: %v, %d entries (want 4)", err, snap.Len())
		}
		if fds := heldBesidesShm(t, tmp, path); len(fds) != 0 {
			t.Errorf("files held open after the refresh: %v", fds)
		}
		assertOnlyCurrentSidecars(t, tmp, path)
	})

	// Sidecars NOT removed: the old -wal (frames of the previous database)
	// and -shm stay beside the renamed-in file. SQLite cannot tell a -wal
	// belongs to another database; whatever it makes of the pair, Go must
	// not be the reason the old files stay alive, must not change the new
	// file, and must not crash. The restore procedure must remove them.
	t.Run("sidecars left", func(t *testing.T) {
		tmp := copyFixture(t, committedFixtures, "sqlite_wal_pending.db", "sqlite_wal_pending.db-wal",
			"sqlite_current.db")
		path := filepath.Join(tmp, "sqlite_wal_pending.db")
		s := openSQLiteStore(t, path)
		if err := os.Rename(filepath.Join(tmp, "sqlite_current.db"), path); err != nil {
			t.Fatal(err)
		}
		before := hashFiles(t, path)
		err := s.Refresh(ctx)
		snap := s.LastGood()
		t.Logf("stale -wal over a renamed-in database: refresh err=%v, %d entries "+
			"(sqlite_current alone has 4, the wal-pending image 2)", err, snap.Len())
		if fds := heldBesidesShm(t, tmp, path); len(fds) != 0 {
			t.Errorf("files held open after the refresh: %v", fds)
		}
		assertOnlyCurrentSidecars(t, tmp, path)
		assertFilesUnchanged(t, path, before)
	})
}

// TestSQLiteOpenBesideVanishingSidecars (finding 3): Python creates and
// deletes the -wal/-shm on every connection. The old startup check stat'ed
// them and then access()ed them, failing with "no such file" when one
// vanished in between. Here a goroutine creates and removes an empty -wal as
// fast as it can while the store opens and refreshes; none may fail.
func TestSQLiteOpenBesideVanishingSidecars(t *testing.T) {
	tmp := copyFixture(t, committedFixtures, "sqlite_current.db")
	path := filepath.Join(tmp, "sqlite_current.db")
	var stop atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		for !stop.Load() {
			if f, err := os.OpenFile(path+"-wal", os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
				f.Close()
			}
			os.Remove(path + "-wal")
		}
	}()
	failures := 0
	for i := 0; i < 300; i++ {
		s, err := Open(context.Background(), Config{Backend: "sqlite", SQLitePath: path, Logger: quietLog()})
		if err != nil {
			failures++
			t.Logf("open %d: %v", i, err)
			continue
		}
		if err := s.Refresh(context.Background()); err != nil {
			failures++
			t.Logf("refresh %d: %v", i, err)
		}
		s.Close()
	}
	stop.Store(true)
	<-done
	if failures > 0 {
		t.Errorf("%d of 300 open+refresh cycles failed beside a vanishing -wal", failures)
	}
}

// TestSQLiteViewRefused (finding 5): a VIEW named collections with every
// column is not the registry table.
func TestSQLiteViewRefused(t *testing.T) {
	tmp := copyFixture(t, committedFixtures, "sqlite_current.db")
	path := filepath.Join(tmp, "sqlite_current.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		"ALTER TABLE collections RENAME TO real_collections",
		"CREATE VIEW collections AS SELECT * FROM real_collections",
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	_, err = Open(context.Background(), Config{Backend: "sqlite", SQLitePath: path, Logger: quietLog()})
	var se *SchemaError
	if !errors.As(err, &se) || se.NotTable != "view" || !strings.Contains(err.Error(), "not a table") {
		t.Fatalf("a view was accepted as the registry: %v", err)
	}
}

// fakeClock is a settable now() for the staleness tests.
type fakeClock struct{ t atomic.Int64 }

func (c *fakeClock) now() time.Time          { return time.Unix(0, c.t.Load()) }
func (c *fakeClock) advance(d time.Duration) { c.t.Add(int64(d)) }

func withClock(s *Store) *fakeClock {
	c := &fakeClock{}
	c.t.Store(time.Now().UnixNano())
	s.now = c.now
	s.verifiedAt.Store(c.t.Load())
	return c
}

// TestStaleness (finding 4): once the file is gone or unreadable, the last
// good snapshot stays published (never an empty registry) but Snapshot and
// Lookup report ErrStale: after the bound when nothing says the registry
// changed, at once when the token shows it did (ErrStale, rules 1 and 2);
// and they recover on the next success.
func TestStaleness(t *testing.T) {
	ctx := context.Background()
	if got := staleLimit(time.Second, 0); got != 30*time.Second {
		t.Errorf("limit(1s) = %v", got)
	}
	if got := staleLimit(10*time.Second, 0); got != time.Minute {
		t.Errorf("limit(10s) = %v", got)
	}
	if got := staleLimit(0, 0); got != 0 {
		t.Errorf("limit(0) = %v", got)
	}

	t.Run("periodic", func(t *testing.T) {
		tmp := copyFixture(t, committedFixtures, "sqlite_current.db", "sqlite_v1_6_26.db")
		path := filepath.Join(tmp, "sqlite_current.db")
		s, err := Open(ctx, Config{Backend: "sqlite", SQLitePath: path, ReloadInterval: time.Second,
			Logger: quietLog()})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		clk := withClock(s)
		if _, err := s.Snapshot(); err != nil {
			t.Fatal(err)
		}
		saved, _ := os.ReadFile(path)
		// Rule 2 of ErrStale: the directory cannot be searched, so the token
		// cannot be sampled and nothing says the registry changed.
		if os.Geteuid() != 0 {
			if err := os.Chmod(tmp, 0); err != nil {
				t.Fatal(err)
			}
			if err := s.Refresh(ctx); err == nil {
				t.Fatal("refresh of an unreachable registry succeeded")
			}
			// Within the bound: still served.
			clk.advance(29 * time.Second)
			snap, err := s.Snapshot()
			if err != nil || snap.Len() != 4 {
				t.Fatalf("within the bound: %v, %d", err, snap.Len())
			}
			if _, ok, err := s.Lookup(ctx, "minimal"); !ok || err != nil {
				t.Errorf("Lookup within the bound: ok=%v err=%v", ok, err)
			}
			// Past it: ErrStale, with the last good snapshot.
			clk.advance(2 * time.Second)
			snap, err = s.Snapshot()
			if !errors.Is(err, ErrStale) || snap == nil || snap.Len() != 4 {
				t.Fatalf("past the bound: %v, %v", err, snap)
			}
			if err := os.Chmod(tmp, 0o755); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Snapshot(); err != nil {
				t.Fatalf("reachable again: %v", err)
			}
		}
		// Rule 1: the file is gone, which the token shows. Stale at once,
		// with the last good snapshot (never an empty one).
		os.Remove(path)
		if err := s.Refresh(ctx); err == nil {
			t.Fatal("refresh of a deleted registry succeeded")
		}
		snap, err := s.Snapshot()
		if !errors.Is(err, ErrStale) || snap == nil || snap.Len() != 4 {
			t.Fatalf("deleted registry: %v, %v", err, snap)
		}
		if !strings.Contains(err.Error(), "does not exist") {
			t.Errorf("stale error does not carry the cause: %v", err)
		}
		if _, ok, err := s.Lookup(ctx, "minimal"); !errors.Is(err, ErrStale) || ok {
			t.Errorf("Lookup on a stale registry: ok=%v err=%v", ok, err)
		}
		// An unrecognised shape is a failure too: still stale.
		if err := os.Rename(filepath.Join(tmp, "sqlite_v1_6_26.db"), path); err != nil {
			t.Fatal(err)
		}
		if err := s.Refresh(ctx); err == nil {
			t.Fatal("a legacy shape refreshed")
		}
		if _, err := s.Snapshot(); !errors.Is(err, ErrStale) {
			t.Errorf("legacy shape: %v", err)
		}
		// Recovery.
		writeAtomic(t, path, saved)
		os.Remove(path + "-wal")
		os.Remove(path + "-shm")
		if err := s.Refresh(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Snapshot(); err != nil {
			t.Errorf("after recovery: %v", err)
		}
		// An unchanged registry confirmed by a refresh is fresh, too.
		clk.advance(time.Hour)
		if err := s.Refresh(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Snapshot(); err != nil {
			t.Errorf("after an unchanged refresh: %v", err)
		}
	})

	t.Run("reload disabled", func(t *testing.T) {
		rows := fixtureRows(t)
		path := filepath.Join(t.TempDir(), "registry.json")
		writeAtomic(t, path, marshal(t, rows))
		s := openJSON(t, path)
		clk := withClock(s)
		clk.advance(24 * time.Hour)
		if _, err := s.Snapshot(); err != nil {
			t.Fatalf("interval 0 went stale by age: %v", err)
		}
		writeAtomic(t, path, []byte(`[{"id": `))
		if _, ok, err := s.Lookup(context.Background(), "nope"); ok || !errors.Is(err, ErrStale) {
			t.Fatalf("a failed on-demand refresh did not surface: ok=%v err=%v", ok, err)
		}
		writeAtomic(t, path, marshal(t, rows))
		if err := s.Refresh(context.Background()); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Snapshot(); err != nil {
			t.Errorf("after recovery: %v", err)
		}
	})
}
