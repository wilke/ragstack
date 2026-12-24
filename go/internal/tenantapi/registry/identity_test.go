package registry

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/tenantapi/sqliteread"
	"golang.org/x/sys/unix"
)

// The third review's findings as tests: a registry path that is or contains
// a symbolic link (sqliteread/gate.go, "What a database IS"; token.go,
// "Which files"), and the reviewer's stress runs of the descriptor gate.
// The unit tests of the gate's identity are in sqliteread/identity_test.go.

// churnScript is the reviewer's second process:
//
//	percommit:  a connection per commit; 'minimal' and 'full' get the same
//	            label in one transaction (the -wal and -shm are created and
//	            removed on every commit);
//	heldwriter: the same on one held connection;
//	ckpt:       a connection per PRAGMA wal_checkpoint(TRUNCATE).
//
// It runs for <seconds> or until SIGINT and prints "<mode> <done> <busy>".
const churnScript = `
import signal, sqlite3, sys, time
stopped = [False]
signal.signal(signal.SIGINT, lambda *a: stopped.__setitem__(0, True))
path, mode, secs = sys.argv[1], sys.argv[2], float(sys.argv[3])
end = time.monotonic() + secs
n = busy = 0
held = None
if mode == "heldwriter":
    held = sqlite3.connect(path, timeout=10, isolation_level=None)
while time.monotonic() < end and not stopped[0]:
    try:
        if mode in ("percommit", "heldwriter"):
            c = held or sqlite3.connect(path, timeout=10, isolation_level=None)
            c.execute("BEGIN IMMEDIATE")
            v = "v%d" % n
            c.execute("UPDATE collections SET label=? WHERE id='minimal'", (v,))
            c.execute("UPDATE collections SET label=? WHERE id='full'", (v,))
            c.execute("COMMIT")
            if c is not held:
                c.close()
        else:
            c = sqlite3.connect(path, timeout=10, isolation_level=None)
            r = c.execute("PRAGMA wal_checkpoint(TRUNCATE)").fetchone()
            if r[0]:
                busy += 1
            c.close()
        n += 1
    except sqlite3.OperationalError as e:
        busy += 1
print(mode, n, busy, flush=True)
`

func needPython(t *testing.T) string {
	t.Helper()
	py := pythonCmd()
	if py == "" {
		t.Skip("SKIPPED — NO PYTHON: the other process of this test is a Python sqlite3 client")
	}
	return py
}

func churn(t *testing.T, path, mode string, seconds float64) *exec.Cmd {
	t.Helper()
	return exec.Command(needPython(t), "-I", "-c", churnScript, path, mode, fmt.Sprint(seconds))
}

// labelFixture is walFixture with the labels of 'minimal' and 'full' set to
// label: two rows a writer keeps equal.
func labelFixture(t *testing.T, label string) string {
	t.Helper()
	path := walFixture(t)
	out, err := exec.Command(needPython(t), "-I", "-c", `
import sqlite3, sys
c = sqlite3.connect(sys.argv[1], isolation_level=None)
c.execute("UPDATE collections SET label=? WHERE id IN ('minimal','full')", (sys.argv[2],))
c.close()
`, path, label).CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return path
}

