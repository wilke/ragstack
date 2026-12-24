package lifecycle

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/registry"
)

var t0 = time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

// fixtureIDs are the rows of the Python-written fixture registry.
var fixtureIDs = []string{"active", "archiving", "dormant", "restoring", "restoring-stale",
	"lost-reason", "lost-bare", "unknown-state", "empty-state", "it's"}

// touchable are the fixture rows whose state lets them be stamped.
var touchable = []string{"active", "archiving", "unknown-state", "empty-state"}

func touches(at time.Time, ids ...string) []Touch {
	out := make([]Touch, len(ids))
	for i, id := range ids {
		out[i] = Touch{ID: id, At: at}
	}
	return out
}

func mustWrite(t *testing.T, w *SQLiteWriter, batch []Touch) int {
	t.Helper()
	n, err := w.WriteTouches(context.Background(), batch)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func skipReason(t *testing.T, err error) string {
	t.Helper()
	var se *SkipError
	if !errors.As(err, &se) {
		t.Fatalf("error %v is not a *SkipError", err)
	}
	return se.Reason
}

func dirState(t *testing.T, dir string) string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var parts []string
	for _, e := range ents {
		raw, _ := os.ReadFile(filepath.Join(dir, e.Name()))
		parts = append(parts, fmt.Sprintf("%s:%x", e.Name(), sha256.Sum256(raw)))
	}
	sort.Strings(parts)
	return strings.Join(parts, "\n")
}

func TestWriteDSNExact(t *testing.T) {
	if got, want := WriteDSN("/x/y.db"), "file:/x/y.db?mode=rw&_txlock=immediate&_pragma=busy_timeout(10000)"; got != want {
		t.Errorf("DSN %q, want %q", got, want)
	}
	if got := WriteDSN("/x/a?b#c%d.db"); !strings.HasPrefix(got, "file:/x/a%3fb%23c%25d.db?mode=rw&") {
		t.Errorf("unescaped path in %q", got)
	}
	for _, bad := range []string{"journal_mode", "synchronous", "immutable", "mode=rwc", "mode=memory"} {
		if strings.Contains(WriteDSN("/x/y.db"), bad) || strings.Contains(TouchSQL, bad) {
			t.Errorf("%q in the DSN or the statement", bad)
		}
	}
	up := strings.ToUpper(TouchSQL)
	if !strings.HasPrefix(up, "UPDATE COLLECTIONS SET LAST_ACCESSED_AT = ? WHERE ID = ? AND ") ||
		strings.Count(up, "SET ") != 1 || strings.Contains(up, ";") || strings.Contains(up, "INSERT") ||
		strings.Contains(up, "REPLACE") {
		t.Errorf("statement shape: %s", TouchSQL)
	}
}

