package registry

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/tenantapi/sqliteread"
	"golang.org/x/sys/unix"
)

// The tests in this file are for review findings F1 and F2 of the registry
// freshness change:
//
//	F1  a WAL commit whose fsync is slow was missed: the -wal's size and
//	    mtime move when the frames are written, the commit becomes visible
//	    only when the wal-index header is written after the fsync, and a
//	    token of file metadata sampled in between was published with the old
//	    content. The token now carries the wal-index header (token.go).
//	F2  a registry known to have changed and not readable served hits from
//	    the old snapshot (ErrStale, rule 1).

// --- the file states of an in-flight commit, without SQLite ---------------

// walIndexHdr is one 48-byte WalIndexHdr (wal.c). Only the fields the test
// moves are parameters. The checksum is the one SQLite stores (native
// words): the token refuses a header without it.
func walIndexHdr(iChange, mxFrame uint32, isInit byte) []byte {
	h := make([]byte, shmHdrCopy)
	binary.LittleEndian.PutUint32(h[0:], 3007000) // iVersion
	binary.LittleEndian.PutUint32(h[8:], iChange)
	h[shmIsInit] = isInit
	binary.LittleEndian.PutUint16(h[14:], 4096)       // szPage
	binary.LittleEndian.PutUint32(h[16:], mxFrame)    // mxFrame
	binary.LittleEndian.PutUint32(h[20:], 2)          // nPage
	binary.LittleEndian.PutUint64(h[32:], 0x5a17c0de) // aSalt
	s1, s2 := shmChecksum(h)
	binary.NativeEndian.PutUint32(h[shmCksumOff:], s1)
	binary.NativeEndian.PutUint32(h[shmCksumOff+4:], s2)
	return h
}

// walState is a database, a -wal and a -shm written by the test, byte by
// byte, in the states a SQLite writer puts them in.
type walState struct {
	t    *testing.T
	path string
}

func newWALState(t *testing.T) *walState {
	t.Helper()
	w := &walState{t: t, path: filepath.Join(t.TempDir(), "registry.sqlite")}
	w.write(w.path, 0, make([]byte, 8192))
	w.write(w.path+"-wal", 0, append([]byte("\x37\x7f\x06\x82 wal header, salts ......."), make([]byte, 3*4120)...))
	w.write(w.path+"-shm", 0, make([]byte, 32768))
	w.header(walIndexHdr(7, 3, 1), walIndexHdr(7, 3, 1))
	return w
}

func (w *walState) write(path string, off int64, b []byte) {
	w.t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		w.t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt(b, off); err != nil {
		w.t.Fatal(err)
	}
}

// header stores the two wal-index header copies the way a writer does: the
// second first. A nil copy is left as it is.
func (w *walState) header(first, second []byte) {
	if second != nil {
		w.write(w.path+"-shm", shmHdrCopy, second)
	}
	if first != nil {
		w.write(w.path+"-shm", 0, first)
	}
}

// appendFrames is the first half of a commit: frames written to the -wal.
func (w *walState) appendFrames() {
	st, err := os.Stat(w.path + "-wal")
	if err != nil {
		w.t.Fatal(err)
	}
	w.write(w.path+"-wal", st.Size(), make([]byte, 4120))
}

// fileRecords is what the token of the first freshness change recorded:
// the stat of the database and of the -wal.
func (w *walState) fileRecords() string {
	var out []string
	for _, p := range []string{w.path, w.path + "-wal"} {
		var st unix.Stat_t
		if err := unix.Stat(p, &st); err != nil {
			out = append(out, err.Error())
			continue
		}
		out = append(out, fmt.Sprint(st.Ino, st.Size, st.Mtim, st.Ctim))
	}
	return strings.Join(out, "|")
}

func pastMargin() { time.Sleep(settleMargin + 50*time.Millisecond) }

func mustToken(t *testing.T, p *walProbe) (string, bool) {
	t.Helper()
	tok, settled, err := p.token()
	if err != nil {
		t.Fatalf("token: %v", err)
	}
	return tok, settled
}