// runLockProbe is the second process of lockProbe (TestMain,
// REGISTRY_LOCK_PROBE): it prints, for each "start:len" range of path,
// "free" or "read:<pid>"/"write:<pid>" of a conflicting POSIX lock ANOTHER
// process holds there. F_GETLK asked from a different process is the
// kernel's own answer; /proc/locks, read while other processes take and drop
// locks, can miss a lock that is held. (Copied from sqliteread's gate_test.)
func runLockProbe(path, ranges string) int {
	fd, err := unix.Open(path, unix.O_RDONLY, 0)
	if err != nil {
		fmt.Println("error:", err)
		return 2
	}
	defer unix.Close(fd)
	var out []string
	for _, r := range strings.Split(ranges, ",") {
		a, b, _ := strings.Cut(r, ":")
		start, err1 := strconv.ParseInt(a, 10, 64)
		n, err2 := strconv.ParseInt(b, 10, 64)
		if err1 != nil || err2 != nil {
			fmt.Println("error: range", r)
			return 2
		}
		lk := unix.Flock_t{Type: unix.F_WRLCK, Whence: 0, Start: start, Len: n}
		if err := unix.FcntlFlock(uintptr(fd), unix.F_GETLK, &lk); err != nil {
			fmt.Println("error:", err)
			return 2
		}
		switch lk.Type {
		case unix.F_UNLCK:
			out = append(out, "free")
		case unix.F_RDLCK:
			out = append(out, fmt.Sprintf("read:%d", lk.Pid))
		default:
			out = append(out, fmt.Sprintf("write:%d", lk.Pid))
		}
	}
	fmt.Println(strings.Join(out, " "))
	return 0
}

// lockProbe asks a second process (this test binary) which of the ranges
// ("start:len") of path another process holds a lock on: one answer per
// range (see runLockProbe).
func lockProbe(t *testing.T, path string, ranges ...string) []string {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "REGISTRY_LOCK_PROBE="+path,
		"REGISTRY_LOCK_PROBE_RANGES="+strings.Join(ranges, ","))
	out, err := cmd.CombinedOutput()
	got := strings.Fields(string(out))
	if err != nil || len(got) != len(ranges) {
		t.Fatalf("lock probe: %v\n%s", err, out)
	}
	return got
}

// linkedRegistry is two registries v1 and v2 (labels "v1", "v2") and a path
// that reaches v1 through a symbolic link: to its directory (kind "dir") or
// to the file (kind "file"). flip re-points the link at v2, atomically.
func linkedRegistry(t *testing.T, kind string) (path, v1, v2 string, flip func()) {
	t.Helper()
	v1, v2 = labelFixture(t, "v1"), labelFixture(t, "v2")
	base := t.TempDir()
	var link, target1, target2 string
	if kind == "dir" {
		link, target1, target2 = filepath.Join(base, "current"), filepath.Dir(v1), filepath.Dir(v2)
		path = filepath.Join(link, filepath.Base(v1))
	} else {
		link, target1, target2 = filepath.Join(base, "registry.db"), v1, v2
		path = link
	}
	if err := os.Symlink(target1, link); err != nil {
		t.Fatal(err)
	}
	return path, v1, v2, func() {
		t.Helper()
		if err := os.Symlink(target2, link+".new"); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(link+".new", link); err != nil {
			t.Fatal(err)
		}
	}
}

const immediateDSN = "?mode=rw&_txlock=immediate&_pragma=busy_timeout(10000)"

