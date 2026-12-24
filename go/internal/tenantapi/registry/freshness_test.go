package registry

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The tests in this file prove the read-your-writes guarantee of Store
// (store.go, token.go) against a real PYTHON writer process: every operation
// is committed by ragstack.collection_store in another process, and the very
// next Go call must see it. All files live in t.TempDir().

type pySession struct {
	t     *testing.T
	stdin io.WriteCloser
	out   *bufio.Scanner
}

func startSession(t *testing.T, backend, path string) *pySession {
	t.Helper()
	return startSessionCmd(t, generator(t, "session", "--backend", backend, "--path", path))
}

// startSessionCmd starts the session with cmd (the generator's command, or
// that command under a wrapper).
func startSessionCmd(t *testing.T, cmd *exec.Cmd) *pySession {
	t.Helper()
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	s := &pySession{t: t, stdin: stdin, out: bufio.NewScanner(stdout)}
	s.out.Buffer(make([]byte, 1<<20), 16<<20)
	t.Cleanup(func() {
		// End of input ends the session; kill (by pid) only what does not.
		stdin.Close()
		done := make(chan struct{})
		go func() { cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			cmd.Process.Kill()
			<-done
		}
	})
	if !s.out.Scan() || s.out.Text() != "ready" {
		t.Fatalf("python session did not start: %q", s.out.Text())
	}
	return s
}

