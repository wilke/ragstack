package registry

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ragstack/ragstack/internal/tenantapi/sqliteread"
)

// The descriptor rule (token.go "What is closed"; sqliteread/gate.go): the
// second review's finding F1 as tests. The process-wide stress run, with the
// real lifecycle writer, is in tenantapi/lifecycle (descriptor_test.go).

// walFixture is a WAL-mode registry with one row ('minimal') and neither a
// -wal nor a -shm: the state a connection-per-operation writer leaves.
func walFixture(t *testing.T) string {
	t.Helper()
	tmp := copyFixture(t, committedFixtures, "sqlite_current.db")
	path := filepath.Join(tmp, "sqlite_current.db")
	db, err := sqliteread.OpenDB(path, "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil { // the last close removes -wal and -shm
		t.Fatal(err)
	}
	for _, sfx := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(path + sfx); err == nil {
			t.Fatalf("setup: %s left behind", sfx)
		}
	}
	return path
}

// pyIntruder tries to run a whole write transaction from a second process:
// "acquired" if it could, "locked: ..." if SQLite kept it out.
func pyIntruder(t *testing.T, py, path string) string {
	t.Helper()
	out, err := exec.Command(py, "-I", "-c", `
import sqlite3, sys
c = sqlite3.connect(sys.argv[1], timeout=0.2, isolation_level=None)
try:
    c.execute("BEGIN IMMEDIATE")
    c.execute("UPDATE collections SET label='py' WHERE id='minimal'")
    c.execute("COMMIT")
    print("acquired")
except sqlite3.OperationalError as e:
    print("locked:", e)
`, path).CombinedOutput()
	if err != nil {
		t.Fatalf("python writer: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// TestSamplersNeverDropAnInProcessWriteLock is the reviewer's reproduction
// (F1; 9 of 12 runs before the fix, 30 of 40 with Snapshot traffic). A Go
// writer in this process holds BEGIN IMMEDIATE on a registry whose -shm its
// own open has just created. 64 goroutines sample the token at once (each
// sees a new -shm inode); the probe then gives up its descriptors of the
// LIVE -wal and -shm, as a Store.Close does; the registry is refreshed. A
// Python writer must not get a write transaction inside Go's, and Go's
// commit must succeed. 40 runs per variant.
func TestSamplersNeverDropAnInProcessWriteLock(t *testing.T) {
	py := pythonCmd()
	if py == "" {
		t.Skip("SKIPPED — NO PYTHON: the write lock is probed from a second process")
	}
	runs := envInt("REGISTRY_LOCK_RUNS", 40)
	for _, variant := range []string{"tokens", "snapshots"} {
		t.Run(variant, func(t *testing.T) {
			intrusions, commitErrs, deferred, unsafe := 0, 0, uint64(0), 0
			var obsMu sync.Mutex
			prev := sqliteread.ObserveRawCloses(func(ev sqliteread.RawClose) {
				if ev.Conns != 0 {
					obsMu.Lock()
					unsafe++
					obsMu.Unlock()
				}
			})
			defer sqliteread.ObserveRawCloses(prev)
			for run := 0; run < runs; run++ {
				path := walFixture(t)
				s := openSQLiteStore(t, path)
				src := s.src.(*sqliteSource)
				os.Remove(path + "-shm") // the reader's own; nobody has it open
				os.Remove(path + "-wal")
				src.probe.token() // sampled with no -shm: nothing is kept

				db, err := sqliteread.OpenDB(path, "file:"+path+"?mode=rw&_txlock=immediate&_pragma=busy_timeout(10000)")
				if err != nil {
					t.Fatal(err)
				}
				db.SetMaxOpenConns(1)
				tx, err := db.Begin()
				if err != nil {
					t.Fatal(err)
				}
				if _, err := tx.Exec("UPDATE collections SET label='go' WHERE id='minimal'"); err != nil {
					t.Fatal(err)
				}
				var wg sync.WaitGroup
				start := make(chan struct{})
				for g := 0; g < 64; g++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						if variant == "tokens" {
							src.probe.token()
						} else {
							s.Snapshot()
						}
					}()
				}
				close(start)
				wg.Wait()
				if st := src.probe.family().Stats(); st.Open > 2 {
					t.Fatalf("run %d: %d raw descriptors after one burst, want at most the two kept ones "+
						"(a second descriptor of an inode already held)", run, st.Open)
				}
				before := src.probe.family().Stats().Deferred
				src.probe.close() // descriptors of the live -wal/-shm: must wait for the writer
				deferred += src.probe.family().Stats().Deferred - before
				_ = s.Refresh(context.Background())
				src.probe.token()

				res := pyIntruder(t, py, path)
				cerr := tx.Commit()
				if res == "acquired" {
					intrusions++
				}
				if cerr != nil {
					commitErrs++
				}
				if (res == "acquired" || cerr != nil) && intrusions+commitErrs <= 3 {
					t.Logf("run %d: python writer: %s; go commit: %v", run, res, cerr)
				}
				db.Close()
				s.Close()
				if st := src.probe.family().Stats(); st.Open != 0 || st.Conns != 0 {
					t.Fatalf("run %d: after everything closed: %+v", run, st)
				}
			}
			t.Logf("%s: %d runs, %d intrusions, %d failed Go commits; %d closes deferred behind the writer, %d closes with a connection open",
				variant, runs, intrusions, commitErrs, deferred, unsafe)
			if intrusions != 0 || commitErrs != 0 || unsafe != 0 {
				t.Errorf("the in-process writer's lock was dropped: %d intrusions, %d failed commits, %d unsafe closes",
					intrusions, commitErrs, unsafe)
			}
			if deferred == 0 {
				t.Error("no close was ever deferred: the test did not exercise the gate")
			}
		})
	}
}

// TestRetireListIsBounded: with a connection open without a break and the
// -shm replaced again and again, the probe must neither close a descriptor
// nor collect them without bound. At sqliteread.MaxRetired waiting
// descriptors it opens no more and reports IN FLUX ('f': the registry is
// read on every call); when the connection closes, the gate drains and the
// token settles again.
func TestRetireListIsBounded(t *testing.T) {
	w := newWALState(t)
	w.header(walIndexHdr(1, 0, 1), walIndexHdr(1, 0, 1))
	p := newWALProbe(w.path, nil)
	defer p.close()
	pastMargin()
	if tok, settled := mustToken(t, p); !settled {
		t.Fatalf("setup: not settled: %q", tok)
	}
	closes := 0
	prev := sqliteread.ObserveRawCloses(func(ev sqliteread.RawClose) {
		if ev.Family.Same(p.family()) {
			closes++
		}
	})
	defer sqliteread.ObserveRawCloses(prev)

	// A connection of this process on the database (opened and never used:
	// the file here is not a real database; the gate counts a connection
	// from the driver's open of it).
	db, err := sqliteread.OpenDB(w.path, sqliteDSN(w.path))
	if err != nil {
		t.Fatal(err)
	}
	held, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	replace := func() {
		b, _ := os.ReadFile(w.path + "-shm.src")
		if b == nil {
			b = append(walIndexHdr(1, 0, 1), walIndexHdr(1, 0, 1)...)
			os.WriteFile(w.path+"-shm.src", b, 0o644)
		}
		if err := os.WriteFile(w.path+"-shm.new", b, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(w.path+"-shm.new", w.path+"-shm"); err != nil {
			t.Fatal(err)
		}
	}
	const bound = sqliteread.MaxRetired + 2
	full, maxOpen := 0, 0
	for i := 0; i < 200; i++ {
		replace()
		tok, settled := mustToken(t, p)
		st := p.family().Stats()
		if st.Open > maxOpen {
			maxOpen = st.Open
		}
		if st.Open > bound {
			t.Fatalf("replacement %d: %d descriptors open, bound %d", i, st.Open, bound)
		}
		if strings.Contains(tok, "~f") {
			full++
			if settled {
				t.Fatal("a token of the full state is settled")
			}
		} else if full > 0 {
			t.Fatalf("replacement %d: the list is full (%+v) but the token is %q", i, st, tok)
		}
	}
	if closes != 0 {
		t.Fatalf("%d descriptors closed while a connection was open", closes)
	}
	if full == 0 {
		t.Fatal("the bound was never reached")
	}
	t.Logf("200 replacements under an open connection: at most %d descriptors open (bound %d), %d samples in the fallback state, 0 closes",
		maxOpen, bound, full)

	held.Close()
	db.Close() // the last connection: the gate drains
	if st := p.family().Stats(); st.Retired != 0 || st.Open > 2 {
		t.Fatalf("after the connection closed: %+v", st)
	}
	if tok, _ := mustToken(t, p); strings.Contains(tok, "~") {
		t.Fatalf("after the drain the token is still in flux: %q", tok)
	}
	pastMargin()
	if tok, settled := mustToken(t, p); !settled {
		t.Fatalf("after the drain the token does not settle: %q", tok)
	}
}

// TestRealWalIndexHeadersPassTheChecksum: the checksum the token demands
// (F3) is the one SQLite writes: after commits, a checkpoint and a recovery
// by this driver the header is accepted. (Headers written by the Python
// API's SQLite are covered by TestSteadyStateReadsNothing: a refused header
// would never settle.)
func TestRealWalIndexHeadersPassTheChecksum(t *testing.T) {
	path := walFixture(t)
	fam := sqliteread.FamilyOf(path)
	db, err := sqliteread.OpenDB(path, "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	var r *sqliteread.Raw
	defer func() { sqliteread.Retire(r) }()
	check := func(when string) {
		t.Helper()
		if r == nil {
			// Never os.ReadFile: its close would drop the connection's locks.
			if r, err = fam.OpenRaw(path + "-shm"); err != nil {
				t.Fatal(err)
			}
		}
		var buf [shmHdrSize]byte
		if n, err := r.ReadAt(buf[:], 0); n != shmHdrSize {
			t.Fatalf("%s: %d bytes, %v", when, n, err)
		}
		if string(buf[:shmHdrCopy]) != string(buf[shmHdrCopy:]) || buf[shmIsInit] != 1 {
			t.Fatalf("%s: header not at rest", when)
		}
		if !shmChecksumOK(buf[:shmHdrCopy]) {
			s1, s2 := shmChecksum(buf[:shmHdrCopy])
			t.Fatalf("%s: checksum %08x %08x does not match the stored %x", when, s1, s2, buf[shmCksumOff:shmHdrCopy])
		}
	}
	var n int
	if err := db.QueryRow("SELECT count(*) FROM collections").Scan(&n); err != nil {
		t.Fatal(err)
	}
	check("after the first read (recovery of an empty -wal)")
	for i := 0; i < 20; i++ {
		if _, err := db.Exec("UPDATE collections SET label = ? WHERE id = 'minimal'", fmt.Sprint(i)); err != nil {
			t.Fatal(err)
		}
		check(fmt.Sprintf("after commit %d", i))
	}
	if _, err := db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
	check("after a TRUNCATE checkpoint")
	_ = sql.ErrNoRows
}