// TestWriteTouchesOnlyStampsAllowedRows: one flush over every fixture row
// plus an unknown id changes last_accessed_at of the rows whose state allows
// it and NOTHING else: no other column, no other row, no new row.
func TestWriteTouchesOnlyStampsAllowedRows(t *testing.T) {
	db := copyFixtureDB(t)
	before := readRows(t, db)
	w := newWriter(t, db)
	n := mustWrite(t, w, touches(t0, append([]string{"missing", "default"}, fixtureIDs...)...))
	if n != len(touchable) {
		t.Errorf("%d rows changed, want %d", n, len(touchable))
	}
	after := readRows(t, db)
	diffOnly(t, before, after, touchable...)
	for _, id := range touchable {
		if got := after[id]["last_accessed_at"]; got != "2026-12-23T12:00:00+00:00" {
			t.Errorf("%s: %v", id, got)
		}
	}
	// The registry reader still reads the file, and sees the stamps.
	store, err := registry.Open(context.Background(), registry.Config{Backend: "sqlite", SQLitePath: db, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if e, ok := store.LastGood().Get("active"); !ok || e.LastAccessedAt != "2026-12-23T12:00:00+00:00" {
		t.Errorf("reader sees %+v", e)
	}
}

// TestWriteTouchesMonotonic: the value only ever goes up.
func TestWriteTouchesMonotonic(t *testing.T) {
	db := copyFixtureDB(t)
	w := newWriter(t, db)
	get := func() string { return fmt.Sprint(readRows(t, db)["active"]["last_accessed_at"]) }
	steps := []struct {
		at   time.Time
		rows int
		want string
	}{
		{t0.Add(10 * time.Second), 1, "2026-12-23T12:00:10+00:00"},
		{t0, 0, "2026-12-23T12:00:10+00:00"},                                               // older: kept
		{t0.Add(10 * time.Second), 0, "2026-12-23T12:00:10+00:00"},                         // equal: kept
		{t0.Add(10*time.Second + time.Microsecond), 1, "2026-12-23T12:00:10.000001+00:00"}, // fraction appears
		{t0.Add(10 * time.Second), 0, "2026-12-23T12:00:10.000001+00:00"},                  // fraction-less is older
		{t0.Add(9*time.Second + 999999*time.Microsecond), 0, "2026-12-23T12:00:10.000001+00:00"},
		{t0.Add(11 * time.Second), 1, "2026-12-23T12:00:11+00:00"},
		{t0.Add(10*time.Second + 999999*time.Microsecond), 0, "2026-12-23T12:00:11+00:00"},
		{t0.AddDate(1, 0, 0), 1, "2027-12-23T12:00:00+00:00"},
	}
	for i, s := range steps {
		before := readRows(t, db)
		if n := mustWrite(t, w, touches(s.at, "active")); n != s.rows {
			t.Errorf("step %d: %d rows, want %d", i, n, s.rows)
		}
		if got := get(); got != s.want {
			t.Errorf("step %d: %q, want %q", i, got, s.want)
		}
		if s.rows == 0 {
			diffOnly(t, before, readRows(t, db))
		}
	}
}

// TestWriteTouchesStoredShapes: a stored value that is not in Python's
// format is replaced (Python's statement is unconditional); a later value in
// Python's format is kept.
func TestWriteTouchesStoredShapes(t *testing.T) {
	for _, c := range []struct {
		stored  string
		written bool
	}{
		{"", true},
		{"garbage", true},
		{"2026-12-23T12:00:00", true},       // naive: Python would read it as local time
		{"2099-01-01T00:00:00Z", true},      // not isoformat()'s offset
		{"2099-01-01T00:00:00-06:00", true}, // another offset
		{"2099-01-01 00:00:00+00:00", true}, // space separator
		{"2099-01-01T00:00:00+00:00", false},
		{"2099-01-01T00:00:00.000001+00:00", false},
		{"2026-12-23T11:59:59.999999+00:00", true},
	} {
		db := copyFixtureDB(t)
		rwExec(t, db, "UPDATE collections SET last_accessed_at = '"+c.stored+"' WHERE id = 'active'")
		n := mustWrite(t, newWriter(t, db), touches(t0, "active"))
		got := readRows(t, db)["active"]["last_accessed_at"]
		if c.written && (n != 1 || got != "2026-12-23T12:00:00+00:00") || !c.written && (n != 0 || got != c.stored) {
			t.Errorf("stored %q: rows=%d value=%v, written want %v", c.stored, n, got, c.written)
		}
	}
}

// TestWriteTouchesNullColumns: NULL state counts as active and a NULL stamp
// is replaced (a table Python creates has NOT NULL on both; this is the
// belt-and-braces case).
func TestWriteTouchesNullColumns(t *testing.T) {
	db := copyFixtureDB(t)
	rwExec(t, db, "CREATE TABLE c2 AS SELECT * FROM collections", "DROP TABLE collections",
		"ALTER TABLE c2 RENAME TO collections",
		"UPDATE collections SET state = NULL, last_accessed_at = NULL WHERE id = 'active'",
		"UPDATE collections SET last_accessed_at = NULL WHERE id = 'dormant'")
	before := readRows(t, db)
	if n := mustWrite(t, newWriter(t, db), touches(t0, "active", "dormant")); n != 1 {
		t.Errorf("%d rows, want 1", n)
	}
	diffOnly(t, before, readRows(t, db), "active")
}

func TestWriteTouchesNeverCreatesTheFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "absent.db")
	_, err := newWriter(t, path).WriteTouches(context.Background(), touches(t0, "a"))
	if r := skipReason(t, err); r != "file" {
		t.Errorf("reason %q, want file", r)
	}
	// Even past the pre-check the DSN cannot create one.
	db, _ := sql.Open("sqlite", WriteDSN(path))
	if _, err := db.Exec("SELECT 1"); err == nil {
		t.Error("mode=rw opened a missing file")
	}
	db.Close()
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Errorf("created %v", ents)
	}
}