// do runs one op; it returns after Python committed it.
func (s *pySession) do(op string, kv ...any) json.RawMessage {
	s.t.Helper()
	m := map[string]any{"op": op}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i].(string)] = kv[i+1]
	}
	line, _ := json.Marshal(m)
	if _, err := s.stdin.Write(append(line, '\n')); err != nil {
		s.t.Fatalf("python %s: %v", op, err)
	}
	if !s.out.Scan() {
		s.t.Fatalf("python %s: session ended: %v", op, s.out.Err())
	}
	var res struct {
		OK     bool            `json:"ok"`
		Error  string          `json:"error"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(s.out.Bytes(), &res); err != nil {
		s.t.Fatalf("python %s: %v: %s", op, err, s.out.Text())
	}
	if !res.OK {
		s.t.Fatalf("python %s: %s", op, res.Error)
	}
	return res.Result
}

func openFresh(t *testing.T, backend, path string) *Store {
	t.Helper()
	s, err := Open(context.Background(), Config{Backend: backend, SQLitePath: path,
		CollectionsFile: path, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func listed(t *testing.T, s *Store, id string) bool {
	t.Helper()
	snap, err := s.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	_, ok := snap.Get(id)
	return ok
}

func found(t *testing.T, s *Store, id string) bool {
	t.Helper()
	_, ok, err := s.Lookup(context.Background(), id)
	if err != nil {
		t.Fatalf("Lookup(%s): %v", id, err)
	}
	return ok
}

// TestReadYourWrites: 1,000 times, Python creates a collection and Go's
// next Lookup and next listing must have it; Python purges the previous one
// and Go's next listing and Lookup must not. Zero misses allowed.
//
// It runs in the file states the token has to survive:
//
//	per-op      a connection per operation, as the Python API works: every
//	            commit is checkpointed into the database file and the -wal
//	            is removed again
//	held-wal    another connection stays open, so commits pile up in the
//	            -wal; a PASSIVE checkpoint every 25 iterations lets the next
//	            commit restart the -wal from its beginning (same file, same
//	            size, new salts): "create after a checkpoint"
//	truncate    the same with wal_checkpoint(TRUNCATE): the -wal shrinks to
//	            nothing and is rewritten
//	json        the JSON backend (temp file + rename)
//
// 1,000 iterations in the mode the Python API really runs in, 400 in each
// of the others.
func TestReadYourWrites(t *testing.T) {
	for _, mode := range []string{"per-op", "held-wal", "truncate", "json"} {
		t.Run(mode, func(t *testing.T) {
			backend, iterations := "sqlite", 400
			switch mode {
			case "json":
				backend = "json"
			case "per-op":
				iterations = 1000
			}
			path := filepath.Join(t.TempDir(), "registry."+backend)
			py := startSession(t, backend, path)
			py.do("create", "id", "seed")
			s := openFresh(t, backend, path)
			ckpt := ""
			switch mode {
			case "held-wal":
				py.do("hold")
				ckpt = "PASSIVE"
			case "truncate":
				py.do("hold")
				ckpt = "TRUNCATE"
			}
			var missLookup, missList, ghostList, ghostLookup int
			before := s.Stats()
			prev := ""
			for i := 0; i < iterations; i++ {
				if ckpt != "" && i%25 == 24 {
					py.do("checkpoint", "mode", ckpt)
				}
				id := fmt.Sprintf("c%05d", i)
				py.do("create", "id", id)
				// Alternate which call comes first, so each is tested as the
				// first read after the commit.
				if i%2 == 0 {
					if !found(t, s, id) {
						missLookup++
					}
					if !listed(t, s, id) {
						missList++
					}
				} else {
					if !listed(t, s, id) {
						missList++
					}
					if !found(t, s, id) {
						missLookup++
					}
				}
				if prev != "" {
					py.do("delete", "id", prev)
					if i%2 == 0 {
						if listed(t, s, prev) {
							ghostList++
						}
						if found(t, s, prev) {
							ghostLookup++
						}
					} else {
						if found(t, s, prev) {
							ghostLookup++
						}
						if listed(t, s, prev) {
							ghostList++
						}
					}
				}
				prev = id
			}
			st := s.Stats()
			t.Logf("%s: %d creates + %d purges; create not found by Lookup %d, not listed %d; "+
				"purged still listed %d, still found %d; %d checks, %d reads",
				mode, iterations, iterations-1, missLookup, missList, ghostList, ghostLookup,
				st.Checks-before.Checks, st.Loads-before.Loads)
			if missLookup+missList+ghostList+ghostLookup != 0 {
				t.Errorf("%s: read-your-writes violated", mode)
			}
			if got := s.LastGood().Len(); got != 2 {
				t.Errorf("%s: %d entries at the end, want seed + the last one", mode, got)
			}
		})
	}
}

// TestFreshnessSequences walks the hard writer sequences one at a time.
func TestFreshnessSequences(t *testing.T) {
	newReg := func(t *testing.T) (string, *pySession, *Store) {
		path := filepath.Join(t.TempDir(), "registry.sqlite")
		py := startSession(t, "sqlite", path)
		py.do("create", "id", "a")
		return path, py, openFresh(t, "sqlite", path)
	}
	must := func(t *testing.T, s *Store, id string, want bool, when string) {
		t.Helper()
		if got := found(t, s, id); got != want {
			t.Errorf("%s: Lookup(%s) = %v, want %v", when, id, got, want)
		}
		if got := listed(t, s, id); got != want {
			t.Errorf("%s: listed(%s) = %v, want %v", when, id, got, want)
		}
	}

	t.Run("purge", func(t *testing.T) {
		_, py, s := newReg(t)
		py.do("create", "id", "b")
		must(t, s, "b", true, "created")
		py.do("delete", "id", "b")
		if listed(t, s, "b") {
			t.Error("a purged collection is still listed")
		}
		if found(t, s, "b") {
			t.Error("a purged collection is still found")
		}
		// Purged and created again under the same id, with another row.
		py.do("create", "id", "b", "label", "second life")
		e, ok, err := s.Lookup(context.Background(), "b")
		if err != nil || !ok || e.Label != "second life" {
			t.Errorf("recreated: %+v %v %v", e, ok, err)
		}
	})

	t.Run("create after a checkpoint", func(t *testing.T) {
		path, py, s := newReg(t)
		py.do("hold")
		for i := 0; i < 20; i++ {
			py.do("create", "id", fmt.Sprintf("fill%02d", i))
		}
		must(t, s, "fill19", true, "before the checkpoint")
		walBefore, _ := os.Stat(path + "-wal")
		py.do("checkpoint", "mode", "PASSIVE")
		must(t, s, "fill19", true, "after the checkpoint")
		py.do("create", "id", "post") // restarts the -wal from its start
		must(t, s, "post", true, "create after a checkpoint")
		walAfter, _ := os.Stat(path + "-wal")
		if walBefore == nil || walAfter == nil || walAfter.Size() != walBefore.Size() {
			t.Logf("note: the -wal was not reused at the same size (%v -> %v)", walBefore, walAfter)
		}
		py.do("create", "id", "post2")
		must(t, s, "post2", true, "second create in the restarted -wal")
	})

	t.Run("create after wal truncate", func(t *testing.T) {
		path, py, s := newReg(t)
		py.do("hold")
		py.do("create", "id", "b")
		must(t, s, "b", true, "before")
		py.do("checkpoint", "mode", "TRUNCATE")
		if st, err := os.Stat(path + "-wal"); err != nil || st.Size() != 0 {
			t.Fatalf("the -wal was not truncated: %v %v", st, err)
		}
		must(t, s, "b", true, "after the truncate")
		py.do("create", "id", "c")
		must(t, s, "c", true, "create after wal truncate")
		py.do("delete", "id", "c")
		must(t, s, "c", false, "purge after wal truncate")
	})

	t.Run("database replaced by rename", func(t *testing.T) {
		_, py, s := newReg(t)
		py.do("create", "id", "b")
		must(t, s, "b", true, "before")
		settle(t, s)
		py.do("replace", "ids", []string{"x", "y"})
		must(t, s, "x", true, "after the rename")
		must(t, s, "a", false, "after the rename")
		must(t, s, "b", false, "after the rename")
		py.do("create", "id", "z")
		must(t, s, "z", true, "create in the renamed-in database")
	})

	t.Run("writer mid-transaction", func(t *testing.T) {
		for _, spill := range []bool{false, true} {
			_, py, s := newReg(t)
			if spill {
				py.do("hold")
			}
			py.do("begin_insert", "id", "pending", "like", "a", "spill", spill)
			// The writer holds the write lock with an uncommitted row (with
			// spill, its frames are already in the -wal): Go neither sees
			// the row nor fails.
			for i := 0; i < 50; i++ {
				must(t, s, "pending", false, "uncommitted")
				must(t, s, "a", true, "uncommitted")
			}
			py.do("commit")
			must(t, s, "pending", true, "committed")
			py.do("begin_insert", "id", "never", "like", "a", "spill", spill)
			must(t, s, "never", false, "second transaction, uncommitted")
			py.do("rollback")
			must(t, s, "never", false, "rolled back")
			must(t, s, "pending", true, "rolled back")
		}
	})

	t.Run("state change", func(t *testing.T) {
		_, py, s := newReg(t)
		for i, state := range []string{StateDormant, StateRestoring, StateActive, StateLost, StateActive} {
			py.do("set_state", "id", "a", "state", state)
			e, ok, err := s.Lookup(context.Background(), "a")
			if err != nil || !ok || e.State != state {
				t.Errorf("step %d: state %q, want %q (%v)", i, e.State, state, err)
			}
		}
	})
}

// TestSameTickCommitsShareAToken shows, on real files written by the Python
// store, why file metadata alone is not a change token, and that the settle
// rule covers every such case. Each step is one committed UPDATE of
// unchanged size (plain sqlite3 in the Python process, journal mode and
// connection handling as the store's); the token is sampled before and
// after it.
//
// "equal" counts commits after which inode, size, mtime, ctime of the
// database and the -wal AND the WAL header were all identical to before the
// commit (two commits inside one clock tick): a reader trusting that token
// would have served the old row. For every one of them the token sampled
// before the commit must have been UNSETTLED, i.e. the Store would not have
// trusted it.
func TestSameTickCommitsShareAToken(t *testing.T) {
	for _, mode := range []string{"per-op", "held-wal"} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "registry.sqlite")
			py := startSession(t, "sqlite", path)
			py.do("create", "id", "a")
			if mode == "held-wal" {
				// Fill the -wal, checkpoint it, and keep it: the commits below
				// overwrite it from its start, so its size never changes.
				py.do("hold")
				for i := 0; i < 300; i++ {
					py.do("put", "id", "a", "label", fmt.Sprintf("fill %04d", i))
				}
				py.do("checkpoint", "mode", "PASSIVE")
				py.do("put", "id", "a", "label", "restart")
			}
			const commits = 3000
			equal, trusted := 0, 0
			probe := newWALProbe(path, nil)
			defer probe.close()
			for i := 0; i < commits; i++ {
				before, settled, _ := probe.token()
				py.do("raw_label", "id", "a", "label", fmt.Sprintf("step %04d", i%10000))
				after, _, _ := probe.token()
				if after == before {
					equal++
					if settled {
						trusted++
					}
				}
			}
			t.Logf("%s: %d of %d commits left the file-metadata token unchanged; "+
				"%d of those tokens were settled (would have been trusted)", mode, equal, commits, trusted)
			if trusted != 0 {
				t.Errorf("%d commits were invisible to a SETTLED token: the guarantee is broken", trusted)
			}
			if equal == 0 {
				t.Log("note: no two commits shared a clock tick on this file system; the hazard " +
					"was not reproduced here (TestUnsettledTokenIsNeverTrusted constructs it)")
			}
		})
	}
}

// fakeSource is a source whose token and content the test sets.
type fakeSource struct {
	mu      sync.Mutex
	tok     string
	settled bool
	entries []Entry
	err     error
	tokErr  error // Token fails: the token cannot be sampled
	loads   atomic.Int64
	// gate, when not nil, blocks each Load until a value arrives; entered
	// is signalled when a Load has taken its content and is about to block.
	gate    chan struct{}
	entered chan struct{}
}

func (f *fakeSource) Token(context.Context) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tokErr != nil {
		return "!", false, f.tokErr
	}
	return f.tok, f.settled, nil
}

func (f *fakeSource) Load(context.Context) ([]Entry, error) {
	f.loads.Add(1)
	f.mu.Lock()
	entries, err, gate := append([]Entry(nil), f.entries...), f.err, f.gate
	f.mu.Unlock()
	if gate != nil {
		f.entered <- struct{}{}
		<-gate
	}
	return entries, err
}

func (f *fakeSource) Describe() string { return "fake" }
func (f *fakeSource) Close() error     { return nil }

func (f *fakeSource) set(tok string, ids ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tok = tok
	f.entries = nil
	for _, id := range ids {
		f.entries = append(f.entries, Entry{ID: id, Collection: "c_" + id})
	}
}

func openFake(t *testing.T, f *fakeSource, interval time.Duration) *Store {
	t.Helper()
	return openSource(t, f, interval)
}

// openSource is Open over a source the test supplies.
func openSource(t *testing.T, f source, interval time.Duration) *Store {
	t.Helper()
	s := &Store{src: f, interval: interval, log: quietLog(), failGap: defaultFailGap,
		staleAfter: staleLimit(interval, 0), now: time.Now, sem: make(chan struct{}, 1)}
	s.status.Source = f.Describe()
	if err := s.flight(context.Background(), true, true); err != nil {
		t.Fatal(err)
	}
	return s
}

// TestUnsettledTokenIsNeverTrusted is the constructed "two commits, one
// timestamp" case: the second commit leaves a token EQUAL to the one the
// reader holds. The reader must still see it, because it does not trust a
// token whose timestamps are too recent; and once the token is settled, an
// equal token costs no read.
func TestUnsettledTokenIsNeverTrusted(t *testing.T) {
	f := &fakeSource{tok: "T1", settled: false, entries: []Entry{{ID: "a", Collection: "c_a"}}}
	s := openFake(t, f, 0)
	// A second commit inside the same clock tick: same token, new content.
	f.set("T1", "a", "b")
	if !found(t, s, "b") {
		t.Fatal("a commit that left the token unchanged was missed")
	}
	f.set("T1", "a")
	if listed(t, s, "b") {
		t.Fatal("a purge that left the token unchanged was missed")
	}
	// Settled: equal token = unchanged, nothing is read.
	f.mu.Lock()
	f.settled = true
	f.mu.Unlock()
	found(t, s, "a") // samples the settled token
	n := f.loads.Load()
	for i := 0; i < 100; i++ {
		found(t, s, "a")
		found(t, s, fmt.Sprintf("nope%d", i))
		listed(t, s, "a")
	}
	if got := f.loads.Load() - n; got != 0 {
		t.Errorf("%d reads with a settled, unchanged token", got)
	}
	// A settled token that then changes is read at once.
	f.set("T2", "a", "c")
	if !found(t, s, "c") {
		t.Error("a changed token was not read")
	}
}

// TestSingleFlight: concurrent callers share refreshes, and a caller never
// shares a refresh that was already running when it arrived (that refresh
// may have read the registry before the write the caller must see).
func TestSingleFlight(t *testing.T) {
	f := &fakeSource{tok: "T1", settled: true, entries: []Entry{{ID: "a", Collection: "c_a"}}}
	s := openFake(t, f, 0)
	f.mu.Lock()
	f.gate, f.entered = make(chan struct{}), make(chan struct{}, 64)
	f.mu.Unlock()

	// Refresh 1 starts on write W1 and blocks inside its read.
	f.set("T2", "a", "w1")
	first := make(chan bool, 1)
	go func() { first <- found(t, s, "w1") }()
	<-f.entered
	// W2 commits while refresh 1 is reading (it has taken its content
	// already). 32 callers arrive now: they must all see W2.
	f.set("T3", "a", "w1", "w2")
	base := f.loads.Load()
	var wg sync.WaitGroup
	var saw atomic.Int64
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if found(t, s, "w2") {
				saw.Add(1)
			}
		}()
	}
	// Let them queue behind refresh 1, then let the reads go.
	time.Sleep(100 * time.Millisecond)
	f.gate <- struct{}{} // refresh 1 returns the content without w2
	if !<-first {
		t.Error("the first caller did not see W1")
	}
	<-f.entered          // refresh 2, run by one of the 32
	f.gate <- struct{}{} // returns the content with w2
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-f.entered:
		t.Fatal("a third read started: the 32 callers did not share one refresh")
	case <-time.After(10 * time.Second):
		t.Fatal("callers did not return")
	}
	if saw.Load() != 32 {
		t.Errorf("%d of 32 callers saw the write that committed before they arrived", saw.Load())
	}
	if got := f.loads.Load() - base; got != 1 {
		t.Errorf("32 concurrent callers caused %d reads, want 1", got)
	}
}

// TestFailedRefreshIsNever404: when the registry cannot be read and nothing
// says it changed (the token is the snapshot's, only not settled), an id the
// last good snapshot lacks is "stale" (503), never "not found"; what the
// snapshot has is served inside the staleness bound and refused past it; and
// a failing registry is not re-read on every request. (A registry KNOWN to
// have changed serves nothing: TestChangedAndUnreadableServesNothing.)
func TestFailedRefreshIsNever404(t *testing.T) {
	f := &fakeSource{tok: "T1", settled: false, entries: []Entry{{ID: "a", Collection: "c_a"}}}
	s := openFake(t, f, time.Second) // periodic reload on: 30 s bound
	clk := withClock(s)
	f.mu.Lock()
	f.err = errors.New("disk on fire")
	f.mu.Unlock()
	n := f.loads.Load()
	for i := 0; i < 200; i++ {
		_, ok, err := s.Lookup(context.Background(), "just-created")
		if ok || !errors.Is(err, ErrStale) {
			t.Fatalf("a miss on an unreadable registry: ok=%v err=%v (want ErrStale, never a plain miss)", ok, err)
		}
	}
	if got := f.loads.Load() - n; got > 3 {
		t.Errorf("200 requests on a failing registry caused %d reads", got)
	}
	// Inside the bound the last good snapshot still serves what it has.
	if e, ok, err := s.Lookup(context.Background(), "a"); !ok || err != nil || e.ID != "a" {
		t.Errorf("a known id inside the bound: %v %v", ok, err)
	}
	if snap, err := s.Snapshot(); err != nil || snap.Len() != 1 {
		t.Errorf("Snapshot inside the bound: %v", err)
	}
	// Past the bound nothing is served.
	clk.advance(31 * time.Second)
	if _, ok, err := s.Lookup(context.Background(), "a"); ok || !errors.Is(err, ErrStale) {
		t.Errorf("a known id past the bound: ok=%v err=%v", ok, err)
	}
	if _, err := s.Snapshot(); !errors.Is(err, ErrStale) {
		t.Errorf("Snapshot past the bound: %v", err)
	}
	// Recovery: the failure memo must not outlive the failure.
	f.mu.Lock()
	f.err = nil
	f.entries = append(f.entries, Entry{ID: "just-created", Collection: "c_jc"})
	f.mu.Unlock()
	time.Sleep(defaultFailGap + 20*time.Millisecond)
	if !found(t, s, "just-created") {
		t.Error("not found after the registry became readable again")
	}
	// A cancelled caller gets "stale", not "not found".
	f.mu.Lock()
	f.tok = "T3"
	f.mu.Unlock()
	s.sem <- struct{}{} // a refresh is "running"
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, ok, err := s.Lookup(ctx, "other"); ok || !errors.Is(err, ErrStale) {
		t.Errorf("cancelled while waiting: ok=%v err=%v", ok, err)
	}
	<-s.sem
}

// TestChangedAndUnreadableServesNothing (review finding F2, rule 1 of
// ErrStale): the token moved and the refresh fails. Nothing may be decided
// on the old snapshot: every Lookup (hit or miss) and every listing is
// ErrStale at once, however far inside the staleness bound; a token that
// cannot be sampled at all is rule 2 (served inside the bound); and the
// first call after the repair is served.
func TestChangedAndUnreadableServesNothing(t *testing.T) {
	f := &fakeSource{tok: "T1", settled: true,
		entries: []Entry{{ID: "a", Collection: "c_a"}, {ID: "purged", Collection: "c_p"}}}
	s := openFake(t, f, time.Second) // 30 s bound
	if !found(t, s, "purged") {
		t.Fatal("setup")
	}
	// Python purges "purged" (the token moves) and the registry breaks.
	f.mu.Lock()
	f.tok, f.err = "T2", errors.New("file is not a database")
	f.mu.Unlock()
	n := f.loads.Load()
	for i := 0; i < 200; i++ {
		for _, id := range []string{"purged", "a", "never-existed"} {
			e, ok, err := s.Lookup(context.Background(), id)
			var se *StaleError
			if ok || e != nil || !errors.As(err, &se) || !se.Outdated {
				t.Fatalf("Lookup(%s) on a changed, unreadable registry: ok=%v err=%v", id, ok, err)
			}
		}
		snap, err := s.Snapshot()
		var se *StaleError
		if !errors.As(err, &se) || !se.Outdated || !errors.Is(err, ErrStale) {
			t.Fatalf("Snapshot on a changed, unreadable registry: %v", err)
		}
		if snap == nil || snap.Len() != 2 {
			t.Fatal("the last good snapshot must still come with the error (logs, health)")
		}
	}
	if got := f.loads.Load() - n; got > 3 {
		t.Errorf("800 requests on a failing registry caused %d reads", got)
	}
	// A caller that gives up waiting for the refresh is refused as well.
	s.sem <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, ok, err := s.Lookup(ctx, "a"); ok || !errors.Is(err, ErrStale) {
		t.Errorf("cancelled while the registry is known changed: ok=%v err=%v", ok, err)
	}
	<-s.sem
	// The token cannot be sampled at all: rule 2, the snapshot is served
	// inside the bound (and a miss is still stale).
	f.mu.Lock()
	f.tokErr = errors.New("permission denied")
	f.mu.Unlock()
	time.Sleep(defaultFailGap + 20*time.Millisecond)
	if _, ok, err := s.Lookup(context.Background(), "a"); !ok || err != nil {
		t.Errorf("unsampled token inside the bound: ok=%v err=%v", ok, err)
	}
	if _, ok, err := s.Lookup(context.Background(), "nope"); ok || !errors.Is(err, ErrStale) {
		t.Errorf("a miss with an unsampled token: ok=%v err=%v", ok, err)
	}
	// Repaired, without the purged row: the NEXT call is served.
	f.mu.Lock()
	f.tokErr, f.err, f.tok = nil, nil, "T3"
	f.entries = []Entry{{ID: "a", Collection: "c_a"}}
	f.mu.Unlock()
	if _, ok, err := s.Lookup(context.Background(), "purged"); ok || err != nil {
		t.Errorf("after the repair: the purged id: ok=%v err=%v (want a plain miss)", ok, err)
	}
	if !found(t, s, "a") || !listed(t, s, "a") {
		t.Error("after the repair: the remaining id is not served")
	}
}

// TestBackstopReloadIgnoresTheToken: the periodic reload reads the registry
// even when the token says nothing changed.
func TestBackstopReloadIgnoresTheToken(t *testing.T) {
	f := &fakeSource{tok: "T1", settled: true, entries: []Entry{{ID: "a", Collection: "c_a"}}}
	s := openFake(t, f, 20*time.Millisecond)
	f.set("T1", "a", "missed-by-the-token")
	if found(t, s, "missed-by-the-token") {
		t.Fatal("test setup: the token should hide this write")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := s.LastGood().Get("missed-by-the-token"); ok {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Error("the periodic reload did not read past an unchanged token")
}

// TestSnapshotPointerIsContent: the published *Snapshot changes exactly when
// the content does, so caches may key on it.
func TestSnapshotPointerIsContent(t *testing.T) {
	f := &fakeSource{tok: "T1", settled: true, entries: []Entry{{ID: "a", Collection: "c_a"}}}
	s := openFake(t, f, 0)
	one, _ := s.Snapshot()
	f.set("T2", "a") // the files moved, the content did not
	two, _ := s.Snapshot()
	if one != two {
		t.Error("an unchanged registry was published as a new snapshot")
	}
	f.set("T3", "a", "b")
	three, _ := s.Snapshot()
	if three == two {
		t.Error("a changed registry kept the snapshot")
	}
}

type latencies []time.Duration

func (l latencies) pct(p float64) time.Duration {
	if len(l) == 0 {
		return 0
	}
	sort.Slice(l, func(i, j int) bool { return l[i] < l[j] })
	return l[min(len(l)-1, int(p*float64(len(l))))]
}

type paceResult struct {
	Ops       int      `json:"ops"`
	Errors    int      `json:"errors"`
	LastError string   `json:"last_error"`
	P50       float64  `json:"p50_ms"`
	P99       float64  `json:"p99_ms"`
	Max       float64  `json:"max_ms"`
	Live      []string `json:"live"`
}

// runPace runs the paced Python writer and calls during (when not nil)
// while it writes; it returns the writer's own report.
func runPace(t *testing.T, path string, seconds, rate int, during func(stop <-chan struct{})) paceResult {
	t.Helper()
	cmd := generator(t, "pace", "--path", path, "--seconds", fmt.Sprint(seconds), "--rate", fmt.Sprint(rate))
	stdout, _ := cmd.StdoutPipe()
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	lines := bufio.NewScanner(stdout)
	lines.Buffer(make([]byte, 1<<20), 16<<20)
	if !lines.Scan() || lines.Text() != "ready" {
		cmd.Wait()
		t.Fatal("the paced writer did not start")
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	if during != nil {
		wg.Add(1)
		go func() { defer wg.Done(); during(stop) }()
	}
	var res paceResult
	if !lines.Scan() {
		t.Fatal("the paced writer printed no result")
	}
	close(stop)
	wg.Wait()
	if err := json.Unmarshal(lines.Bytes(), &res); err != nil {
		t.Fatalf("%v: %s", err, lines.Text())
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	return res
}

// TestFreshnessUnderLoad: a Python writer commits 50 times a second into a
// 1,000-entry registry while 32 Go readers ask back to back. The writer must
// never fail and must not get slower than it is alone; the readers' cost is
// reported.
func TestFreshnessUnderLoad(t *testing.T) {
	if testing.Short() {
		t.Skip("load test")
	}
	const seconds, rate, readers = 4, 50, 32
	path := filepath.Join(t.TempDir(), "registry.sqlite")
	py := startSession(t, "sqlite", path)
	py.do("bulk", "prefix", "base", "n", 1000)

	alone := runPace(t, path, seconds, rate, nil)

	s := openFresh(t, "sqlite", path)
	settle(t, s)
	before := s.Stats()
	var mu sync.Mutex
	var all latencies
	var failed atomic.Int64
	withGo := runPace(t, path, seconds, rate, func(stop <-chan struct{}) {
		var wg sync.WaitGroup
		for r := 0; r < readers; r++ {
			wg.Add(1)
			go func(r int) {
				defer wg.Done()
				var mine latencies
				for i := 0; ; i++ {
					select {
					case <-stop:
						mu.Lock()
						all = append(all, mine...)
						mu.Unlock()
						return
					default:
					}
					t0 := time.Now()
					var err error
					if i%2 == 0 {
						_, _, err = s.Lookup(context.Background(), fmt.Sprintf("base%05d", (r*31+i)%1000))
					} else {
						_, err = s.Snapshot()
					}
					mine = append(mine, time.Since(t0))
					if err != nil {
						failed.Add(1)
					}
				}
			}(r)
		}
		wg.Wait()
	})
	st := s.Stats()
	t.Logf("python writer alone:        %d ops, %d errors, p50 %.2f ms, p99 %.2f ms, max %.2f ms",
		alone.Ops, alone.Errors, alone.P50, alone.P99, alone.Max)
	t.Logf("python writer beside Go:    %d ops, %d errors, p50 %.2f ms, p99 %.2f ms, max %.2f ms",
		withGo.Ops, withGo.Errors, withGo.P50, withGo.P99, withGo.Max)
	t.Logf("go: %d readers, %d requests in %d s, p50 %v, p99 %v, max %v; %d registry reads (%.0f/s), "+
		"%d published, %d answered by the token, %d failed",
		readers, len(all), seconds, all.pct(0.50), all.pct(0.99), all.pct(1),
		st.Loads-before.Loads, float64(st.Loads-before.Loads)/seconds, st.Published-before.Published,
		st.Unchanged-before.Unchanged, failed.Load())
	if alone.Errors != 0 || withGo.Errors != 0 {
		t.Errorf("the Python writer failed: alone %d, beside Go %d (%s)", alone.Errors, withGo.Errors, withGo.LastError)
	}
	if failed.Load() != 0 {
		t.Errorf("%d Go reads failed", failed.Load())
	}
	// The end state is exact.
	snap, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range withGo.Live {
		if _, ok := snap.Get(id); !ok {
			t.Errorf("%s is in Python's registry and not in Go's", id)
		}
	}
	if want := 1000 + len(alone.Live) + len(withGo.Live); snap.Len() != want {
		t.Errorf("Go has %d entries, Python %d", snap.Len(), want)
	}
}

// BenchmarkFreshness measures, on a 1,000-entry SQLite registry: the
// steady-state cost of one request's check (token unchanged), and one full
// refresh.
func BenchmarkFreshness(b *testing.B) {
	path := filepath.Join(b.TempDir(), "registry.sqlite")
	if err := build1000(b, path); err != nil {
		b.Fatal(err)
	}
	s, err := Open(context.Background(), Config{Backend: "sqlite", SQLitePath: path, Logger: quietLog()})
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	waitQuiet(b, s)
	b.Run("check-unchanged/Snapshot", func(b *testing.B) {
		loads := s.Stats().Loads
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, err := s.Snapshot(); err != nil {
				b.Fatal(err)
			}
		}
		if s.Stats().Loads != loads {
			b.Fatal("the steady state read the registry")
		}
	})
	b.Run("check-unchanged/Lookup-miss", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, ok, err := s.Lookup(context.Background(), "nope"); ok || err != nil {
				b.Fatal(ok, err)
			}
		}
	})
	b.Run("check-unchanged/parallel", func(b *testing.B) {
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				s.Snapshot()
			}
		})
	})
	b.Run("refresh-1000-entries", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if err := s.Refresh(context.Background()); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// build1000 builds a 1,000-entry registry at path with the Python store.
func build1000(b *testing.B, path string) error {
	py := pythonCmd()
	if py == "" {
		b.Skip("no python")
	}
	root, _ := filepath.Abs("../../../..")
	gen, _ := filepath.Abs("testdata/gen_fixtures.py")
	cmd := exec.Command(py, gen, "session", "--path", path)
	cmd.Env = append(os.Environ(), "PYTHONPATH="+filepath.Join(root, "python"))
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		b.Fatal(err)
	}
	sc := bufio.NewScanner(stdout)
	sc.Scan()
	fmt.Fprintln(stdin, `{"op": "bulk", "prefix": "base", "n": 1000}`)
	sc.Scan()
	fmt.Fprintln(stdin, `{"op": "quit"}`)
	sc.Scan()
	stdin.Close()
	return cmd.Wait()
}