// TestSwappedLinkKeepsTheWriteLock is the reviewer's sequence (finding 1; 20
// of 20 runs before the fix). The registry is reached through a directory
// link. The link is re-pointed while the process runs; a Go connection then
// holds BEGIN IMMEDIATE on the database the path reaches NOW; the token is
// sampled once (a descriptor of the new -shm is opened) and the Store is
// closed (the descriptor is given up). A Python writer must not get a write
// transaction inside Go's, and Go's commit must succeed.
//
// "no gate" proves the test: the same sequence with what a process without
// the gate does at that point, a plain open and close of the -shm (two runs,
// REGISTRY_SWAP_NOGATE_RUNS: each ends in a commit that SQLite retries for
// ten seconds before it gives up).
func TestSwappedLinkKeepsTheWriteLock(t *testing.T) {
	py := needPython(t)
	runs := envInt("REGISTRY_SWAP_RUNS", 40)
	for _, variant := range []string{"gate", "no gate"} {
		for _, kind := range []string{"dir", "file"} {
			t.Run(variant+"/"+kind+" link", func(t *testing.T) {
				intrusions, commitErrs, deferred := 0, 0, 0
				var unsafe atomic.Int64
				prev := sqliteread.ObserveRawCloses(func(ev sqliteread.RawClose) {
					if ev.Conns != 0 {
						unsafe.Add(1)
					}
				})
				defer sqliteread.ObserveRawCloses(prev)
				runs, dsn := runs, immediateDSN
				if variant == "no gate" {
					if kind == "file" {
						t.Skip("the dir link run proves the test")
					}
					runs, dsn = envInt("REGISTRY_SWAP_NOGATE_RUNS", 2), "?mode=rw&_txlock=immediate&_pragma=busy_timeout(300)"
				}
				for run := 0; run < runs; run++ {
					path, _, v2, flip := linkedRegistry(t, kind)
					s := openSQLiteStore(t, path)
					src := s.src.(*sqliteSource)
					s.Snapshot()
					flip()
					db, err := sqliteread.OpenDB(path, "file:"+path+dsn)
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
					if variant == "gate" {
						src.probe.token() // opens a descriptor of v2's -shm
						fam := src.probe.family()
						if st := fam.Stats(); st.Conns != 1 || st.Open == 0 || !fam.Same(sqliteread.FamilyOf(v2)) {
							t.Fatalf("run %d: the probe's descriptors and the writer are not in one family: %q %+v",
								run, fam.Key(), st)
						}
						s.Close() // gives it up: must wait for the writer
						if st := fam.Stats(); st.Retired == 0 {
							t.Fatalf("run %d: nothing waits behind the writer: %+v", run, st)
						} else {
							deferred += st.Retired
						}
					} else {
						fd, err := unix.Open(v2+"-shm", unix.O_RDONLY|unix.O_CLOEXEC, 0)
						if err != nil {
							t.Fatal(err)
						}
						unix.Close(fd) // drops every lock of this process on the -shm
					}
					res := pyIntruder(t, py, v2)
					cerr := tx.Commit()
					if res == "acquired" {
						intrusions++
					}
					if cerr != nil {
						commitErrs++
					}
					db.Close()
					s.Close()
					if st := sqliteread.FamilyOf(v2).Stats(); st.Open != 0 || st.Conns != 0 {
						t.Fatalf("run %d: after everything closed: %+v", run, st)
					}
				}
				t.Logf("%s, %s link swapped: %d runs, %d intrusions by Python inside Go's write transaction, "+
					"%d failed Go commits, %d closes deferred behind the writer, %d closes with a connection open",
					variant, kind, runs, intrusions, commitErrs, deferred, unsafe.Load())
				if variant == "no gate" {
					if intrusions == 0 {
						t.Error("closing a descriptor of the -shm did not let the other process in: " +
							"this test would not see a broken gate")
					}
					return
				}
				if intrusions != 0 || commitErrs != 0 || unsafe.Load() != 0 {
					t.Errorf("the writer's lock was dropped: %d intrusions, %d failed commits, %d unsafe closes",
						intrusions, commitErrs, unsafe.Load())
				}
			})
		}
	}
}

// pyCommitter is a Python process with one held connection (so the -wal and
// -shm stay) that commits a label for 'minimal' per line of input.
func pyCommitter(t *testing.T, path string) (commit func(label string)) {
	t.Helper()
	cmd := exec.Command(needPython(t), "-I", "-u", "-c", `
import sqlite3, sys
c = sqlite3.connect(sys.argv[1], isolation_level=None)
h = sqlite3.connect(sys.argv[1], isolation_level=None)
h.execute("SELECT 1 FROM collections").fetchall()
print("ok", flush=True)
for line in sys.stdin:
    c.execute("UPDATE collections SET label=? WHERE id='minimal'", (line.strip(),))
    print("ok", flush=True)
`, path)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { in.Close(); cmd.Wait() })
	buf := make([]byte, 3)
	ack := func() {
		t.Helper()
		if _, err := io.ReadFull(out, buf); err != nil || string(buf) != "ok\n" {
			t.Fatalf("python committer: %q %v", buf, err)
		}
	}
	ack()
	return func(label string) {
		t.Helper()
		fmt.Fprintln(in, label)
		ack()
	}
}

