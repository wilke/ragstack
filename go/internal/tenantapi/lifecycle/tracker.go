package lifecycle

import (
	"context"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/ragstack/ragstack/internal/tenantapi/registry"
)

// Touch is one pending stamp: collection ID was last served at At.
type Touch struct {
	ID string
	At time.Time
}

// Writer persists a batch of touches in ONE transaction. It returns how many
// rows it changed; an error means nothing was written.
type Writer interface {
	WriteTouches(ctx context.Context, batch []Touch) (rows int, err error)
}

// Defaults of TrackerConfig.
const (
	DefaultMaxPending   = 4096
	DefaultMaxBatch     = 500
	DefaultFlushTimeout = 15 * time.Second
)

// TrackerConfig parameterises a Tracker.
type TrackerConfig struct {
	// Writer persists flushes. nil: the tracker counts and keeps the pending
	// touches (bounded) but never writes anything anywhere.
	Writer Writer
	// Interval is COLLECTION_ACCESS_FLUSH_SECONDS (60 s); below 50 ms it is
	// 50 ms (collection_store.py:643).
	Interval time.Duration
	// MaxPending bounds the pending map. A touch of a new id at the bound
	// drops the OLDEST pending touch (counted in Stats.Dropped).
	MaxPending int
	// MaxBatch bounds the ids written by one flush (one transaction).
	MaxBatch int
	// FlushTimeout is the deadline of one flush's statements. The wait for
	// the registry's write lock is bounded separately, by BusyTimeout (10 s):
	// the driver does not interrupt a busy wait when the context ends.
	FlushTimeout time.Duration
	// Now is the wall clock the stamps come from. nil = time.Now.
	Now    func() time.Time
	Logger *slog.Logger
}

// Stats is a snapshot of the tracker's counters.
type Stats struct {
	WritesEnabled bool   // a Writer is configured
	Touched       uint64 // Touch calls recorded
	Pending       int    // ids waiting for a flush
	Dropped       uint64 // pending touches dropped at the MaxPending bound
	Flushes       uint64 // flushes that committed
	FlushFailures uint64 // flushes skipped on an error (touches kept)
	FlushedIDs    uint64 // ids handed to committed flushes
	RowsWritten   uint64 // rows those flushes changed
	LastError     string // the most recent flush failure; "" after a success
}

// Tracker batches last-access touches (collection_store.py AccessTracker).
// Safe for concurrent use.
type Tracker struct {
	writer   Writer
	interval time.Duration
	max      int
	batch    int
	timeout  time.Duration
	now      func() time.Time
	log      *slog.Logger

	mu      sync.Mutex // guards pending and stats; never held across I/O
	pending map[string]time.Time
	stats   Stats

	flushMu sync.Mutex // one flush at a time
}

// NewTracker builds a tracker.
func NewTracker(c TrackerConfig) *Tracker {
	t := &Tracker{writer: c.Writer, interval: c.Interval, max: c.MaxPending, batch: c.MaxBatch,
		timeout: c.FlushTimeout, now: c.Now, log: c.Logger, pending: map[string]time.Time{}}
	if t.interval < 50*time.Millisecond {
		t.interval = 50 * time.Millisecond
	}
	if t.max <= 0 {
		t.max = DefaultMaxPending
	}
	if t.batch <= 0 {
		t.batch = DefaultMaxBatch
	}
	if t.timeout <= 0 {
		t.timeout = DefaultFlushTimeout
	}
	if t.now == nil {
		t.now = time.Now
	}
	if t.log == nil {
		t.log = slog.Default()
	}
	t.stats.WritesEnabled = t.writer != nil
	return t
}

// Touch records that id was served now. No I/O; it never blocks on a flush.
// "" and the default pointer's name are ignored (neither is a registry row).
func (t *Tracker) Touch(id string) {
	if id == "" || id == registry.ReservedID {
		return
	}
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stats.Touched++
	if prev, ok := t.pending[id]; ok {
		if now.After(prev) { // a clock step backwards never lowers a stamp
			t.pending[id] = now
		}
		return
	}
	if len(t.pending) >= t.max {
		oldest, first := "", true
		var at time.Time
		for k, v := range t.pending {
			if first || v.Before(at) || (v.Equal(at) && k < oldest) {
				oldest, at, first = k, v, false
			}
		}
		delete(t.pending, oldest)
		t.stats.Dropped++
	}
	t.pending[id] = now
}

// Stats returns the counters.
func (t *Tracker) Stats() Stats {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.stats
	s.Pending = len(t.pending)
	return s
}

// Pending returns the pending touches, oldest first.
func (t *Tracker) Pending() []Touch {
	t.mu.Lock()
	out := make([]Touch, 0, len(t.pending))
	for id, at := range t.pending {
		out = append(out, Touch{ID: id, At: at})
	}
	t.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if !out[i].At.Equal(out[j].At) {
			return out[i].At.Before(out[j].At)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// Flush writes up to MaxBatch pending touches (oldest first) in one
// transaction and returns how many ids it handed to the writer. On an error
// nothing was written and every touch stays pending; the error is logged
// once here and is otherwise only informational: it must never fail a
// request. With no Writer it does nothing.
func (t *Tracker) Flush(ctx context.Context) (int, error) {
	if t.writer == nil {
		return 0, nil
	}
	t.flushMu.Lock()
	defer t.flushMu.Unlock()
	batch := t.Pending()
	if len(batch) == 0 {
		return 0, nil
	}
	if len(batch) > t.batch {
		batch = batch[:t.batch]
	}
	ctx, cancel := context.WithTimeout(ctx, t.timeout)
	rows, err := t.writer.WriteTouches(ctx, batch)
	cancel()
	t.mu.Lock()
	if err != nil {
		t.stats.FlushFailures++
		t.stats.LastError = err.Error()
		pending := len(t.pending)
		t.mu.Unlock()
		t.log.Warn("collection access tracker: flush skipped, nothing written; touches kept "+
			"for the next flush", "ids", len(batch), "pending", pending, "err", err.Error())
		return 0, err
	}
	for _, b := range batch {
		// A touch newer than the one written stays pending.
		if at, ok := t.pending[b.ID]; ok && at.Equal(b.At) {
			delete(t.pending, b.ID)
		}
	}
	t.stats.Flushes++
	t.stats.FlushedIDs += uint64(len(batch))
	t.stats.RowsWritten += uint64(rows)
	t.stats.LastError = ""
	t.mu.Unlock()
	return len(batch), nil
}

// FlushAll flushes batch after batch until nothing is pending, a flush fails
// or ctx ends. For shutdown.
func (t *Tracker) FlushAll(ctx context.Context) error {
	for i := 0; i <= t.max/t.batch+1; i++ {
		n, err := t.Flush(ctx)
		if err != nil {
			return err
		}
		if n == 0 || ctx.Err() != nil {
			break
		}
	}
	return ctx.Err()
}

// Run flushes every Interval until ctx ends, then flushes what is still
// pending (graceful shutdown; bounded by FlushTimeout per batch). It returns
// after that last flush.
func (t *Tracker) Run(ctx context.Context) {
	tick := time.NewTicker(t.interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			_ = t.FlushAll(context.WithoutCancel(ctx))
			return
		case <-tick.C:
			_, _ = t.Flush(ctx)
		}
	}
}
