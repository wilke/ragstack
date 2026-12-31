package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/tenantapi/registry"
)

// fakeRegistry is a Lookup over a map, counting reads.
type fakeRegistry struct {
	mu      sync.Mutex
	entries map[string]registry.Entry
	err     error
	reads   int
}

func (f *fakeRegistry) lookup(_ context.Context, id string) (*registry.Entry, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if f.err != nil {
		return nil, false, f.err
	}
	e, ok := f.entries[id]
	if !ok {
		return nil, false, nil
	}
	return &e, true, nil
}

func (f *fakeRegistry) set(id, state, reason string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.entries == nil {
		f.entries = map[string]registry.Entry{}
	}
	f.entries[id] = registry.Entry{ID: id, State: state, StateReason: reason}
}

func gateFor(f *fakeRegistry, tr *Tracker, c *clock) *Gate {
	return NewGate(GateConfig{Lookup: f.lookup, Tracker: tr, CacheTTL: 5 * time.Second,
		RetryAfter: 30, Now: c.Now})
}

func TestGateStateTable(t *testing.T) {
	const dormantKey = "its stores were evicted and only its Workspace archive remains; " +
		"a BV-BRC user (bearer) token is required to restore it — retry with one"
	const dormantBearer = "its stores were evicted and this server has no restore workflow configured"
	cases := []struct {
		state, reason string
		bearer        bool
		allow         bool
		status, retry int
		detail        string
	}{
		{state: "active", allow: true},
		{state: "archiving", allow: true},
		{state: "purging", allow: true}, // unknown: as active
		{state: "", allow: true},
		{state: "dormant", status: 503, retry: 30, detail: "collection 'c' is dormant: " + dormantKey},
		{state: "dormant", bearer: true, status: 503, retry: 30, detail: "collection 'c' is dormant: " + dormantBearer},
		{state: "restoring", status: 503, retry: 30, detail: "collection 'c' is restoring: a restore is in progress; retry shortly"},
		{state: "restoring", bearer: true, status: 503, retry: 30, detail: "collection 'c' is restoring: a restore is in progress; retry shortly"},
		{state: "lost", status: 409, detail: "collection 'c' is lost: its archive could not be restored; " +
			"repair the Workspace archive and POST /v1/collections/c/restore"},
		{state: "lost", reason: "sha mismatch", bearer: true, status: 409, detail: "collection 'c' is lost: its archive " +
			"could not be restored (sha mismatch); repair the Workspace archive and POST /v1/collections/c/restore"},
	}
	for _, c := range cases {
		t.Run(fmt.Sprintf("%s/bearer=%v", c.state, c.bearer), func(t *testing.T) {
			f := &fakeRegistry{}
			f.set("c", c.state, c.reason)
			tr := NewTracker(TrackerConfig{Logger: quietLog()})
			g := gateFor(f, tr, newClock(time.Unix(1000, 0)))
			d, err := g.Check(context.Background(), "c", c.bearer)
			if err != nil {
				t.Fatal(err)
			}
			if d.Allow != c.allow || d.Status != c.status || d.Detail != c.detail || d.RetryAfter != c.retry ||
				!d.Tracked || d.State != c.state {
				t.Errorf("decision %+v, want %+v", d, c)
			}
			if got := tr.Stats().Pending == 1; got != c.allow {
				t.Errorf("touched = %v, want %v (a refusal must not touch)", got, c.allow)
			}
			h := d.Header()
			if c.retry > 0 && h.Get("Retry-After") != "30" || c.retry == 0 && h != nil {
				t.Errorf("headers %v", h)
			}
		})
	}
}

func TestGateUntrackedIDPassesUntouched(t *testing.T) {
	f := &fakeRegistry{}
	tr := NewTracker(TrackerConfig{Logger: quietLog()})
	g := gateFor(f, tr, newClock(time.Unix(1000, 0)))
	d, err := g.Check(context.Background(), "default", false)
	if err != nil || !d.Allow || d.Tracked || d.State != "" || d.Header() != nil {
		t.Errorf("decision %+v %v", d, err)
	}
	if s := tr.Stats(); s.Touched != 0 || s.Pending != 0 {
		t.Errorf("untracked id touched: %+v", s)
	}
}

func TestGateRetryAfterFloor(t *testing.T) {
	f := &fakeRegistry{}
	f.set("c", "restoring", "")
	g := NewGate(GateConfig{Lookup: f.lookup, RetryAfter: 0})
	if d, _ := g.Check(context.Background(), "c", false); d.RetryAfter != 1 {
		t.Errorf("Retry-After %d, want max(1, 0) = 1", d.RetryAfter)
	}
}