// TestTokenSeesTheWalIndexHeader is F1 as file states, deterministic and
// without a writer process: "frames written" and "header written" differ in
// nothing but the wal-index header, and the token must tell them apart; a
// header being written is never trusted; and what a READER does to the -shm
// does not move the token.
func TestTokenSeesTheWalIndexHeader(t *testing.T) {
	w := newWALState(t)
	p := newWALProbe(w.path, nil)
	defer p.close()

	// The writer wrote its frames and sits in fsync, for longer than the
	// settle margin.
	w.appendFrames()
	pastMargin()
	records := w.fileRecords()
	inFlight, settled := mustToken(t, p)
	if !settled {
		t.Fatal("setup: the token of the in-flight state must be settled (that is the hazard)")
	}
	if again, s2 := mustToken(t, p); again != inFlight || !s2 {
		t.Fatal("two samples of one state differ")
	}

	// The fsync returned: the header is written, second copy first.
	w.header(nil, walIndexHdr(8, 4, 1))
	torn, s := mustToken(t, p)
	if s || torn == inFlight || !strings.Contains(torn, "~t") {
		t.Errorf("a header being written: settled=%v token=%q", s, torn)
	}
	w.header(walIndexHdr(8, 4, 1), nil)
	visible, s := mustToken(t, p)
	if visible == inFlight {
		t.Fatal("the commit became visible and the token did not change (finding F1)")
	}
	if !s {
		t.Error("the token after the commit is not settled: every call would refresh")
	}
	if got := w.fileRecords(); got != records {
		t.Fatalf("test setup: the commit point must not touch the database or the -wal\n%s\n%s", records, got)
	}

	// A reader's traces: read marks behind the header, and the -shm's own
	// timestamps. Neither is in the token.
	w.write(w.path+"-shm", shmHdrSize+4, []byte{9, 9, 9, 9, 8, 8, 8, 8})
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(w.path+"-shm", future, future); err != nil {
		t.Fatal(err)
	}
	if got, s := mustToken(t, p); got != visible || !s {
		t.Errorf("a reader's read mark moved the token (a refresh loop): %q -> %q settled=%v", visible, got, s)
	}

	// The first connection to open truncates the -shm and recovers it.
	if err := os.Truncate(w.path+"-shm", 3); err != nil {
		t.Fatal(err)
	}
	if got, s := mustToken(t, p); s || !strings.Contains(got, "~s") {
		t.Errorf("a truncated -shm: settled=%v token=%q", s, got)
	}
	w.write(w.path+"-shm", 0, make([]byte, 32768))
	if got, s := mustToken(t, p); s || !strings.Contains(got, "~i") {
		t.Errorf("an uninitialised header: settled=%v token=%q", s, got)
	}
	w.header(walIndexHdr(0, 4, 1), walIndexHdr(0, 4, 1)) // recovery resets iChange
	recovered, s := mustToken(t, p)
	if !s {
		t.Error("a recovered header is not settled")
	}
	w.header(walIndexHdr(0, 4, 1), walIndexHdr(0, 4, 1)) // the same recovery again
	if got, _ := mustToken(t, p); got != recovered {
		t.Error("a repeated recovery of the same -wal moved the token (a refresh loop)")
	}

	// The -shm replaced by another file with the same header: a new token,
	// and the old descriptor is given up: closed by the descriptor gate, at
	// once here, where no SQLite connection is open.
	b, _ := os.ReadFile(w.path + "-shm")
	if err := os.WriteFile(w.path+"-shm.new", b, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(w.path+"-shm.new", w.path+"-shm"); err != nil {
		t.Fatal(err)
	}
	if got, _ := mustToken(t, p); got == recovered {
		t.Error("a replaced -shm kept the token")
	}
	if st := p.family().Stats(); st.Retired != 0 || st.Open != 2 || p.shm.Load() == nil || p.wal.Load() == nil {
		t.Errorf("after a replaced -shm: %+v, want the two kept descriptors and nothing retired", st)
	}

	// A header whose checksum is wrong is one SQLite would not use (F3).
	bad := walIndexHdr(0, 4, 1)
	bad[shmCksumOff] ^= 1
	w.header(bad, bad)
	if got, s := mustToken(t, p); s || !strings.Contains(got, "~c") {
		t.Errorf("a header with a wrong checksum: settled=%v token=%q", s, got)
	}
	w.header(walIndexHdr(0, 4, 1), walIndexHdr(0, 4, 1))

	// Frames but no -shm: a wal-index nobody can see (EXCLUSIVE locking mode).
	os.Remove(w.path + "-shm")
	if got, s := mustToken(t, p); s || !strings.Contains(got, "~x") {
		t.Errorf("a non-empty -wal without a -shm: settled=%v token=%q", s, got)
	}
	// No -shm and an empty -wal: nothing is open; the database record decides.
	if err := os.Truncate(w.path+"-wal", 0); err != nil {
		t.Fatal(err)
	}
	idle, s := mustToken(t, p)
	if !s || strings.Contains(idle, "~") {
		t.Errorf("an idle database: settled=%v token=%q", s, idle)
	}
	w.write(w.path, 100, []byte{1}) // a checkpoint or a rollback-journal commit
	if got, s := mustToken(t, p); got == idle || s {
		t.Errorf("a write to the database file: token changed=%v settled=%v", got != idle, s)
	}

	// Nothing can be sampled: an error, never a settled token.
	if os.Geteuid() != 0 {
		dir := filepath.Dir(w.path)
		os.Chmod(dir, 0)
		_, s, err := p.token()
		os.Chmod(dir, 0o755)
		if err == nil || s {
			t.Errorf("an unreachable directory: settled=%v err=%v", s, err)
		}
	}
}

// stateSource is the real token over walState files, with the content a
// reader would get scripted by the test.
type stateSource struct {
	probe   *walProbe
	visible atomic.Pointer[[]Entry]
	loads   atomic.Int64
}

func (s *stateSource) Token(context.Context) (string, bool, error) { return s.probe.token() }
func (s *stateSource) Load(context.Context) ([]Entry, error) {
	s.loads.Add(1)
	return append([]Entry(nil), *s.visible.Load()...), nil
}
func (s *stateSource) Describe() string { return "states" }
func (s *stateSource) Close() error     { s.probe.close(); return nil }

// TestInFlightCommitIsNotMissed is the sequence of finding F1 through the
// Store: the reader refreshes while the writer is in its fsync (and gets
// the old content under a settled token), the commit completes, and the
// next call must see it. With the token of the first change this failed.
func TestInFlightCommitIsNotMissed(t *testing.T) {
	w := newWALState(t)
	src := &stateSource{probe: newWALProbe(w.path, nil)}
	old := []Entry{{ID: "a", Collection: "c_a"}}
	src.visible.Store(&old)

	w.appendFrames() // the commit of "b": frames written, fsync in progress
	pastMargin()
	s := openSource(t, src, 0) // the refresh inside the fsync: old content
	defer s.Close()
	if !s.cur.Load().settled {
		t.Fatal("setup: the stale snapshot must have been published under a settled token")
	}
	n := src.loads.Load()
	if found(t, s, "b") {
		t.Fatal("setup: the commit is not visible yet")
	}
	if src.loads.Load() != n {
		t.Fatal("setup: an unchanged settled token must not read")
	}

	// The fsync returns; the writer publishes the commit.
	both := []Entry{{ID: "a", Collection: "c_a"}, {ID: "b", Collection: "c_b"}}
	src.visible.Store(&both)
	w.header(walIndexHdr(8, 4, 1), walIndexHdr(8, 4, 1))
	if !found(t, s, "b") {
		t.Fatal("a commit that completed before the call was not seen (finding F1)")
	}
	if !listed(t, s, "b") {
		t.Fatal("the listing lacks the commit")
	}
	// And then nothing is read again.
	pastMargin()
	found(t, s, "b")
	n = src.loads.Load()
	for i := 0; i < 1000; i++ {
		found(t, s, "b")
	}
	if got := src.loads.Load() - n; got != 0 {
		t.Errorf("%d reads of an unchanged registry", got)
	}
}

// --- against real writers ---------------------------------------------------

// TestExclusiveWriterIsInFlux: a writer in EXCLUSIVE locking mode keeps its
// wal-index in heap memory. Its commits cannot be seen in any file but the
// -wal, so that state is never trusted.
func TestExclusiveWriterIsInFlux(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.sqlite")
	py := startSession(t, "sqlite", path)
	py.do("create", "id", "a")
	py.do("hold_exclusive", "id", "a", "label", "exclusive")
	if _, err := os.Stat(path + "-shm"); err == nil {
		t.Skip("this SQLite build created a -shm for an EXCLUSIVE-mode connection: nothing to test")
	}
	p := newWALProbe(path, nil)
	defer p.close()
	pastMargin()
	tok, settled := mustToken(t, p)
	if settled || !strings.Contains(tok, "~x") {
		t.Errorf("EXCLUSIVE-mode writer: settled=%v token=%q (want in flux)", settled, tok)
	}
	py.do("release")
}

// TestRollbackJournalCommits: a database NOT in WAL mode. The database
// file's record decides: the writer holds the exclusive file lock from its
// first write to the file until the commit, so a reader never reads in
// between.
func TestRollbackJournalCommits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.sqlite")
	py := startSession(t, "sqlite", path)
	py.do("create", "id", "a")
	if mode := strings.Trim(string(py.do("journal_mode", "mode", "DELETE")), `"`); mode != "delete" {
		t.Fatalf("journal mode %q", mode)
	}
	s := openFresh(t, "sqlite", path)
	stop := backgroundCalls(s)
	defer stop()
	misses := 0
	for i := 0; i < 400; i++ {
		label := fmt.Sprintf("step %04d", i)
		py.do("raw_label", "id", "a", "label", label)
		if e, ok, err := s.Lookup(context.Background(), "a"); err != nil || !ok || e.Label != label {
			misses++
		}
	}
	if misses != 0 {
		t.Errorf("%d of 400 rollback-journal commits were not seen by the next Lookup", misses)
	}
	if _, err := os.Stat(path + "-shm"); err == nil {
		t.Error("test setup: a -shm exists, the database is not in a rollback journal mode")
	}
	assertQuiet(t, s, 10000)
}