// TestWriteTouchesRefusals: every file the writer must not write is left
// byte-identical, with the reason named.
func TestWriteTouchesRefusals(t *testing.T) {
	cases := []struct {
		name, reason string
		setup        func(t *testing.T, db string)
	}{
		{"not-wal", "journal_mode", func(t *testing.T, db string) {
			rwExec(t, db, "PRAGMA journal_mode=DELETE")
		}},
		{"column-missing", "shape", func(t *testing.T, db string) {
			rwExec(t, db, "ALTER TABLE collections DROP COLUMN graph_archived_versions")
		}},
		{"view", "shape", func(t *testing.T, db string) {
			rwExec(t, db, "ALTER TABLE collections RENAME TO real_collections",
				"CREATE VIEW collections AS SELECT * FROM real_collections")
		}},
		{"no-table", "shape", func(t *testing.T, db string) {
			rwExec(t, db, "DROP TABLE collections")
		}},
		{"trigger", "shape", func(t *testing.T, db string) {
			rwExec(t, db, "CREATE TRIGGER bump AFTER UPDATE ON collections BEGIN "+
				"UPDATE collections SET label = 'changed' WHERE id = NEW.id; END")
		}},
		{"trigger-upper-case-table-name", "shape", func(t *testing.T, db string) {
			rwExec(t, db, "CREATE TRIGGER bump2 AFTER UPDATE ON COLLECTIONS BEGIN "+
				"UPDATE collections SET label = 'changed' WHERE id = NEW.id; END")
		}},
		{"not-a-database", "", func(t *testing.T, db string) {
			os.WriteFile(db, []byte(strings.Repeat("this is not sqlite ", 400)), 0o600)
		}},
		{"read-only-file", "file", func(t *testing.T, db string) {
			if os.Geteuid() == 0 {
				t.Skip("root ignores file modes")
			}
			os.Chmod(db, 0o400)
		}},
		{"read-only-directory", "file", func(t *testing.T, db string) {
			if os.Geteuid() == 0 {
				t.Skip("root ignores file modes")
			}
			os.Chmod(filepath.Dir(db), 0o500)
			t.Cleanup(func() { os.Chmod(filepath.Dir(db), 0o700) })
		}},
		{"directory", "file", func(t *testing.T, db string) {
			os.Remove(db)
			os.Mkdir(db, 0o700)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			db := copyFixtureDB(t)
			c.setup(t, db)
			before := dirState(t, filepath.Dir(db))
			tr := NewTracker(TrackerConfig{Writer: newWriter(t, db), Logger: quietLog(),
				Now: func() time.Time { return t0 }})
			tr.Touch("active")
			tr.Touch("archiving")
			n, err := tr.Flush(context.Background())
			if n != 0 || err == nil {
				t.Fatalf("flush wrote: %d %v", n, err)
			}
			if r := skipReason(t, err); c.reason != "" && r != c.reason {
				t.Errorf("reason %q, want %q (%v)", r, c.reason, err)
			}
			if s := tr.Stats(); s.Pending != 2 || s.FlushFailures != 1 || s.RowsWritten != 0 {
				t.Errorf("touches not kept: %+v", s)
			}
			if c.name == "read-only-directory" {
				os.Chmod(filepath.Dir(db), 0o700)
			}
			if after := dirState(t, filepath.Dir(db)); after != before {
				t.Errorf("the refused flush changed files:\n%s\n->\n%s", before, after)
			}
		})
	}
}

