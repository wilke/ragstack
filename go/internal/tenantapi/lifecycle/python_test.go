package lifecycle

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/tenantapi/registry"
)

// The tests in this file run the PYTHON collection store in a second process
// against the same SQLite registry the Go writer flushes into. They skip
// loudly when Python is unavailable.

func recordsBut(d pyDump, drop string) map[string]map[string]any {
	out := map[string]map[string]any{}
	for id, rec := range d.Records {
		cp := map[string]any{}
		for k, v := range rec {
			if k != drop {
				cp[k] = v
			}
		}
		out[id] = cp
	}
	return out
}

func stampOf(d pyDump, id string) string { return fmt.Sprint(d.Records[id]["last_accessed_at"]) }

// TestPythonInterleavings steers a Python process step by step between Go's
// Touch (the read side: Go believed the collection active) and Go's Flush
// (the write), and checks that nothing Python wrote in between is lost.
func TestPythonInterleavings(t *testing.T) {
	db := filepath.Join(t.TempDir(), "registry.db")
	py := startSession(t, db)
	py.create("a", "b", "c", "d", "e")
	now := time.Now().UTC().Truncate(time.Microsecond)
	c := newClock(now)
	tr := NewTracker(TrackerConfig{Writer: newWriter(t, db), Now: c.Now, Logger: quietLog()})
	flush := func() {
		t.Helper()
		if _, err := tr.Flush(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	var touched struct {
		Rows  int    `json:"rows"`
		Stamp string `json:"stamp"`
	}

	// 1. Python touches AFTER Go's touch and before Go's flush: Python's
	//    later value survives (Go must not move it backwards).
	c.Set(now.Add(-10 * time.Second))
	tr.Touch("a")
	py.do(&touched, map[string]any{"op": "touch", "ids": []string{"a"}})
	pyStamp := touched.Stamp
	before := py.dump()
	flush()
	after := py.dump()
	if got := stampOf(after, "a"); got != pyStamp {
		t.Errorf("1: Python stamped %q, after Go's flush the row has %q", pyStamp, got)
	}
	if !reflect.DeepEqual(before, after) {
		t.Error("1: Go's flush changed something")
	}

	// 2. Go's touch is later than Python's: the value is raised to Go's, in
	//    Python's own format, and nothing else in the row moves.
	c.Set(now.Add(30 * time.Second))
	tr.Touch("a")
	before = py.dump()
	flush()
	after = py.dump()
	if got, want := stampOf(after, "a"), FormatStamp(now.Add(30*time.Second)); got != want {
		t.Errorf("2: %q, want %q", got, want)
	}
	if !reflect.DeepEqual(recordsBut(before, "last_accessed_at"), recordsBut(after, "last_accessed_at")) {
		t.Error("2: another field changed")
	}
	for id := range before.Records {
		if id != "a" && !reflect.DeepEqual(before.Raw[id], after.Raw[id]) {
			t.Errorf("2: row %s changed", id)
		}
	}
	for col, v := range before.Raw["a"] {
		if col != "last_accessed_at" && !reflect.DeepEqual(v, after.Raw["a"][col]) {
			t.Errorf("2: column %s of a changed: %v -> %v", col, v, after.Raw["a"][col])
		}
	}

	// 3. Python moves the collection out of the touchable states between
	//    Go's touch and Go's flush: the row is NOT touched afterwards.
	for i, state := range []string{"dormant", "restoring", "lost"} {
		id := []string{"b", "c", "d"}[i]
		c.Set(now.Add(time.Duration(40+i) * time.Second))
		tr.Touch(id)
		py.do(nil, map[string]any{"op": "set_state", "id": id, "state": state, "reason": "moved by python"})
		before = py.dump()
		flush()
		after = py.dump()
		if !reflect.DeepEqual(before, after) {
			t.Errorf("3: Go touched %s after Python made it %s: %q -> %q", id, state,
				stampOf(before, id), stampOf(after, id))
		}
		if tr.Stats().Pending != 0 {
			t.Errorf("3: the refused touch of %s is still pending", id)
		}
	}
	//    ... and once Python makes it active again, the next touch lands.
	py.do(nil, map[string]any{"op": "set_state", "id": "b", "state": "active", "reason": "restored"})
	c.Set(now.Add(50 * time.Second))
	tr.Touch("b")
	flush()
	if got, want := stampOf(py.dump(), "b"), FormatStamp(now.Add(50*time.Second)); got != want {
		t.Errorf("3: restored collection not stamped: %q, want %q", got, want)
	}

	// 4. Python changes OTHER columns of the row between Go's touch and
	//    flush (state active -> archiving with a reason, a new archive
	//    version): every one of them survives, and the touch still lands.
	c.Set(now.Add(60 * time.Second))
	tr.Touch("e")
	py.do(nil, map[string]any{"op": "set_state", "id": "e", "state": "archiving", "reason": "archive job 9"})
	py.do(nil, map[string]any{"op": "append_version", "id": "e", "version": 4})
	before = py.dump()
	flush()
	after = py.dump()
	if !reflect.DeepEqual(recordsBut(before, "last_accessed_at"), recordsBut(after, "last_accessed_at")) {
		t.Error("4: Go's flush lost a Python update")
	}
	e := after.Records["e"]
	if e["state"] != "archiving" || e["state_reason"] != "archive job 9" || fmt.Sprint(e["versions"]) != "[4]" ||
		e["last_accessed_at"] != FormatStamp(now.Add(60*time.Second)) {
		t.Errorf("4: row e = %v", e)
	}

	// 5. A touch for an id Python never created makes no row.
	tr.Touch("ghost")
	flush()
	if d := py.dump(); len(d.Records) != 5 {
		t.Errorf("5: %d rows, want 5", len(d.Records))
	}
	var integ struct {
		Check [][]string `json:"integrity_check"`
		Mode  string     `json:"journal_mode"`
	}
	py.do(&integ, map[string]any{"op": "integrity"})
	if len(integ.Check) != 1 || integ.Check[0][0] != "ok" || integ.Mode != "wal" {
		t.Errorf("integrity %v, journal mode %q", integ.Check, integ.Mode)
	}
}

// TestStampRoundTripWithPython: values Go writes are read back by Python's
// store unchanged, parse in the eviction policy's reader (ops/evict.py
// parse_stamp) and in the gate's (_parse_stamp) to the same instant, and
// order correctly against values Python wrote (lru_stamp, the LRU key).
func TestStampRoundTripWithPython(t *testing.T) {
	db := filepath.Join(t.TempDir(), "registry.db")
	py := startSession(t, db)
	ids := []string{"g0", "g1", "g2", "g3", "p0", "p1", "p2", "never"}
	py.create(ids...)
	base := time.Now().UTC().Truncate(time.Second)
	// Go and Python stamps interleaved in time; g0/g2 have a zero fraction.
	at := map[string]time.Time{
		"g0": base.Add(1 * time.Second),
		"p0": base.Add(1*time.Second + 1*time.Microsecond),
		"g1": base.Add(1*time.Second + 2*time.Microsecond),
		"p1": base.Add(2 * time.Second),
		"g2": base.Add(3 * time.Second),
		"g3": base.Add(3*time.Second + 999999*time.Microsecond),
		"p2": base.Add(4 * time.Second),
	}
	w := newWriter(t, db)
	for id, when := range at {
		if strings.HasPrefix(id, "g") {
			mustWrite(t, w, touches(when, id))
		} else {
			// Python's own isoformat() of the same instant, via the fixture rule.
			py.do(nil, map[string]any{"op": "touch", "ids": []string{id}, "stamp": FormatStamp(when)})
		}
	}
	d := py.dump()
	var values []string
	var order []string
	for id, when := range at {
		if got := stampOf(d, id); got != FormatStamp(when) {
			t.Errorf("%s: python reads %q, want %q", id, got, FormatStamp(when))
		}
		order = append(order, id)
	}
	sort.Slice(order, func(i, j int) bool { return at[order[i]].Before(at[order[j]]) })
	for _, id := range order {
		values = append(values, stampOf(d, id))
	}
	var parsed []struct {
		Evict *float64 `json:"evict"`
		Gate  *float64 `json:"gate"`
	}
	py.do(&parsed, map[string]any{"op": "parse", "values": values})
	for i, id := range order {
		want := float64(at[id].UnixMicro()) / 1e6
		p := parsed[i]
		if p.Evict == nil || p.Gate == nil || math.Abs(*p.Evict-want) > 1e-6 || *p.Evict != *p.Gate {
			t.Errorf("%s (%s): python parsed %v / %v, want %.6f", id, values[i], p.Evict, p.Gate, want)
		}
		if i > 0 && !(values[i-1] < values[i]) {
			t.Errorf("byte order: %q !< %q", values[i-1], values[i])
		}
	}
	// The eviction policy's LRU order over the mixed rows: `never` (no stamp:
	// falls back to created_at, which is before base+1s... it was created
	// moments ago, so it sorts by its creation time) then by instant.
	var lru []string
	py.do(&lru, map[string]any{"op": "lru"})
	var stamped []string
	for _, id := range lru {
		if id != "never" {
			stamped = append(stamped, id)
		}
	}
	if !reflect.DeepEqual(stamped, order) {
		t.Errorf("python lru order %v, want %v", stamped, order)
	}
	// And against a stamp Python makes itself, right now (its own _now()).
	var pyNow string
	py.do(&pyNow, map[string]any{"op": "now"})
	if _, ok := ParseStamp(pyNow); !ok {
		t.Errorf("python _now() = %q is not in FormatStamp's shape", pyNow)
	}
	goNow := FormatStamp(time.Now())
	if !(pyNow <= goNow) {
		t.Errorf("python now %q sorts after a later Go now %q", pyNow, goNow)
	}
}

type writerResult struct {
	Ops        int                `json:"ops"`
	Errors     int                `json:"errors"`
	LastError  string             `json:"last_error"`
	P50        float64            `json:"p50_ms"`
	P99        float64            `json:"p99_ms"`
	Max        float64            `json:"max_ms"`
	Reads      int                `json:"reads"`
	ReadP50    float64            `json:"read_p50_ms"`
	ReadP99    float64            `json:"read_p99_ms"`
	ReadMax    float64            `json:"read_max_ms"`
	Violations []string           `json:"violations"`
	NViolation int                `json:"violation_count"`
	Integrity  [][]string         `json:"integrity_check"`
	Stamps     map[string]string  `json:"last_accessed"`
	States     map[string]string  `json:"states"`
	_          map[string]float64 `json:"-"`
}

// runWriter runs the Python stress writer for seconds; during, when non-nil,
// is called once the writer is ready and stopped (via its context) when the
// writer is done.
func runWriter(t *testing.T, db string, seconds float64, ids int, during func(ctx context.Context)) writerResult {
	t.Helper()
	cmd := generator(t, "writer", "--path", db, "--seconds", fmt.Sprint(seconds), "--ids", fmt.Sprint(ids))
	stdout, _ := cmd.StdoutPipe()
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	lines := bufio.NewScanner(stdout)
	lines.Buffer(make([]byte, 1<<20), 16<<20)
	if !lines.Scan() || lines.Text() != "ready" {
		cmd.Wait()
		t.Fatalf("python writer did not start: %s", stderr.String())
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if during != nil {
			during(ctx)
		}
	}()
	var last string
	for lines.Scan() {
		last = lines.Text()
	}
	cancel()
	<-done
	if err := cmd.Wait(); err != nil {
		t.Fatalf("python writer: %v\n%s", err, stderr.String())
	}
	var res writerResult
	if err := json.Unmarshal([]byte(last), &res); err != nil {
		t.Fatalf("writer result %q: %v", last, err)
	}
	return res
}

// TestConcurrentPythonWriter runs Python's store as a busy writer (touches,
// state changes, version appends, flag flips, spec updates; one connection
// per operation, as the API does) twice: alone, and with the Go tracker
// flushing every collection hundreds of times a second (production: once a
// minute). Required: Python never errors in either run; Go's flushes all
// commit; and the writer's own bookkeeping holds: no column but
// last_accessed_at ever differs from what Python last wrote, no stamp
// Python wrote was lost or lowered, and a row Python made dormant,
// restoring or lost keeps the stamp it had at that moment.
func TestConcurrentPythonWriter(t *testing.T) {
	const seconds, ids = 4.0, 12
	alone := runWriter(t, filepath.Join(t.TempDir(), "alone.db"), seconds, ids, nil)

	db := filepath.Join(t.TempDir(), "shared.db")
	var flushes, failures, rows atomic.Int64
	var tr *Tracker
	with := runWriter(t, db, seconds, ids, func(ctx context.Context) {
		tr = NewTracker(TrackerConfig{Writer: newWriter(t, db), Logger: quietLog()})
		for ctx.Err() == nil {
			for i := 0; i < ids; i++ {
				tr.Touch(fmt.Sprintf("c%03d", i))
			}
			tr.Touch("ghost") // never a row
			began := time.Now()
			if _, err := tr.Flush(context.Background()); err != nil {
				failures.Add(1)
				t.Errorf("go flush: %v", err)
			} else {
				flushes.Add(1)
			}
			// Go holds the write lock at most a quarter of the time (under
			// -race the driver, and so one flush, is ~10x slower).
			pause := 3 * time.Since(began)
			if pause < 2*time.Millisecond {
				pause = 2 * time.Millisecond
			}
			time.Sleep(pause)
		}
	})
	rows.Store(int64(tr.Stats().RowsWritten))

	for _, r := range []struct {
		name string
		r    writerResult
	}{{"python alone  ", alone}, {"python with go", with}} {
		t.Logf("%s: writes=%d errors=%d p50=%.2fms p99=%.2fms max=%.2fms | reads=%d p50=%.2fms p99=%.2fms max=%.2fms",
			r.name, r.r.Ops, r.r.Errors, r.r.P50, r.r.P99, r.r.Max, r.r.Reads, r.r.ReadP50, r.r.ReadP99, r.r.ReadMax)
	}
	t.Logf("go: flushes=%d (%.0f/s; production: 1 per 60 s) failed=%d rows=%d",
		flushes.Load(), float64(flushes.Load())/seconds, failures.Load(), rows.Load())
	for name, r := range map[string]writerResult{"alone": alone, "with go": with} {
		if r.Errors != 0 {
			t.Errorf("%s: %d python errors, last %s", name, r.Errors, r.LastError)
		}
		if r.NViolation != 0 {
			t.Errorf("%s: %d invariant violations:\n%s", name, r.NViolation, strings.Join(r.Violations, "\n"))
		}
		if len(r.Integrity) != 1 || r.Integrity[0][0] != "ok" {
			t.Errorf("%s: integrity_check %v", name, r.Integrity)
		}
		if r.Ops < 50 {
			t.Errorf("%s: only %d python ops", name, r.Ops)
		}
	}
	if failures.Load() != 0 || flushes.Load() < 20 || rows.Load() == 0 {
		t.Errorf("go: flushes=%d failed=%d rows=%d", flushes.Load(), failures.Load(), rows.Load())
	}
	// Under -race the SQLite driver is an order of magnitude slower, and so
	// is the time Go holds the write lock; the bound is Python's own busy
	// timeout (past it Python would have raised, and errors would be > 0).
	if with.Max > 4000 || with.ReadMax > 4000 {
		t.Errorf("a python operation waited %.0f / %.0f ms behind Go (busy timeout is 5000)", with.Max, with.ReadMax)
	}
	if len(with.Stamps) != ids {
		t.Errorf("%d rows at the end, want %d (a touch created or lost a row)", len(with.Stamps), ids)
	}
	for id, s := range with.Stamps {
		if _, ok := ParseStamp(s); s != "" && !ok {
			t.Errorf("%s: stamp %q is not in Python's format", id, s)
		}
	}
	// The Go reader still reads the file.
	store, err := registry.Open(context.Background(), registry.Config{Backend: "sqlite", SQLitePath: db, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	store.Close()
}

// TestSIGKILLMidFlush kills a Go process (this test binary, re-executed)
// while it is flushing: first exactly inside the open write transaction,
// updates executed and not committed; then at random moments of a tight
// flush loop. After every kill Python must open the registry, pass
// `PRAGMA integrity_check`, and write, without waiting on a dead lock; a
// transaction killed before COMMIT must have left no trace.
func TestSIGKILLMidFlush(t *testing.T) {
	db := filepath.Join(t.TempDir(), "registry.db")
	py := startSession(t, db)
	ids := make([]string, 40)
	for i := range ids {
		ids[i] = fmt.Sprintf("k%03d", i)
	}
	py.create(ids...)
	py.do(nil, map[string]any{"op": "touch", "ids": ids, "stamp": "2020-01-01T00:00:00+00:00"})
	rnd := rand.New(rand.NewSource(5))
	var slowest time.Duration
	const holds, loops = 5, 20
	for i := 0; i < holds+loops; i++ {
		mode := "loop"
		if i < holds {
			mode = "hold"
		}
		before := py.dump()
		cmd := exec.Command(os.Args[0])
		cmd.Env = append(os.Environ(), "LIFECYCLE_KILL_DB="+db, "LIFECYCLE_KILL_MODE="+mode)
		stdout, _ := cmd.StdoutPipe()
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		lines := bufio.NewScanner(stdout)
		waitFor := func(want string) {
			t.Helper()
			timer := time.AfterFunc(30*time.Second, func() { cmd.Process.Kill() })
			defer timer.Stop()
			for lines.Scan() {
				if lines.Text() == want {
					return
				}
				if strings.HasPrefix(lines.Text(), "error") {
					t.Errorf("victim: %s", lines.Text())
				}
			}
			t.Fatalf("victim never printed %q", want)
		}
		waitFor("ready")
		if mode == "hold" {
			waitFor("in-tx") // 40 UPDATEs executed, write lock held, no COMMIT
		} else {
			time.Sleep(time.Duration(2+rnd.Intn(40)) * time.Millisecond)
		}
		if err := cmd.Process.Signal(syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		cmd.Wait()

		var integ struct {
			Check [][]string `json:"integrity_check"`
			Mode  string     `json:"journal_mode"`
		}
		py.do(&integ, map[string]any{"op": "integrity"})
		if len(integ.Check) != 1 || integ.Check[0][0] != "ok" || integ.Mode != "wal" {
			t.Fatalf("kill %d (%s): integrity %v, journal mode %q", i, mode, integ.Check, integ.Mode)
		}
		after := py.dump()
		if mode == "hold" {
			if !reflect.DeepEqual(before, after) {
				t.Errorf("kill %d: the uncommitted flush left a trace", i)
			}
		} else if !reflect.DeepEqual(recordsBut(before, "last_accessed_at"), recordsBut(after, "last_accessed_at")) {
			t.Errorf("kill %d: a column other than last_accessed_at changed", i)
		}
		// Python writes at once: the dead process's lock is gone.
		start := time.Now()
		py.do(nil, map[string]any{"op": "touch", "ids": ids})
		py.do(nil, map[string]any{"op": "set_state", "id": "k000", "state": "archiving", "reason": fmt.Sprint("after kill ", i)})
		py.do(nil, map[string]any{"op": "set_state", "id": "k000", "state": "active"})
		if el := time.Since(start); el > slowest {
			slowest = el
		}
	}
	if slowest > 2*time.Second {
		t.Errorf("python waited %v to write after a kill", slowest)
	}
	// A fresh Python process and a fresh Go writer and reader all still work.
	res := runWriter(t, db, 1, 4, nil)
	if res.Errors != 0 || res.NViolation != 0 || res.Integrity[0][0] != "ok" {
		t.Errorf("python after the kills: %+v", res)
	}
	if n := mustWrite(t, newWriter(t, db), touches(time.Now().Add(time.Hour), "k001")); n != 1 {
		t.Errorf("go flush after the kills changed %d rows", n)
	}
	store, err := registry.Open(context.Background(), registry.Config{Backend: "sqlite", SQLitePath: db, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	store.Close()
	t.Logf("kills survived: %d (%d inside an open write transaction, %d at random points of a flush loop); "+
		"slowest python write after a kill: %v", holds+loops, holds, loops, slowest.Round(time.Millisecond))
}