// backgroundCalls is the other traffic of the reproduction: one caller that takes
// a Snapshot every millisecond, so a refresh lands inside every slow commit.
func backgroundCalls(s *Store) (stop func()) {
	done, quit := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-quit:
				return
			default:
			}
			s.Snapshot()
			time.Sleep(time.Millisecond)
		}
	}()
	return func() { close(quit); <-done }
}

// waitQuiet returns when the last write has settled and the reader's own
// traces in the -shm no longer cause a refresh.
func waitQuiet(t testing.TB, s *Store) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		s.Snapshot()
		before := s.Stats().Loads
		time.Sleep(settleMargin + 50*time.Millisecond)
		s.Snapshot()
		s.Snapshot()
		if s.Stats().Loads == before {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the registry never settled: every call refreshes (a refresh loop)")
		}
	}
}

// assertQuiet: once the last write has settled, n calls from 8 goroutines
// read nothing at all.
func assertQuiet(t *testing.T, s *Store, n int) {
	t.Helper()
	waitQuiet(t, s)
	st := s.Stats()
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < n/8; i++ {
				switch i % 3 {
				case 0:
					s.Snapshot()
				case 1:
					s.Lookup(context.Background(), "nope")
				default:
					s.Lookup(context.Background(), "a")
				}
			}
		}()
	}
	wg.Wait()
	after := s.Stats()
	if got := after.Loads - st.Loads; got != 0 {
		t.Errorf("%d refreshes in %d calls with no writer, want 0", got, n)
	}
	if calls := after.Checks - st.Checks; after.Unchanged-st.Unchanged != calls {
		t.Errorf("%d of %d calls were not answered by the token alone", calls-(after.Unchanged-st.Unchanged), calls)
	}
}