func TestWriteTouchesEmptyID(t *testing.T) {
	db := copyFixtureDB(t)
	before := readRows(t, db)
	_, err := newWriter(t, db).WriteTouches(context.Background(), []Touch{{ID: "active", At: t0}, {ID: "", At: t0}})
	if r := skipReason(t, err); r != "empty-id" {
		t.Errorf("reason %q", r)
	}
	diffOnly(t, before, readRows(t, db))
}

// holdWriteLock takes the registry's write lock on another connection (as a
// Python writer in the middle of a transaction) and returns the release.
func holdWriteLock(t *testing.T, path string) (release func()) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=rw&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("UPDATE collections SET label = 'python is writing' WHERE id = 'lost-bare'"); err != nil {
		t.Fatal(err)
	}
	return func() {
		tx.Commit()
		db.Close()
	}
}

// TestFlushWhileLocked: with the write lock held elsewhere (a Python writer
// stuck in a transaction) a flush waits the plan's 10 s busy timeout, then
// gives up with "busy", writes nothing and keeps the touches; requests
// (Touch) are not held up meanwhile; the next flush after the lock is
// released writes them with their ORIGINAL times. Slow by design (it waits
// the full busy timeout); skipped with -short.
func TestFlushWhileLocked(t *testing.T) {
	if testing.Short() {
		t.Skip("waits the full 10 s busy timeout")
	}
	db := copyFixtureDB(t)
	release := holdWriteLock(t, db)
	c := newClock(t0)
	tr := NewTracker(TrackerConfig{Writer: newWriter(t, db), Now: c.Now, Logger: quietLog()})
	tr.Touch("active")
	done := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := tr.Flush(context.Background())
		done <- err
	}()
	for i := 0; i < 1000; i++ {
		tr.Touch("archiving") // never blocks behind the waiting flush
	}
	if el := time.Since(start); el > time.Second {
		t.Errorf("Touch waited on the flush: %v", el)
	}
	err := <-done
	if err == nil {
		t.Fatal("flush succeeded against a held write lock")
	}
	if r := skipReason(t, err); r != "busy" {
		t.Errorf("reason %q, want busy (%v)", r, err)
	}
	if el := time.Since(start); el < 7*time.Second || el > 20*time.Second {
		t.Errorf("waited %v for the lock, want about 10 s (BusyTimeout)", el)
	}
	if s := tr.Stats(); s.Pending != 2 || s.FlushFailures != 1 {
		t.Errorf("%+v", s)
	}
	release()
	c.Add(time.Hour)
	if n, err := tr.Flush(context.Background()); n != 2 || err != nil {
		t.Fatal(n, err)
	}
	rows := readRows(t, db)
	if rows["active"]["last_accessed_at"] != "2026-12-23T12:00:00+00:00" || rows["lost-bare"]["label"] != "python is writing" {
		t.Errorf("after release: %v / %v", rows["active"]["last_accessed_at"], rows["lost-bare"]["label"])
	}
}