// TestSymlinkedRegistrySeesEveryCommit is finding 2 (50 of 50 commits missed
// until the periodic reload). The registry path is a symbolic link to the
// database file, or passes through a symbolic link to its directory. SQLite
// keeps the -wal and -shm beside the link's TARGET; the token must sample
// them there. Every commit is seen by the next call. Then the link is
// re-pointed at another database: the next call serves THAT database.
func TestSymlinkedRegistrySeesEveryCommit(t *testing.T) {
	commits := envInt("REGISTRY_SYMLINK_COMMITS", 300)
	for _, kind := range []string{"file", "dir"} {
		t.Run(kind+" link", func(t *testing.T) {
			path, v1, v2, flip := linkedRegistry(t, kind)
			s := openSQLiteStore(t, path)
			commit := pyCommitter(t, path)
			waitQuiet(t, s)
			label := func() string {
				t.Helper()
				e, ok, err := s.Lookup(context.Background(), "minimal")
				if err != nil || !ok {
					t.Fatalf("lookup: ok=%v err=%v", ok, err)
				}
				return e.Label
			}
			missed := 0
			for i := 0; i < commits; i++ {
				want := fmt.Sprintf("L%04d", i)
				commit(want)
				if i%25 == 0 {
					time.Sleep(settleMargin + 50*time.Millisecond) // commits against a settled token too
					commit(want)
				}
				if got := label(); got != want {
					if missed++; missed <= 3 {
						t.Logf("commit %d: the next call returned %q", i, got)
					}
				}
			}
			if _, err := os.Stat(v1 + "-wal"); err != nil {
				t.Fatalf("setup: no -wal beside the target: %v", err)
			}
			if kind == "file" {
				if _, err := os.Lstat(path + "-wal"); err == nil {
					t.Fatal("setup: SQLite put a -wal beside the link")
				}
			}
			waitQuiet(t, s)
			before := s.Stats()
			for i := 0; i < 10000; i++ {
				s.Lookup(context.Background(), "minimal")
			}
			steady := s.Stats().Loads - before.Loads
			t.Logf("%s link: %d commits, %d missed by the next call; then %d refreshes in 10,000 calls; %+v",
				kind, commits, missed, steady, s.Stats())
			if missed != 0 {
				t.Errorf("%d of %d commits missed", missed, commits)
			}
			if steady != 0 {
				t.Errorf("%d refreshes in 10,000 calls on an unchanged registry", steady)
			}

			// The link is re-pointed: the very next call is the other database.
			flip()
			if got := label(); got != "v2" {
				t.Fatalf("after the link was re-pointed the next call returned %q, want the new database's \"v2\"", got)
			}
			if fam := s.src.(*sqliteSource).probe.family(); !fam.Same(sqliteread.FamilyOf(v2)) {
				t.Fatalf("family after the swap: %q", fam.Key())
			}
			// ... and its commits are seen, by the same Store.
			commit2 := pyCommitter(t, v2)
			for i := 0; i < 20; i++ {
				want := fmt.Sprintf("N%04d", i)
				commit2(want)
				if got := label(); got != want {
					t.Fatalf("commit %d on the new target: the next call returned %q", i, got)
				}
			}
			// A link that reaches nothing: unavailable (503), never the old content.
			link := path
			if kind == "dir" {
				link = filepath.Dir(path)
			}
			if err := os.Symlink(filepath.Join(t.TempDir(), "nowhere"), link+".new"); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(link+".new", link); err != nil {
				t.Fatal(err)
			}
			if e, ok, err := s.Lookup(context.Background(), "minimal"); err == nil {
				t.Fatalf("a dangling link served ok=%v %+v", ok, e)
			} else {
				t.Logf("dangling link: %v", err)
			}
		})
	}
}