// TestSteadyStateReadsNothing (case f): the reader's own connection creates
// the -shm, recovers it and writes read marks. That must not move the token:
// after the last write settles, 10,000 calls cause ZERO refreshes, in every
// state a writer can leave the files in.
func TestSteadyStateReadsNothing(t *testing.T) {
	t.Run("no connection, frames in the -wal", func(t *testing.T) {
		// Nobody has the database open: every refresh of the reader is the
		// first connection and rebuilds the -shm.
		tmp := copyFixture(t, committedFixtures, "sqlite_wal_pending.db", "sqlite_wal_pending.db-wal")
		s := openSQLiteStore(t, filepath.Join(tmp, "sqlite_wal_pending.db"))
		assertQuiet(t, s, 10000)
	})
	for _, mode := range []string{"per-op", "held"} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "registry.sqlite")
			py := startSession(t, "sqlite", path)
			py.do("create", "id", "a")
			if mode == "held" {
				py.do("hold")
			}
			s := openFresh(t, "sqlite", path)
			for i := 0; i < 5; i++ {
				py.do("put", "id", fmt.Sprintf("w%d", i))
				before := s.Stats().Loads
				if !found(t, s, fmt.Sprintf("w%d", i)) {
					t.Fatal("write not seen")
				}
				assertQuiet(t, s, 10000)
				t.Logf("%s: write %d: %d refreshes until quiet, then 0 in 10,000 calls",
					mode, i, s.Stats().Loads-before)
			}
		})
	}
}

