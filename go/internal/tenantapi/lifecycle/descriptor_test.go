package lifecycle

import (
	"bufio"
	"context"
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

	"github.com/ragstack/ragstack/internal/tenantapi/registry"
	"github.com/ragstack/ragstack/internal/tenantapi/sqliteread"
)

// The descriptor rule (sqliteread/gate.go), proven with the REAL touch
// writer of this package in the same process as the registry reader and its
// change-token sampler (second review, findings F1 and F2).

func walRegistry(t *testing.T) string {
	t.Helper()
	path := copyFixtureDB(t)
	rwExec(t, path, "PRAGMA journal_mode=WAL")
	return path
}

func openRegistry(t *testing.T, path string) *registry.Store {
	t.Helper()
	s, err := registry.Open(context.Background(), registry.Config{Backend: "sqlite", SQLitePath: path, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// familyFDs lists the descriptors of this process that are of a file of the
// registry's family (the database, -wal, -shm, -journal), unlinked ones
// included, from /proc/self/fd.
func familyFDs(path string) []int {
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return nil
	}
	var out []int
	for _, e := range ents {
		target, err := os.Readlink("/proc/self/fd/" + e.Name())
		if err != nil {
			continue
		}
		target = strings.TrimSuffix(target, " (deleted)")
		switch target {
		case path, path + "-wal", path + "-shm", path + "-journal":
			fd, _ := strconv.Atoi(e.Name())
			out = append(out, fd)
		}
	}
	return out
}

// TestTouchWriterHoldsTheDescriptorGate is the reviewer's reproduction with
// the lifecycle writer itself. Inside its open BEGIN IMMEDIATE transaction
// (before COMMIT) 64 goroutines take registry snapshots at once, a second
// registry reader is opened, used and closed (its descriptors of the live
// -wal and -shm are given up), and the registry is refreshed. A Python
// writer must not get a write transaction inside Go's, and the flush must
// commit. 40 runs, 0 intrusions.
func TestTouchWriterHoldsTheDescriptorGate(t *testing.T) {
	py := pythonCmd()
	if py == "" {
		t.Skip("SKIPPED — NO PYTHON: the write lock is probed from a second process")
	}
	runs := 40
	if v, err := strconv.Atoi(os.Getenv("LIFECYCLE_LOCK_RUNS")); err == nil && v > 0 {
		runs = v
	}
	var unsafe, closes atomic.Int64
	prev := sqliteread.ObserveRawCloses(func(ev sqliteread.RawClose) {
		closes.Add(1)
		if ev.Conns != 0 {
			unsafe.Add(1)
		}
	})
	defer sqliteread.ObserveRawCloses(prev)
	intrusions, failed, deferred := 0, 0, uint64(0)
	for run := 0; run < runs; run++ {
		path := walRegistry(t)
		fam := sqliteread.FamilyOf(path)
		s := openRegistry(t, path)
		os.Remove(path + "-shm") // the reader's own; nobody has them open now
		os.Remove(path + "-wal")
		s.Snapshot() // sampled with no -shm: the sampler keeps nothing

		w := newWriter(t, path)
		res := ""
		w.beforeCommit = func() {
			var wg sync.WaitGroup
			start := make(chan struct{})
			for g := 0; g < 64; g++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					s.Snapshot()
				}()
			}
			close(start)
			wg.Wait()
			before := fam.Stats().Deferred
			s2 := openRegistry(t, path)
			s2.Snapshot()
			s2.Close() // gives up descriptors of the LIVE -wal and -shm
			deferred += fam.Stats().Deferred - before
			_ = s.Refresh(context.Background())
			s.Snapshot()
			out, err := exec.Command(py, "-I", "-c", `
import sqlite3, sys
c = sqlite3.connect(sys.argv[1], timeout=0.2, isolation_level=None)
try:
    c.execute("BEGIN IMMEDIATE")
    c.execute("UPDATE collections SET label='py' WHERE id='active'")
    c.execute("COMMIT")
    print("acquired")
except sqlite3.OperationalError as e:
    print("locked:", e)
`, path).CombinedOutput()
			res = strings.TrimSpace(string(out))
			if err != nil {
				res = "error: " + res
			}
		}
		n, err := w.WriteTouches(context.Background(), touches(time.Now().UTC(), "active"))
		if strings.HasPrefix(res, "error") || res == "" {
			t.Fatalf("run %d: python writer: %q", run, res)
		}
		if res == "acquired" {
			intrusions++
		}
		if err != nil || n != 1 {
			failed++
		}
		if (res == "acquired" || err != nil) && intrusions+failed <= 3 {
			t.Logf("run %d: python writer: %s; go flush: rows=%d err=%v", run, res, n, err)
		}
		s.Close()
		if st := fam.Stats(); st.Open != 0 || st.Conns != 0 {
			t.Fatalf("run %d: after everything closed: %+v", run, st)
		}
		if fds := familyFDs(path); len(fds) != 0 {
			t.Fatalf("run %d: descriptors of the registry left open: %v", run, fds)
		}
	}
	t.Logf("%d runs: %d intrusions, %d failed flushes; %d closes deferred behind the writer; %d closes, %d with a connection open",
		runs, intrusions, failed, deferred, closes.Load(), unsafe.Load())
	if intrusions != 0 || failed != 0 || unsafe.Load() != 0 {
		t.Errorf("the touch writer's lock was dropped: %d intrusions, %d failed flushes, %d unsafe closes",
			intrusions, failed, unsafe.Load())
	}
	if deferred == 0 {
		t.Error("no close was ever deferred: the test did not exercise the gate")
	}
}

