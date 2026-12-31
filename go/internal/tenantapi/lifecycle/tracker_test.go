package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeWriter records batches; fail makes it refuse; block, when set, is
// waited on inside WriteTouches.
type fakeWriter struct {
	mu      sync.Mutex
	batches [][]Touch
	fail    error
	block   chan struct{}
	entered chan struct{}
}

func (w *fakeWriter) WriteTouches(ctx context.Context, batch []Touch) (int, error) {
	if w.entered != nil {
		w.entered <- struct{}{}
	}
	if w.block != nil {
		<-w.block
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.fail != nil {
		return 0, w.fail
	}
	w.batches = append(w.batches, append([]Touch(nil), batch...))
	return len(batch), nil
}

func (w *fakeWriter) calls() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.batches)
}

func TestTrackerTouchAndFlush(t *testing.T) {
	c := newClock(time.Unix(2000, 0))
	w := &fakeWriter{}
	tr := NewTracker(TrackerConfig{Writer: w, Now: c.Now, Logger: quietLog()})
	tr.Touch("")
	tr.Touch("default") // the pointer's name is never a row
	tr.Touch("a")
	c.Add(time.Second)
	tr.Touch("b")
	c.Add(time.Second)
	tr.Touch("a")
	if s := tr.Stats(); s.Touched != 3 || s.Pending != 2 || !s.WritesEnabled {
		t.Fatalf("%+v", s)
	}
	n, err := tr.Flush(context.Background())
	if err != nil || n != 2 {
		t.Fatal(n, err)
	}
	// ONE writer call; each id with the time of its LAST touch, oldest first.
	want := []Touch{{"b", time.Unix(2001, 0)}, {"a", time.Unix(2002, 0)}}
	if len(w.batches) != 1 || len(w.batches[0]) != 2 || w.batches[0][0] != want[0] || w.batches[0][1] != want[1] {
		t.Errorf("batches %v, want [%v]", w.batches, want)
	}
	if s := tr.Stats(); s.Pending != 0 || s.Flushes != 1 || s.FlushedIDs != 2 || s.RowsWritten != 2 {
		t.Errorf("%+v", s)
	}
	if n, err := tr.Flush(context.Background()); n != 0 || err != nil || w.calls() != 1 {
		t.Error("an empty flush must not call the writer")
	}
}

// TestTrackerClockStepBack: a wall clock stepping backwards never lowers a
// pending stamp.
func TestTrackerClockStepBack(t *testing.T) {
	c := newClock(time.Unix(2000, 0))
	tr := NewTracker(TrackerConfig{Now: c.Now, Logger: quietLog()})
	tr.Touch("a")
	c.Set(time.Unix(1000, 0))
	tr.Touch("a")
	if p := tr.Pending(); !p[0].At.Equal(time.Unix(2000, 0)) {
		t.Errorf("pending %v", p)
	}
}

// TestTrackerFailedFlushKeepsTouches: a failed flush writes nothing, keeps
// every touch, logs one warning, and the next flush delivers them.
func TestTrackerFailedFlushKeepsTouches(t *testing.T) {
	var logged strings.Builder
	c := newClock(time.Unix(2000, 0))
	w := &fakeWriter{fail: errors.New("registry locked")}
	tr := NewTracker(TrackerConfig{Writer: w, Now: c.Now, Logger: testLogger(&logged)})
	tr.Touch("a")
	tr.Touch("b")
	for i := 0; i < 3; i++ {
		if n, err := tr.Flush(context.Background()); n != 0 || err == nil {
			t.Fatal(n, err)
		}
	}
	if s := tr.Stats(); s.Pending != 2 || s.FlushFailures != 3 || s.Flushes != 0 || s.LastError != "registry locked" {
		t.Fatalf("%+v", s)
	}
	if got := strings.Count(logged.String(), "flush skipped"); got != 3 {
		t.Errorf("%d warnings for 3 failed flushes, want one each", got)
	}
	w.mu.Lock()
	w.fail = nil
	w.mu.Unlock()
	if n, err := tr.Flush(context.Background()); n != 2 || err != nil {
		t.Fatal(n, err)
	}
	if s := tr.Stats(); s.Pending != 0 || s.LastError != "" {
		t.Errorf("%+v", s)
	}
	if got := w.batches[0]; !got[0].At.Equal(time.Unix(2000, 0)) {
		t.Errorf("a retried touch keeps its own time, got %v", got)
	}
}

// TestTrackerBound: at MaxPending a new id drops the OLDEST touch and counts
// it; Touch never blocks and the map never grows past the bound, even when
// every flush fails forever.
func TestTrackerBound(t *testing.T) {
	c := newClock(time.Unix(2000, 0))
	w := &fakeWriter{fail: errors.New("down")}
	tr := NewTracker(TrackerConfig{Writer: w, Now: c.Now, MaxPending: 8, Logger: quietLog()})
	for i := 0; i < 100; i++ {
		tr.Touch(fmt.Sprintf("c%03d", i))
		c.Add(time.Second)
		if i%10 == 0 {
			tr.Flush(context.Background())
		}
	}
	s := tr.Stats()
	if s.Pending != 8 || s.Dropped != 92 || s.Touched != 100 {
		t.Fatalf("%+v", s)
	}
	p := tr.Pending()
	if p[0].ID != "c092" || p[7].ID != "c099" {
		t.Errorf("kept %v, want the 8 newest", p)
	}
	tr.Touch("c095") // a known id at the bound drops nothing
	if tr.Stats().Dropped != 92 {
		t.Error("re-touch at the bound dropped an entry")
	}
}