// TestGoWriterIsSeen: commits by a connection of THIS process (the lifecycle
// writer of step P11 works like that) are seen like Python's, on a held
// connection whose -wal stays.
func TestGoWriterIsSeen(t *testing.T) {
	tmp := copyFixture(t, committedFixtures, "sqlite_current.db")
	path := filepath.Join(tmp, "sqlite_current.db")
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		t.Fatal(err)
	}
	s := openSQLiteStore(t, path)
	for i := 0; i < 300; i++ {
		label := fmt.Sprintf("go %04d", i)
		if _, err := db.Exec("UPDATE collections SET label = ? WHERE id = 'minimal'", label); err != nil {
			t.Fatal(err)
		}
		if e, ok, err := s.Lookup(context.Background(), "minimal"); err != nil || !ok || e.Label != label {
			t.Fatalf("commit %d by an in-process connection not seen: ok=%v err=%v", i, ok, err)
		}
	}
}

// TestTokenKeepsThisProcessLocks: closing ANY descriptor of a file drops
// every POSIX lock the process holds on it. The token reads the -shm, on
// which an in-process SQLite writer (the lifecycle writer) holds the WAL
// write lock; sampling it, from many goroutines and across refreshes, must
// not release that lock: a writer in another process must stay locked out.
func TestTokenKeepsThisProcessLocks(t *testing.T) {
	py := pythonCmd()
	if py == "" {
		t.Skip("SKIPPED — NO PYTHON: the lock is probed from a second process")
	}
	tmp := copyFixture(t, committedFixtures, "sqlite_current.db")
	path := filepath.Join(tmp, "sqlite_current.db")
	// Through the gate, like every SQLite connection of the tenant API.
	db, err := sqliteread.OpenDB(path, "file:"+path+"?_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		t.Fatal(err)
	}
	s := openSQLiteStore(t, path)
	probe := func() string {
		out, err := exec.Command(py, "-I", "-c", `
import sqlite3, sys
c = sqlite3.connect(sys.argv[1], timeout=0.2, isolation_level=None)
try:
    c.execute("BEGIN IMMEDIATE")
    c.execute("ROLLBACK")
    print("acquired")
except sqlite3.OperationalError as e:
    print("locked:", e)
`, path).CombinedOutput()
		if err != nil {
			t.Fatalf("lock probe: %v\n%s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if got := probe(); got != "acquired" {
		t.Fatalf("setup: the database is locked with no writer: %s", got)
	}
	tx, err := db.Begin() // BEGIN IMMEDIATE: holds the WAL write lock on the -shm
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec("UPDATE collections SET label = 'held' WHERE id = 'minimal'"); err != nil {
		t.Fatal(err)
	}
	if got := probe(); !strings.HasPrefix(got, "locked") {
		t.Fatalf("setup: the in-process write lock is not visible to another process: %s", got)
	}
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				s.Snapshot()
				if i%50 == 0 {
					_ = s.Refresh(context.Background())
				}
			}
		}()
	}
	wg.Wait()
	if got := probe(); !strings.HasPrefix(got, "locked") {
		t.Fatalf("token checks and refreshes released the in-process writer's lock: %s", got)
	}
}