// stressWriter is the Python side of the stress run: commits in three
// phases of 40, (0) a connection per commit, whose close checkpoints and
// unlinks the -wal and -shm whenever no other connection is open, (1) a held
// connection with a RESTART checkpoint from another connection every 7th
// commit, (2) the same with TRUNCATE. It stops when <path>.stop exists and
// prints "commits=N busy=B errors=E last=...".
const stressWriter = `
import os, sqlite3, sys
path = sys.argv[1]
def conn():
    return sqlite3.connect(path, timeout=10)
n = busy = errs = 0
last = ""
held = None
print("ready", flush=True)
while not os.path.exists(path + ".stop"):
    n += 1
    phase = (n // 40) % 3
    try:
        if phase == 0:
            if held is not None:
                held.close(); held = None
            c = conn()
            c.execute("UPDATE collections SET label=? WHERE id='dormant'", [str(n)])
            c.commit()
            c.close()
        else:
            if held is None:
                held = conn()
            held.execute("UPDATE collections SET label=? WHERE id='dormant'", [str(n)])
            held.commit()
            if n % 7 == 0:
                k = conn()
                k.execute("PRAGMA wal_checkpoint(%s)" % ("RESTART" if phase == 1 else "TRUNCATE")).fetchone()
                k.close()
    except sqlite3.OperationalError as e:
        if "locked" in str(e) or "busy" in str(e):
            busy += 1
        else:
            errs += 1
            last = repr(e)
        if held is not None:
            try: held.rollback()
            except Exception: pass
if held is not None:
    held.close()
c = conn()
ok = c.execute("PRAGMA integrity_check").fetchone()[0]
c.close()
print("commits=%d busy=%d errors=%d integrity=%s last=%s" % (n, busy, errs, ok, last), flush=True)
`