func TestTrackerBatchBound(t *testing.T) {
	c := newClock(time.Unix(2000, 0))
	w := &fakeWriter{}
	tr := NewTracker(TrackerConfig{Writer: w, Now: c.Now, MaxBatch: 10, Logger: quietLog()})
	for i := 0; i < 35; i++ {
		tr.Touch(fmt.Sprintf("c%03d", i))
		c.Add(time.Second)
	}
	if n, _ := tr.Flush(context.Background()); n != 10 || tr.Stats().Pending != 25 {
		t.Fatalf("first flush %d, pending %d", n, tr.Stats().Pending)
	}
	if got := w.batches[0]; got[0].ID != "c000" || got[9].ID != "c009" {
		t.Errorf("first batch %v, want the 10 oldest", got)
	}
	if err := tr.FlushAll(context.Background()); err != nil || tr.Stats().Pending != 0 || w.calls() != 4 {
		t.Errorf("FlushAll: %v pending=%d calls=%d", err, tr.Stats().Pending, w.calls())
	}
}

// TestTrackerTouchDuringFlush: Touch does not wait for a flush in progress,
// and a touch made while the batch is being written stays pending.
func TestTrackerTouchDuringFlush(t *testing.T) {
	c := newClock(time.Unix(2000, 0))
	w := &fakeWriter{block: make(chan struct{}), entered: make(chan struct{}, 1)}
	tr := NewTracker(TrackerConfig{Writer: w, Now: c.Now, Logger: quietLog()})
	tr.Touch("a")
	tr.Touch("b")
	done := make(chan struct{})
	go func() {
		tr.Flush(context.Background())
		close(done)
	}()
	<-w.entered // the writer is inside its transaction
	c.Add(time.Second)
	touched := make(chan struct{})
	go func() {
		for i := 0; i < 1000; i++ {
			tr.Touch("a")
			tr.Touch("z")
			tr.Stats()
		}
		close(touched)
	}()
	select {
	case <-touched:
	case <-time.After(5 * time.Second):
		t.Fatal("Touch blocked behind a flush")
	}
	close(w.block)
	<-done
	p := tr.Pending()
	if len(p) != 2 || p[0].ID != "a" || p[1].ID != "z" || !p[0].At.Equal(time.Unix(2001, 0)) {
		t.Errorf("pending after the flush %v, want the newer a and z", p)
	}
}

// TestTrackerWithoutWriter: with writes off the tracker counts, exposes the
// pending touches (bounded) and Flush does nothing.
func TestTrackerWithoutWriter(t *testing.T) {
	tr := NewTracker(TrackerConfig{MaxPending: 4, Logger: quietLog()})
	for i := 0; i < 10; i++ {
		tr.Touch(fmt.Sprintf("c%d", i))
	}
	if n, err := tr.Flush(context.Background()); n != 0 || err != nil {
		t.Fatal(n, err)
	}
	if err := tr.FlushAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s := tr.Stats(); s.WritesEnabled || s.Touched != 10 || s.Pending != 4 || s.Flushes != 0 || s.FlushFailures != 0 {
		t.Errorf("%+v", s)
	}
}

// TestTrackerRun: periodic flushes, and one more at shutdown.
func TestTrackerRun(t *testing.T) {
	w := &fakeWriter{}
	tr := NewTracker(TrackerConfig{Writer: w, Interval: 50 * time.Millisecond, Logger: quietLog()})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		tr.Run(ctx)
		close(done)
	}()
	tr.Touch("a")
	deadline := time.Now().Add(5 * time.Second)
	for w.calls() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no periodic flush")
		}
		time.Sleep(5 * time.Millisecond)
	}
	tr.Touch("b")
	cancel()
	<-done
	if tr.Stats().Pending != 0 {
		t.Errorf("shutdown left %d pending", tr.Stats().Pending)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	last := w.batches[len(w.batches)-1]
	if last[len(last)-1].ID != "b" {
		t.Errorf("the shutdown flush did not deliver b: %v", w.batches)
	}
}

func TestTrackerConcurrentTouch(t *testing.T) {
	w := &fakeWriter{}
	tr := NewTracker(TrackerConfig{Writer: w, MaxPending: 16, Logger: quietLog()})
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 2000; i++ {
				tr.Touch(fmt.Sprintf("c%d", (g*7+i)%40))
				if i%200 == 0 {
					tr.Flush(context.Background())
				}
			}
		}(g)
	}
	wg.Wait()
	if s := tr.Stats(); s.Touched != 16000 || s.Pending > 16 {
		t.Errorf("%+v", s)
	}
}