// TestWriterHoldsNoConnection: after a flush the process has no descriptor
// on the registry, its -wal or -shm, and a database renamed over the path
// (a restore) is the one the next flush writes.
func TestWriterHoldsNoConnection(t *testing.T) {
	db := copyFixtureDB(t)
	w := newWriter(t, db)
	mustWrite(t, w, touches(t0, "active"))
	fds, err := os.ReadDir("/proc/self/fd")
	if err == nil {
		for _, fd := range fds {
			if target, _ := os.Readlink("/proc/self/fd/" + fd.Name()); strings.HasPrefix(target, db) {
				t.Errorf("descriptor still open on %s", target)
			}
		}
	}
	other := copyFixtureDB(t)
	for _, suffix := range []string{"-wal", "-shm"} {
		os.Remove(db + suffix)
	}
	if err := os.Rename(other, db); err != nil {
		t.Fatal(err)
	}
	if got := readRows(t, db)["active"]["last_accessed_at"]; got != "" {
		t.Fatalf("the renamed-in database already has a stamp: %v", got)
	}
	mustWrite(t, w, touches(t0.Add(time.Second), "active"))
	if got := readRows(t, db)["active"]["last_accessed_at"]; got != "2026-12-23T12:00:01+00:00" {
		t.Errorf("the flush after the rename wrote %v", got)
	}
}

// TestWriterFromSettings: no writer unless the switch is on AND the backend
// is sqlite; the switch defaults to off.
func TestWriterFromSettings(t *testing.T) {
	def, probs := settings.Load(map[string]string{})
	if len(probs) != 0 {
		t.Fatal(probs)
	}
	if def.GoRegistryTouchEnabled {
		t.Fatal("GO_REGISTRY_TOUCH_ENABLED must default to false")
	}
	if w, why := WriterFromSettings(def, quietLog()); w != nil || !strings.Contains(why, "GO_REGISTRY_TOUCH_ENABLED") {
		t.Errorf("default settings gave a writer: %v %q", w, why)
	}
	for _, c := range []struct {
		env    map[string]string
		writer bool
	}{
		{map[string]string{"COLLECTION_STORE_BACKEND": "sqlite", "COLLECTION_STORE_PATH": "/nonexistent/r.db"}, false},
		{map[string]string{"GO_REGISTRY_TOUCH_ENABLED": "false", "COLLECTION_STORE_BACKEND": "sqlite"}, false},
		{map[string]string{"GO_REGISTRY_TOUCH_ENABLED": "true"}, false}, // json default
		{map[string]string{"GO_REGISTRY_TOUCH_ENABLED": "true", "COLLECTION_STORE_BACKEND": "json"}, false},
		{map[string]string{"GO_REGISTRY_TOUCH_ENABLED": "true", "COLLECTION_STORE_BACKEND": "memory"}, false},
		{map[string]string{"GO_REGISTRY_TOUCH_ENABLED": "true", "COLLECTION_STORE_BACKEND": "postgres"}, false},
		{map[string]string{"GO_REGISTRY_TOUCH_ENABLED": "true", "COLLECTION_STORE_BACKEND": "sqlite",
			"COLLECTION_STORE_PATH": "/nonexistent/r.db"}, true},
		{map[string]string{"GO_REGISTRY_TOUCH_ENABLED": "true", "COLLECTION_STORE_BACKEND": "SQLite",
			"COLLECTION_STORE_PATH": "/nonexistent/r.db"}, true},
	} {
		st, probs := settings.Load(c.env)
		if len(probs) != 0 {
			t.Fatal(c.env, probs)
		}
		w, why := WriterFromSettings(st, quietLog())
		if (w != nil) != c.writer || (w == nil) == (why == "") {
			t.Errorf("%v: writer=%v why=%q, want writer=%v", c.env, w != nil, why, c.writer)
		}
		if sw, ok := w.(*SQLiteWriter); ok && sw.Path() != "/nonexistent/r.db" {
			t.Errorf("path %q", sw.Path())
		}
	}
}