// TestRenamedDirectoryIsFollowed: the directory of the registry is renamed
// while the process runs and its old name becomes a symbolic link to the new
// one (the kept resolution of the path is then a name that crosses a link).
// Commits are still seen by the next call, the check settles again, and
// then the link is re-pointed at another directory.
func TestRenamedDirectoryIsFollowed(t *testing.T) {
	v1, v2 := labelFixture(t, "v1"), labelFixture(t, "v2")
	s := openSQLiteStore(t, v1)
	commit := pyCommitter(t, v1)
	waitQuiet(t, s)
	label := func() string {
		t.Helper()
		e, ok, err := s.Lookup(context.Background(), "minimal")
		if err != nil || !ok {
			t.Fatalf("lookup: ok=%v err=%v", ok, err)
		}
		return e.Label
	}
	dir := filepath.Dir(v1)
	if err := os.Rename(dir, dir+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir+".moved", dir); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ {
		want := fmt.Sprintf("M%04d", i)
		commit(want) // the committer's connection is on the same files
		if got := label(); got != want {
			t.Fatalf("commit %d after the rename: the next call returned %q", i, got)
		}
	}
	waitQuiet(t, s)
	before := s.Stats()
	for i := 0; i < 1000; i++ {
		label()
	}
	if st := s.Stats(); st.Loads != before.Loads || st.GateOpen > 2 || st.GateFull {
		t.Fatalf("after the rename the check does not settle: %d refreshes in 1,000 calls; %+v", st.Loads-before.Loads, st)
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(v2), dir); err != nil {
		t.Fatal(err)
	}
	if got := label(); got != "v2" {
		t.Fatalf("after the link was pointed at another directory the next call returned %q, want \"v2\"", got)
	}
}

// TestLocksSurviveConnectionChurn is the reviewer's lock reproduction: 64
// samplers run without a break; a Python writer with a connection per commit
// creates and removes the -wal and -shm (every sample sees new inodes); then
// a Go connection holds BEGIN IMMEDIATE while the samplers go on. A second
// process asking the kernel (F_GETLK) must find this process's write lock on
// the -shm before and after, a Python writer must stay out, and the commit
// must succeed.
func TestLocksSurviveConnectionChurn(t *testing.T) {
	py := needPython(t)
	runs := envInt("REGISTRY_CHURN_RUNS", 10)
	for _, variant := range []string{"tokens", "snapshots"} {
		t.Run(variant, func(t *testing.T) {
			intrusions, commitErrs, lockLoss := 0, 0, 0
			me := strconv.Itoa(os.Getpid())
			var unsafe atomic.Int64
			var deferred uint64
			prev := sqliteread.ObserveRawCloses(func(ev sqliteread.RawClose) {
				if ev.Conns != 0 {
					unsafe.Add(1)
				}
			})
			defer sqliteread.ObserveRawCloses(prev)
			for run := 0; run < runs; run++ {
				path := labelFixture(t, "v0")
				s := openSQLiteStore(t, path)
				src := s.src.(*sqliteSource)
				stop := make(chan struct{})
				var wg sync.WaitGroup
				for g := 0; g < 64; g++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						for {
							select {
							case <-stop:
								return
							default:
							}
							if variant == "tokens" {
								src.probe.token()
							} else {
								s.Snapshot()
							}
						}
					}()
				}
				if out, err := churn(t, path, "percommit", 0.3).CombinedOutput(); err != nil {
					t.Fatalf("%v\n%s", err, out)
				}
				d0 := src.probe.family().Stats().Deferred
				db, err := sqliteread.OpenDB(path, "file:"+path+immediateDSN)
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
				// The -shm's WAL_WRITE byte (120) and DMS byte (128): this
				// connection holds them (write, read) for as long as it is
				// open; any close of a descriptor of the -shm by this process
				// would drop both. The samplers never take byte 120.
				locks := func() []string { return lockProbe(t, path+"-shm", "120:1", "128:1") }
				want := []string{"write:" + me, "read:" + me}
				l0 := locks()
				time.Sleep(150 * time.Millisecond) // the samplers go on
				res := pyIntruder(t, py, path)
				time.Sleep(50 * time.Millisecond)
				res2 := pyIntruder(t, py, path)
				l1 := locks()
				if !reflect.DeepEqual(l0, want) || !reflect.DeepEqual(l1, want) {
					lockLoss++
					t.Logf("run %d: -shm bytes 120, 128: %v before, %v after; want %v", run, l0, l1, want)
				}
				cerr := tx.Commit()
				deferred += src.probe.family().Stats().Deferred - d0
				if res == "acquired" || res2 == "acquired" {
					intrusions++
				}
				if cerr != nil {
					commitErrs++
				}
				close(stop)
				wg.Wait()
				db.Close()
				s.Close()
			}
			t.Logf("%s: %d runs, %d intrusions, %d failed Go commits, %d lock losses (F_GETLK), "+
				"%d closes deferred, %d closes with a connection open",
				variant, runs, intrusions, commitErrs, lockLoss, deferred, unsafe.Load())
			if intrusions+commitErrs+lockLoss != 0 || unsafe.Load() != 0 {
				t.Error("a lock of this process was dropped")
			}
		})
	}
}