// TestGateCache: one registry read per id per 5 s on the injected clock,
// misses included; a state change is seen once the entry expires; a
// refusal served from the cache still does not touch.
func TestGateCache(t *testing.T) {
	ctx := context.Background()
	f := &fakeRegistry{}
	f.set("c", "active", "")
	c := newClock(time.Unix(1000, 0))
	tr := NewTracker(TrackerConfig{Logger: quietLog(), Now: c.Now})
	g := gateFor(f, tr, c)
	for i := 0; i < 50; i++ {
		if d, _ := g.Check(ctx, "c", false); !d.Allow {
			t.Fatal("active refused")
		}
		g.Check(ctx, "nope", false)
	}
	if f.reads != 2 || g.Reads() != 2 {
		t.Fatalf("%d registry reads for 100 checks, want 2", f.reads)
	}
	if tr.Stats().Touched != 50 {
		t.Errorf("touched %d, want 50 (every allowed request counts)", tr.Stats().Touched)
	}
	f.set("c", "dormant", "evicted")
	f.set("nope", "active", "")
	c.Add(4999 * time.Millisecond)
	if d, _ := g.Check(ctx, "c", false); !d.Allow {
		t.Error("the cached state must hold until the TTL")
	}
	if d, _ := g.Check(ctx, "nope", false); d.Tracked {
		t.Error("the cached miss must hold until the TTL")
	}
	c.Add(time.Millisecond) // now == expiry: Python's `now < expiry` is false
	before := tr.Stats().Touched
	d, _ := g.Check(ctx, "c", false)
	if d.Allow || d.Status != 503 {
		t.Errorf("after expiry: %+v", d)
	}
	if d, _ := g.Check(ctx, "nope", false); !d.Tracked || !d.Allow {
		t.Errorf("after expiry the new row is seen: %+v", d)
	}
	if f.reads != 4 {
		t.Errorf("%d reads, want 4", f.reads)
	}
	for i := 0; i < 10; i++ {
		g.Check(ctx, "c", false)
	}
	if got := tr.Stats().Touched - before; got != 1 { // only "nope"
		t.Errorf("%d touches after the collection went dormant, want 1", got)
	}
	// Invalidate forces a read.
	f.set("c", "active", "")
	g.Invalidate("c")
	if d, _ := g.Check(ctx, "c", false); !d.Allow {
		t.Error("Invalidate did not drop the entry")
	}
}

func TestGateCacheDisabled(t *testing.T) {
	f := &fakeRegistry{}
	f.set("c", "active", "")
	g := NewGate(GateConfig{Lookup: f.lookup, CacheTTL: 0})
	for i := 0; i < 3; i++ {
		g.Check(context.Background(), "c", false)
	}
	if f.reads != 3 {
		t.Errorf("%d reads with the cache off, want 3", f.reads)
	}
}

// TestGateStaleRegistry: a stale registry is an error (handler: 503), is not
// cached, and does not touch.
func TestGateStaleRegistry(t *testing.T) {
	f := &fakeRegistry{err: &registry.StaleError{Source: "x"}}
	f.set("c", "active", "")
	tr := NewTracker(TrackerConfig{Logger: quietLog()})
	c := newClock(time.Unix(1000, 0))
	g := gateFor(f, tr, c)
	d, err := g.Check(context.Background(), "c", false)
	if !errors.Is(err, registry.ErrStale) || d.Allow {
		t.Fatalf("%+v %v", d, err)
	}
	if tr.Stats().Touched != 0 {
		t.Error("touched on a stale registry")
	}
	f.mu.Lock()
	f.err = nil
	f.mu.Unlock()
	if d, err := g.Check(context.Background(), "c", false); err != nil || !d.Allow {
		t.Errorf("the failure was cached: %+v %v", d, err)
	}
}

func TestGateCacheIsBounded(t *testing.T) {
	f := &fakeRegistry{}
	c := newClock(time.Unix(1000, 0))
	g := NewGate(GateConfig{Lookup: f.lookup, CacheTTL: 5 * time.Second, Now: c.Now, MaxCache: 64})
	for i := 0; i < 10000; i++ {
		g.Check(context.Background(), fmt.Sprintf("unknown-%d", i), false)
		if i%100 == 0 {
			c.Add(time.Second)
		}
	}
	g.mu.Lock()
	n := len(g.cache)
	g.mu.Unlock()
	if n > 64 {
		t.Errorf("cache holds %d entries, bound 64", n)
	}
}