// TestDisabledWritesNothing: the default configuration, end to end over a
// real registry: gate, touches, flushes and shutdown leave the directory
// byte-identical (not even a -shm from the tracker) and the touches counted.
func TestDisabledWritesNothing(t *testing.T) {
	db := copyFixtureDB(t)
	store, err := registry.Open(context.Background(), registry.Config{Backend: "sqlite", SQLitePath: db, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	before := dirState(t, filepath.Dir(db)) // after the READER's open (it may create -shm)
	st, _ := settings.Load(map[string]string{"COLLECTION_STORE_BACKEND": "sqlite", "COLLECTION_STORE_PATH": db})
	w, _ := WriterFromSettings(st, quietLog())
	tr := NewTracker(TrackerConfig{Writer: w, Interval: 50 * time.Millisecond, Logger: quietLog()})
	g := NewGate(GateConfig{Lookup: store.Lookup, Tracker: tr, RetryAfter: 30})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		tr.Run(ctx)
		close(done)
	}()
	for i := 0; i < 20; i++ {
		for _, id := range fixtureIDs {
			if _, err := g.Check(ctx, id, i%2 == 0); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	s := tr.Stats()
	if s.WritesEnabled || s.Touched != uint64(20*len(touchable)) || s.Pending != len(touchable) || s.Flushes != 0 {
		t.Errorf("%+v", s)
	}
	if after := dirState(t, filepath.Dir(db)); after != before {
		t.Errorf("files changed with writes disabled:\n%s\n->\n%s", before, after)
	}
}

// TestEnabledEndToEnd: gate + tracker + writer over a real registry: the
// allowed rows are stamped at shutdown, refused rows never.
func TestEnabledEndToEnd(t *testing.T) {
	db := copyFixtureDB(t)
	before := readRows(t, db)
	store, err := registry.Open(context.Background(), registry.Config{Backend: "sqlite", SQLitePath: db, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	st, _ := settings.Load(map[string]string{"GO_REGISTRY_TOUCH_ENABLED": "true",
		"COLLECTION_STORE_BACKEND": "sqlite", "COLLECTION_STORE_PATH": db})
	w, why := WriterFromSettings(st, quietLog())
	if w == nil {
		t.Fatal(why)
	}
	tr := NewTracker(TrackerConfig{Writer: w, Interval: time.Hour, Logger: quietLog()})
	g := NewGate(GateConfig{Lookup: store.Lookup, Tracker: tr, RetryAfter: 30})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		tr.Run(ctx)
		close(done)
	}()
	start := time.Now()
	for _, id := range append([]string{"missing"}, fixtureIDs...) {
		g.Check(ctx, id, false)
	}
	cancel() // graceful shutdown: the pending touches are flushed
	<-done
	after := readRows(t, db)
	diffOnly(t, before, after, touchable...)
	for _, id := range touchable {
		at, ok := ParseStamp(fmt.Sprint(after[id]["last_accessed_at"]))
		if !ok || at.Before(start.Add(-time.Second)) || at.After(time.Now().Add(time.Second)) {
			t.Errorf("%s stamped %v", id, after[id]["last_accessed_at"])
		}
	}
	if s := tr.Stats(); s.Pending != 0 || s.Flushes != 1 || s.RowsWritten != uint64(len(touchable)) {
		t.Errorf("%+v", s)
	}
}

// TestFlushRecoversWhenTheFileAppears: a missing registry is a skipped
// flush, not a lost touch.
func TestFlushRecoversWhenTheFileAppears(t *testing.T) {
	src := copyFixtureDB(t)
	db := filepath.Join(t.TempDir(), "later.db")
	tr := NewTracker(TrackerConfig{Writer: newWriter(t, db), Now: func() time.Time { return t0 }, Logger: quietLog()})
	tr.Touch("active")
	if _, err := tr.Flush(context.Background()); err == nil {
		t.Fatal("flush into a missing file succeeded")
	}
	if err := os.Rename(src, db); err != nil {
		t.Fatal(err)
	}
	if n, err := tr.Flush(context.Background()); n != 1 || err != nil {
		t.Fatal(n, err)
	}
	if got := readRows(t, db)["active"]["last_accessed_at"]; got != "2026-12-23T12:00:00+00:00" {
		t.Errorf("%v", got)
	}
}