// TestLongReadsSurviveTruncateCheckpoints: long read transactions of this
// process against a Python writer (a connection per commit), a Python loop
// of TRUNCATE checkpoints, and 16 samplers. A reader whose read mark on the
// -shm were dropped would have the -wal reset under it: it would see the two
// rows of one transaction differ, or its snapshot move.
func TestLongReadsSurviveTruncateCheckpoints(t *testing.T) {
	txs, per := envInt("REGISTRY_READ_TXS", 25), envInt("REGISTRY_READS_PER_TX", 1000)
	path := labelFixture(t, "v0")
	s := openSQLiteStore(t, path)
	src := s.src.(*sqliteSource)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if g%2 == 0 {
					src.probe.token()
				} else {
					s.Snapshot()
				}
			}
		}(g)
	}
	var procs []*exec.Cmd
	var outs []io.Reader
	for _, mode := range []string{"percommit", "ckpt"} {
		c := churn(t, path, mode, 3600)
		out, _ := c.StdoutPipe()
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		procs, outs = append(procs, c), append(outs, out)
	}
	stopped := false
	stopProcs := func() (report []string) {
		if stopped {
			return nil
		}
		stopped = true
		for i, c := range procs {
			c.Process.Signal(os.Interrupt) // the processes this test started
			b, _ := io.ReadAll(outs[i])
			c.Wait()
			report = append(report, strings.TrimSpace(string(b)))
		}
		return report
	}
	defer stopProcs()
	time.Sleep(200 * time.Millisecond)
	ctx := context.Background()
	reads, violations, moved, errs := 0, 0, 0, 0
	seen := map[string]bool{}
	for i := 0; i < txs; i++ {
		db, err := sqliteread.OpenDB(path, sqliteread.DSN(path))
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		first := ""
		for j := 0; j < per; j++ {
			var a, b string
			err := tx.QueryRow("SELECT (SELECT label FROM collections WHERE id='minimal'), "+
				"(SELECT label FROM collections WHERE id='full')").Scan(&a, &b)
			reads++
			if err != nil {
				if errs++; errs <= 3 {
					t.Logf("read error: %v", err)
				}
				continue
			}
			if a != b {
				violations++
			}
			if first == "" {
				first = a
			} else if a != first {
				moved++
			}
		}
		seen[first] = true
		tx.Rollback()
		conn.Close()
		db.Close()
	}
	report := stopProcs()
	close(stop)
	wg.Wait()
	t.Logf("%d reads in %d transactions: %d violations (rows of one commit differ), %d snapshots moved "+
		"inside a transaction, %d errors; %d distinct snapshots; python: %q; gate %+v",
		reads, txs, violations, moved, errs, len(seen), report, src.probe.family().Stats())
	if violations+moved+errs != 0 {
		t.Error("a read transaction lost its snapshot")
	}
	if len(seen) < 3 && txs >= 10 {
		t.Errorf("only %d distinct snapshots: the writer did not write", len(seen))
	}
}