func TestGateConcurrent(t *testing.T) {
	f := &fakeRegistry{}
	f.set("a", "active", "")
	f.set("d", "dormant", "")
	tr := NewTracker(TrackerConfig{Logger: quietLog()})
	g := NewGate(GateConfig{Lookup: f.lookup, Tracker: tr, CacheTTL: time.Millisecond, RetryAfter: 30})
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 2000; j++ {
				if d, _ := g.Check(context.Background(), "a", false); !d.Allow {
					t.Error("active refused")
				}
				if d, _ := g.Check(context.Background(), "d", true); d.Allow {
					t.Error("dormant allowed")
				}
				if j%500 == 0 {
					g.Invalidate("")
				}
			}
		}()
	}
	wg.Wait()
	if p := tr.Pending(); len(p) != 1 || p[0].ID != "a" {
		t.Errorf("pending %v, want only a", p)
	}
}

// ---- parity with Python's gate --------------------------------------------

type gateCase struct {
	ID          string  `json:"id"`
	Bearer      bool    `json:"bearer"`
	Status      int     `json:"status"`
	Detail      string  `json:"detail"`
	RetryAfter  int     `json:"retry_after"`
	Touched     bool    `json:"touched"`
	StoredState *string `json:"stored_state"`
	PythonWrote bool    `json:"python_wrote"`
	StateAfter  *string `json:"state_after"`
}

// checkGateFixtures runs the Go gate over the registry file Python wrote
// (read by the real registry reader) and compares each answer with what
// Python's LifecycleGate.enforce answered for the same row and caller.
func checkGateFixtures(t *testing.T, dir string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "gate_table.json"))
	if err != nil {
		t.Fatal(err)
	}
	var table struct {
		RetryAfter int        `json:"retry_after"`
		Cases      []gateCase `json:"cases"`
	}
	if err := json.Unmarshal(raw, &table); err != nil {
		t.Fatal(err)
	}
	db := copyDB(t, filepath.Join(dir, "gate.db"))
	before := readRows(t, db)
	store, err := registry.Open(context.Background(), registry.Config{Backend: "sqlite", SQLitePath: db, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	states := map[string]bool{}
	for _, c := range table.Cases {
		if c.StoredState != nil {
			states[*c.StoredState] = true
		}
		tr := NewTracker(TrackerConfig{Logger: quietLog()})
		g := NewGate(GateConfig{Lookup: store.Lookup, Tracker: tr, RetryAfter: table.RetryAfter})
		d, err := g.Check(context.Background(), c.ID, c.Bearer)
		if err != nil {
			t.Fatal(err)
		}
		name := fmt.Sprintf("%s/bearer=%v", c.ID, c.Bearer)
		touched := tr.Stats().Pending > 0
		if c.PythonWrote {
			// The one documented difference: Python's watchdog WRITES an
			// orphaned `restoring` row back to dormant and answers as dormant;
			// Go never writes and keeps answering `restoring`.
			want := "collection " + pyRepr(c.ID) + " is restoring: a restore is in progress; retry shortly"
			if d.Allow || d.Status != 503 || d.Detail != want || d.RetryAfter != table.RetryAfter || touched {
				t.Errorf("%s: %+v, want the restoring 503", name, d)
			}
			if c.Status != 503 || c.StateAfter == nil || *c.StateAfter != "dormant" {
				t.Errorf("%s: the fixture no longer shows Python's watchdog write: %+v", name, c)
			}
			continue
		}
		if d.Allow != (c.Status == 0) || d.Status != c.Status || d.Detail != c.Detail ||
			d.RetryAfter != c.RetryAfter || touched != c.Touched {
			t.Errorf("%s: go %+v touched=%v, python %+v", name, d, touched, c)
		}
	}
	for _, s := range []string{"active", "archiving", "dormant", "restoring", "lost", "purging", ""} {
		if !states[s] {
			t.Errorf("the fixture has no row in state %q", s)
		}
	}
	if len(table.Cases) < 22 {
		t.Errorf("only %d cases", len(table.Cases))
	}
	diffOnly(t, before, readRows(t, db)) // the gate wrote nothing
}

func TestGateParityWithPythonFixtures(t *testing.T) { checkGateFixtures(t, committedFixtures) }

// TestParityFixturesFresh regenerates every fixture with the Python at hand
// and runs the same checks, so a change in Python's gate, store or stamp
// format fails here before the committed copy is refreshed.
func TestParityFixturesFresh(t *testing.T) {
	dir := t.TempDir()
	cmd := generator(t, "fixtures", dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("gen_lifecycle.py fixtures: %v\n%s", err, out)
	}
	checkGateFixtures(t, dir)
	checkStamps(t, loadStamps(t, dir))
	// The committed copy must still say what Python says today.
	for _, name := range []string{"gate_table.json", "stamps.json"} {
		fresh, _ := os.ReadFile(filepath.Join(dir, name))
		committed, _ := os.ReadFile(filepath.Join(committedFixtures, name))
		if string(fresh) != string(committed) {
			t.Errorf("%s: the committed fixture differs from what Python generates now; rerun "+
				"testdata/gen_lifecycle.py fixtures testdata/fixtures", name)
		}
	}
}