// TestConcurrentCallersSeeTheCommit (case g, the single-flight join): after
// every commit 32 goroutines call at once. None may be served by a refresh
// whose token was sampled before the commit. 300 commits per mode by
// default; the acceptance run of the fix was REGISTRY_CONCURRENT_COMMITS=2000.
func TestConcurrentCallersSeeTheCommit(t *testing.T) {
	n := envInt("REGISTRY_CONCURRENT_COMMITS", 300)
	for _, mode := range []string{"per-op", "held"} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "registry.sqlite")
			py := startSession(t, "sqlite", path)
			py.do("put", "id", "seed")
			if mode == "held" {
				py.do("hold")
			}
			s := openFresh(t, "sqlite", path)
			stop := backgroundCalls(s)
			defer stop()
			missed, iterations := 0, 0
			for i := 0; i < n; i++ {
				id := fmt.Sprintf("c%05d", i)
				py.do("put", "id", id)
				if m := lookupAll(s, id, 32, true); m != 0 {
					missed += m
					iterations++
				}
				if i%4 == 3 {
					py.do("delete", "id", id)
					if m := lookupAll(s, id, 32, false); m != 0 {
						missed += m
						iterations++
					}
				}
			}
			t.Logf("%s: %d commits x 32 concurrent lookups: %d lookups wrong in %d iterations; %+v",
				mode, n+n/4, missed, iterations, s.Stats())
			if missed != 0 {
				t.Errorf("%d concurrent lookups did not see the commit made before them", missed)
			}
		})
	}
}

// lookupAll runs par concurrent lookups of id and counts those that do not
// answer want (an error counts).
func lookupAll(s *Store, id string, par int, want bool) int {
	var wrong atomic.Int64
	var wg sync.WaitGroup
	for g := 0; g < par; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, ok, err := s.Lookup(context.Background(), id); err != nil || ok != want {
				wrong.Add(1)
			}
		}()
	}
	wg.Wait()
	return int(wrong.Load())
}

func envInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
		return v
	}
	return def
}

// --- the slow-fsync reproduction (needs strace) -----------------------------

// straceArgs returns the strace command line that delays every fsync and
// fdatasync of the traced process tree by delay, or skips the test LOUDLY
// when strace cannot do that here (not installed, ptrace not permitted, no
// syscall tampering).
func straceArgs(t *testing.T, delay time.Duration) []string {
	t.Helper()
	const skip = "SKIPPED — NO STRACE FAULT INJECTION: this test delays the Python writer's " +
		"fsync with `strace -e inject=fsync:delay_enter=...` to hold a commit between " +
		"\"frames written\" and \"visible\". The deterministic form of the same sequence " +
		"still runs (TestInFlightCommitIsNotMissed). Reason: "
	strace, err := exec.LookPath("strace")
	if err != nil {
		t.Skip(skip + "strace is not installed")
	}
	py := pythonCmd()
	if py == "" {
		t.Skip(skip + "no python to trace")
	}
	// Prove the delay is applied: one fsync under a 300 ms delay. With
	// --seccomp-bpf (strace 5.3+) only the traced calls stop the process.
	reason := ""
	for _, extra := range [][]string{{"--seccomp-bpf"}, nil} {
		args := func(d time.Duration) []string {
			return append(append([]string{strace}, extra...), "-f", "-qq", "-o", "/dev/null",
				"-e", "trace=fsync,fdatasync",
				"-e", fmt.Sprintf("inject=fsync,fdatasync:delay_enter=%d", d.Microseconds()))
		}
		probe := append(args(300*time.Millisecond), py, "-I", "-c",
			"import os,sys,time\nf=open(sys.argv[1],'w')\nt=time.monotonic()\nos.fsync(f.fileno())\nprint(time.monotonic()-t)",
			filepath.Join(t.TempDir(), "probe"))
		out, err := exec.Command(probe[0], probe[1:]...).Output()
		if err != nil {
			reason = "strace failed: " + err.Error()
			continue
		}
		if took, _ := strconv.ParseFloat(strings.TrimSpace(string(out)), 64); took < 0.25 {
			reason = "the injected delay was not applied (fsync took " + strings.TrimSpace(string(out)) + " s)"
			continue
		}
		return args(delay)
	}
	t.Skip(skip + reason)
	return nil
}