// TestRestoreByRenameIsSeen: the database is replaced by rename again and
// again (with its -wal and -shm removed, or replaced together); the next
// call serves the restored content every time.
func TestRestoreByRenameIsSeen(t *testing.T) {
	restores := envInt("REGISTRY_RESTORES", 300)
	for _, mode := range []string{"sidecars absent", "sidecars present"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "registry.db")
			variants := map[string][]byte{}
			src := labelFixture(t, "v0")
			for _, v := range []string{"A", "B"} {
				out, err := exec.Command(needPython(t), "-I", "-c", `
import shutil, sqlite3, sys
src, label, dst, mode = sys.argv[1:5]
c = sqlite3.connect(src, isolation_level=None)
c.execute("UPDATE collections SET label=? WHERE id='minimal'", (label,))
if mode == "sidecars present":
    c.execute("PRAGMA wal_autocheckpoint=0")
    c.execute("UPDATE collections SET label=? WHERE id='minimal'", (label + "w",))
    for s in ("", "-wal", "-shm"):
        shutil.copyfile(src + s, dst + s)
else:
    c.execute("PRAGMA wal_checkpoint(TRUNCATE)")
    c.close()
    shutil.copyfile(src, dst)
`, src, v, filepath.Join(dir, "variant"+v), mode).CombinedOutput()
				if err != nil {
					t.Fatalf("%v\n%s", err, out)
				}
				for _, sfx := range []string{"", "-wal", "-shm"} {
					if b, err := os.ReadFile(filepath.Join(dir, "variant"+v+sfx)); err == nil {
						variants[v+sfx] = b
					}
				}
			}
			put := func(v string) {
				t.Helper()
				for _, sfx := range []string{"-wal", "-shm", ""} {
					b, ok := variants[v+sfx]
					if !ok {
						os.Remove(path + sfx)
						continue
					}
					if err := os.WriteFile(path+sfx+".new", b, 0o644); err != nil {
						t.Fatal(err)
					}
					if err := os.Rename(path+sfx+".new", path+sfx); err != nil {
						t.Fatal(err)
					}
				}
			}
			put("A")
			s := openSQLiteStore(t, path)
			missed := 0
			for i := 0; i < restores; i++ {
				v := "A"
				if i%2 == 1 {
					v = "B"
				}
				put(v)
				want := v
				if mode == "sidecars present" {
					want = v + "w"
				}
				e, ok, err := s.Lookup(context.Background(), "minimal")
				if err != nil || !ok || e.Label != want {
					if missed++; missed <= 3 {
						t.Logf("restore %d: want %q, got ok=%v err=%v %+v", i, want, ok, err, e)
					}
				}
			}
			st := s.Stats()
			t.Logf("%s: %d restores by rename, %d missed by the next call; %+v", mode, restores, missed, st)
			if missed != 0 {
				t.Errorf("%d of %d restores missed", missed, restores)
			}
			if st.GateOpen > 2 || st.GateRetired != 0 {
				t.Errorf("descriptors of replaced files left open: %+v", st)
			}
		})
	}
}