// TestNoRawCloseWhileAConnectionIsOpen (F2, and F1 at scale): 64 samplers,
// refreshers, a second reader that is opened and closed over and over, the
// touch writer and a Python writer (connection-per-commit cycles that unlink
// and recreate the -wal and -shm, RESTART and TRUNCATE checkpoints) run
// until 200,000 snapshots have been taken. Every close(2) of a raw
// descriptor is observed:
//
//   - none happens while the gate counts a connection;
//   - at none does this process hold any OTHER descriptor of a registry file
//     (read from /proc/self/fd: an independent witness that no SQLite
//     connection, counted or not, is open at that moment);
//   - the number of raw descriptors stays within the bound;
//   - no writer, Go or Python, sees anything but "busy", and the database
//     passes integrity_check.
func TestNoRawCloseWhileAConnectionIsOpen(t *testing.T) {
	py := pythonCmd()
	if py == "" {
		t.Skip("SKIPPED — NO PYTHON: the concurrent writer is a Python process")
	}
	target := int64(200000)
	if v, err := strconv.ParseInt(os.Getenv("LIFECYCLE_STRESS_SAMPLES"), 10, 64); err == nil && v > 0 {
		target = v
	}
	path := walRegistry(t)
	fam := sqliteread.FamilyOf(path)

	var closes, unsafe, witnessed atomic.Int64
	var firstBad atomic.Pointer[string]
	prev := sqliteread.ObserveRawCloses(func(ev sqliteread.RawClose) {
		if !ev.Family.Same(fam) {
			return
		}
		closes.Add(1)
		if ev.Conns != 0 {
			unsafe.Add(1)
		}
		raw := map[int]bool{}
		for _, fd := range ev.RawFDs {
			raw[fd] = true
		}
		for _, fd := range familyFDs(path) {
			if !raw[fd] {
				witnessed.Add(1)
				target, _ := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", fd))
				msg := fmt.Sprintf("closing raw fd %d while fd %d -> %s is open (gate count %d)", ev.FD, fd, target, ev.Conns)
				firstBad.CompareAndSwap(nil, &msg)
			}
		}
	})
	defer sqliteread.ObserveRawCloses(prev)

	cmd := exec.Command(py, "-I", "-u", "-c", stressWriter, path)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pyOut := bufio.NewReader(stdout)
	stopped := false
	stopPython := func() string {
		if stopped {
			return ""
		}
		stopped = true
		os.WriteFile(path+".stop", nil, 0o600)
		line, _ := pyOut.ReadString('\n')
		done := make(chan struct{})
		go func() { cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			cmd.Process.Kill() // the process this test started, by its pid
			<-done
		}
		return strings.TrimSpace(line)
	}
	defer stopPython()
	if line, _ := pyOut.ReadString('\n'); strings.TrimSpace(line) != "ready" {
		t.Fatalf("python writer: %q", line)
	}

	s := openRegistry(t, path)
	w := newWriter(t, path)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup
	var samples, refreshes, reopens, flushes, flushBusy, flushBad, sampleErrs atomic.Int64
	var badFlush atomic.Pointer[string]
	var maxOpen, maxRetired atomic.Int64
	note := func(m *atomic.Int64, v int) {
		for {
			cur := m.Load()
			if int64(v) <= cur || m.CompareAndSwap(cur, int64(v)) {
				return
			}
		}
	}
	for g := 0; g < 64; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				if _, err := s.Snapshot(); err != nil {
					sampleErrs.Add(1)
				}
				if samples.Add(1) >= target {
					cancel()
				}
			}
		}()
	}
	for g := 0; g < 2; g++ { // refreshers
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				_ = s.Refresh(context.Background())
				refreshes.Add(1)
				time.Sleep(time.Millisecond)
			}
		}()
	}
	wg.Add(1)
	go func() { // a second reader, opened and closed: gives up live descriptors
		defer wg.Done()
		for ctx.Err() == nil {
			s2, err := registry.Open(context.Background(), registry.Config{Backend: "sqlite", SQLitePath: path, Logger: quietLog()})
			if err == nil {
				for i := 0; i < 20; i++ {
					s2.Snapshot()
				}
				s2.Close()
				reopens.Add(1)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
	wg.Add(1)
	go func() { // the lifecycle touch writer
		defer wg.Done()
		for ctx.Err() == nil {
			_, err := w.WriteTouches(context.Background(), touches(time.Now().UTC(), "active"))
			var se *SkipError
			switch {
			case err == nil:
				flushes.Add(1)
			case errors.As(err, &se) && se.Reason == "busy":
				flushBusy.Add(1)
			default:
				flushBad.Add(1)
				msg := err.Error()
				badFlush.CompareAndSwap(nil, &msg)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
	wg.Add(1)
	go func() { // the descriptor count
		defer wg.Done()
		for ctx.Err() == nil {
			st := fam.Stats()
			note(&maxOpen, st.Open)
			note(&maxRetired, st.Retired)
			time.Sleep(200 * time.Microsecond)
		}
	}()
	began := time.Now()
	wg.Wait()
	elapsed := time.Since(began)
	summary := stopPython()
	deferred := fam.Stats().Deferred
	s.Close()

	t.Logf("%d samples in %s; %d refresh calls (%d registry reads), %d reader reopen cycles, %d touch flushes (+%d busy); python: %s",
		samples.Load(), elapsed.Round(time.Millisecond), refreshes.Load(), s.Stats().Loads, reopens.Load(),
		flushes.Load(), flushBusy.Load(), summary)
	t.Logf("raw closes: %d, of which with a connection counted: %d, with another registry descriptor open: %d; "+
		"%d closes were deferred; at most %d raw descriptors open, %d waiting (bound %d)",
		closes.Load(), unsafe.Load(), witnessed.Load(), deferred, maxOpen.Load(), maxRetired.Load(), sqliteread.MaxRetired+4)

	if unsafe.Load() != 0 {
		t.Errorf("%d raw closes while the gate counted a connection", unsafe.Load())
	}
	if witnessed.Load() != 0 {
		t.Errorf("%d times another descriptor of a registry file was open at a raw close: %s", witnessed.Load(), *firstBad.Load())
	}
	if closes.Load() == 0 || deferred == 0 {
		t.Errorf("closes=%d deferred=%d: the run did not exercise the gate", closes.Load(), deferred)
	}
	// Two samplers at a time (the reader and the one being reopened), two
	// kept descriptors each.
	if got := maxOpen.Load(); got > sqliteread.MaxRetired+4 {
		t.Errorf("%d raw descriptors open at once, bound %d", got, sqliteread.MaxRetired+4)
	}
	if flushBad.Load() != 0 {
		t.Errorf("%d touch flushes failed with something other than busy: %s", flushBad.Load(), *badFlush.Load())
	}
	if !strings.Contains(summary, " errors=0 ") || !strings.Contains(summary, "integrity=ok") {
		t.Errorf("python writer: %s", summary)
	}
	if flushes.Load() == 0 {
		t.Error("the touch writer never committed")
	}
	if st := fam.Stats(); st.Open != 0 || st.Conns != 0 || st.Retired != 0 {
		t.Errorf("after everything closed: %+v", st)
	}
	if fds := familyFDs(path); len(fds) != 0 {
		t.Errorf("descriptors of the registry left open: %v", fds)
	}
	_ = filepath.Base
}