// TestSlowFsyncCommits is the reviewer's reproduction of finding F1, kept as the
// integration proof: the Python writer runs under strace with every fsync
// delayed, other traffic refreshes the registry inside the delay, and after
// EVERY commit the next Lookup (or 32 at once) must see it.
//
//	held      a second connection stays open: commits pile up in the -wal
//	per-op    a connection per commit, as the Python API works
//	rollback  the database is not in WAL mode
//
// By default a short run at 115 ms. The acceptance run of the fix:
//
//	REGISTRY_FSYNC_DELAYS_MS=85,115,200,1000 REGISTRY_FSYNC_COMMITS=300
func TestSlowFsyncCommits(t *testing.T) {
	delays := []int{115}
	if v := os.Getenv("REGISTRY_FSYNC_DELAYS_MS"); v != "" {
		delays = nil
		for _, f := range strings.Split(v, ",") {
			d, err := strconv.Atoi(strings.TrimSpace(f))
			if err != nil {
				t.Fatalf("REGISTRY_FSYNC_DELAYS_MS: %v", err)
			}
			delays = append(delays, d)
		}
	}
	commits := envInt("REGISTRY_FSYNC_COMMITS", 10)
	modes := []string{"held", "per-op", "rollback"}
	if v := os.Getenv("REGISTRY_FSYNC_MODES"); v != "" {
		modes = strings.Split(v, ",")
	}
	for _, ms := range delays {
		for _, mode := range modes {
			t.Run(fmt.Sprintf("%s/%dms", mode, ms), func(t *testing.T) {
				wrap := straceArgs(t, time.Duration(ms)*time.Millisecond)
				path := filepath.Join(t.TempDir(), "registry.sqlite")
				cmd := generator(t, "session", "--backend", "sqlite", "--path", path)
				traced := exec.Command(wrap[0], append(wrap[1:], cmd.Args...)...)
				traced.Env, traced.Dir = cmd.Env, cmd.Dir
				py := startSessionCmd(t, traced)
				py.do("put", "id", "seed")
				switch mode {
				case "held":
					py.do("hold")
				case "rollback":
					py.do("journal_mode", "mode", "DELETE")
				}
				s := openFresh(t, "sqlite", path)
				stop := backgroundCalls(s)
				defer stop()
				missed, late := 0, 0
				start := time.Now()
				for i := 0; i < commits; i++ {
					id, want, label := fmt.Sprintf("c%05d", i), true, ""
					switch {
					case mode == "rollback":
						id, label = "seed", fmt.Sprintf("step %05d", i)
						py.do("raw_label", "id", id, "label", label)
					case i%4 == 3: // purge the collection created just before
						id, want = fmt.Sprintf("c%05d", i-1), false
						py.do("delete", "id", id)
					default:
						py.do("put", "id", id)
					}
					ok := true
					if i%2 == 1 && label == "" {
						ok = lookupAll(s, id, 32, want) == 0
					} else {
						e, got, err := s.Lookup(context.Background(), id)
						ok = err == nil && got == want && (label == "" || e.Label == label)
					}
					if ok {
						continue
					}
					missed++
					// Would the old settle margin have healed it?
					time.Sleep(settleMargin + 50*time.Millisecond)
					if e, got, err := s.Lookup(context.Background(), id); err != nil || got != want ||
						(label != "" && e.Label != label) {
						late++
					}
				}
				t.Logf("fsync delay %d ms, %s: %d commits in %s, %d missed by the next call "+
					"(%d still missed 150 ms later); %+v", ms, mode, commits,
					time.Since(start).Round(time.Millisecond), missed, late, s.Stats())
				if missed != 0 {
					t.Errorf("%d of %d commits were not seen by the call after them", missed, commits)
				}
			})
		}
	}
}