// TestFullRetireListIsReportedAndLogged is finding 3: the fallback state of
// the descriptor bound is in the store's Stats, and it is logged once when
// it is entered and once when it is left, with counts.
func TestFullRetireListIsReportedAndLogged(t *testing.T) {
	path := labelFixture(t, "v0")
	var logged bytes.Buffer
	var logMu sync.Mutex
	log := slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
		logMu.Lock()
		defer logMu.Unlock()
		return logged.Write(p)
	}), nil))
	s, err := Open(context.Background(), Config{Backend: "sqlite", SQLitePath: path, Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if st := s.Stats(); st.GateFull || st.GateFullSamples != 0 || st.GateRetired != 0 {
		t.Fatalf("at start: %+v", st)
	}
	// A connection of this process, open without a break...
	db, err := sqliteread.OpenDB(path, sqliteread.DSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxIdleConns(0) // a connection given back is closed
	held, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { held.Close() }()
	var n int
	if err := held.QueryRowContext(context.Background(), "SELECT count(*) FROM collections").Scan(&n); err != nil {
		t.Fatal(err)
	}
	// ... while a file the token samples is replaced again and again. (The
	// -wal: this process has no lock on it, so the test may replace it.)
	wal := append([]byte("not a wal header, 32 bytes long.."), make([]byte, 64)...)
	episodes := 0
	for round := 0; round < 3; round++ {
		for i := 0; i < sqliteread.MaxRetired+8; i++ {
			if err := os.WriteFile(path+"-wal.new", wal, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(path+"-wal.new", path+"-wal"); err != nil {
				t.Fatal(err)
			}
			s.src.(*sqliteSource).probe.token()
		}
		st := s.Stats()
		if !st.GateFull || st.GateFullSamples == 0 || st.GateRetired != sqliteread.MaxRetired || st.GateConns != 1 {
			t.Fatalf("round %d: the full state is not in the stats: %+v", round, st)
		}
		episodes++
		// The connection goes: the gate drains, the next sample is normal.
		held.Close()
		s.src.(*sqliteSource).probe.token()
		if st := s.Stats(); st.GateFull || st.GateRetired != 0 || st.GateDeferred == 0 {
			t.Fatalf("round %d: after the drain: %+v", round, st)
		}
		if held, err = db.Conn(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	held.Close()
	os.Remove(path + "-wal")
	logMu.Lock()
	out := logged.String()
	logMu.Unlock()
	entered := strings.Count(out, "change check degraded")
	left := strings.Count(out, "change check back to normal")
	t.Logf("%d episodes of the full state: %d 'degraded' and %d 'back to normal' lines; %+v",
		episodes, entered, left, s.Stats())
	if entered != 1 || left != 1 {
		t.Errorf("%d episodes inside a minute: %d 'degraded' and %d 'back to normal' lines, want 1 and 1\n%s",
			episodes, entered, left, out)
	}
	for _, want := range []string{"level=WARN", "waiting=16", "bound=16", "connections=1"} {
		if !strings.Contains(out, want) {
			t.Errorf("the log lacks %q:\n%s", want, out)
		}
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// TestUnchangedCheckCost reports what one check of an unchanged registry
// costs (the per-sample resolution of the path included), plain and through
// a symbolic link. With REGISTRY_COST_MARK=<prefix> it creates
// <prefix>.start and <prefix>.end around 10,000 calls, for counting system
// calls with strace from outside.
func TestUnchangedCheckCost(t *testing.T) {
	for _, kind := range []string{"plain", "dir link", "file link"} {
		t.Run(kind, func(t *testing.T) {
			var path string
			switch kind {
			case "plain":
				path = labelFixture(t, "v0")
			case "dir link":
				path, _, _, _ = linkedRegistry(t, "dir")
			default:
				path, _, _, _ = linkedRegistry(t, "file")
			}
			s := openSQLiteStore(t, path)
			pyCommitter(t, path) // a held connection: -wal and -shm exist, as under the Python API
			waitQuiet(t, s)
			before := s.Stats()
			const calls = 10000
			mark := os.Getenv("REGISTRY_COST_MARK")
			if mark != "" && kind == "plain" {
				os.WriteFile(mark+".start", nil, 0o644)
			}
			start := time.Now()
			for i := 0; i < calls; i++ {
				s.Lookup(context.Background(), "minimal")
			}
			took := time.Since(start)
			if mark != "" && kind == "plain" {
				os.WriteFile(mark+".end", nil, 0o644)
			}
			after := s.Stats()
			depth := strings.Count(path, "/")
			t.Logf("%s (%d path components): %d calls, %d refreshes, %d answered by the token alone, %.1f µs per call",
				kind, depth, calls, after.Loads-before.Loads, after.Unchanged-before.Unchanged,
				float64(took.Microseconds())/calls)
			if after.Loads != before.Loads {
				t.Errorf("%d refreshes in %d calls on an unchanged registry", after.Loads-before.Loads, calls)
			}
		})
	}
}