// --- finding F2 against real files -----------------------------------------

// TestPurgedThenBrokenServesNothing: Python purges a collection, then the
// registry file is broken (replaced by junk; made unreadable). The token
// shows the change and the refresh fails, so the purged collection, every
// other collection and the listing are all refused at once (the first
// change served the purged one from the old snapshot for 30 s). After the
// repair the next call is served.
func TestPurgedThenBrokenServesNothing(t *testing.T) {
	breaks := map[string]func(t *testing.T, path string) (repair func()){
		"replaced by junk": func(t *testing.T, path string) func() {
			good := path + ".good"
			if err := os.Rename(path, good); err != nil {
				t.Fatal(err)
			}
			writeAtomic(t, path, []byte(strings.Repeat("this is not a database. ", 64)))
			return func() {
				if err := os.Rename(good, path); err != nil {
					t.Fatal(err)
				}
			}
		},
		"unreadable": func(t *testing.T, path string) func() {
			if os.Geteuid() == 0 {
				t.Skip("root reads a mode-0 file")
			}
			if err := os.Chmod(path, 0); err != nil {
				t.Fatal(err)
			}
			return func() {
				if err := os.Chmod(path, 0o644); err != nil {
					t.Fatal(err)
				}
			}
		},
	}
	for name, breakIt := range breaks {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "registry.sqlite")
			py := startSession(t, "sqlite", path)
			py.do("put", "id", "seed")
			py.do("put", "id", "victim")
			s, err := Open(ctx, Config{Backend: "sqlite", SQLitePath: path,
				ReloadInterval: 5 * time.Second, Logger: quietLog()}) // a 30 s staleness bound
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if !found(t, s, "victim") || !found(t, s, "seed") {
				t.Fatal("setup")
			}
			pastMargin()
			found(t, s, "victim") // the snapshot is now published under a settled token

			py.do("delete", "id", "victim")
			repair := breakIt(t, path)
			refused := func(what string, err error) {
				t.Helper()
				var se *StaleError
				if !errors.As(err, &se) || !errors.Is(err, ErrStale) || !se.Outdated {
					t.Fatalf("%s on a changed, unreadable registry: %v (want ErrStale, Outdated)", what, err)
				}
			}
			for i := 0; i < 300; i++ {
				for _, id := range []string{"victim", "seed", "never-existed"} {
					e, ok, err := s.Lookup(ctx, id)
					if ok || e != nil {
						t.Fatalf("call %d: %s was SERVED from the outdated snapshot", i, id)
					}
					refused("Lookup("+id+")", err)
				}
				snap, err := s.Snapshot()
				refused("Snapshot", err)
				if snap == nil {
					t.Fatal("no last good snapshot with the error")
				}
			}
			if st := s.Stats(); st.Failures > 12 {
				t.Errorf("1,200 refused calls caused %d reads of the broken file", st.Failures)
			}

			repair()
			if e, ok, err := s.Lookup(ctx, "victim"); ok || err != nil || e != nil {
				t.Fatalf("first call after the repair: the purged id: ok=%v err=%v (want a plain miss)", ok, err)
			}
			if _, ok, err := s.Lookup(ctx, "seed"); !ok || err != nil {
				t.Fatalf("after the repair: seed: ok=%v err=%v", ok, err)
			}
			if snap, err := s.Snapshot(); err != nil || snap.Len() != 1 {
				t.Fatalf("after the repair: listing: %v", err)
			}
		})
	}
}
