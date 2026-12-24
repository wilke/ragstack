package rerank

import (
	"errors"
	"log/slog"
	"sync"
	"time"
)

// Breaker states (scorers.BREAKER_*), as deep health and /v1/config report
// them.
const (
	BreakerClosed   = "closed"
	BreakerOpen     = "open"
	BreakerHalfOpen = "half-open"
	BreakerDisabled = "disabled"
)

// Decision is CircuitBreaker.acquire's answer.
type Decision int

const (
	Call  Decision = iota // closed: call the primary
	Trial                 // the one half-open probe: report its outcome or ReleaseTrial
	Skip                  // open: go straight to the fallback
)

func (d Decision) String() string {
	return [...]string{"call", "trial", "skip"}[d]
}

// Breaker is scorers.CircuitBreaker, the chain primary's consecutive-
// failure breaker (RERANKER_BREAKER_THRESHOLD, default 3;
// RERANKER_BREAKER_COOLDOWN, default 60 s):
//
//   - closed -> threshold consecutive failures -> open (one WARN);
//   - open: the primary is skipped for cooldown;
//   - then half-open: exactly one trial call goes to the primary while
//     concurrent requests keep skipping; success closes (one INFO), failure
//     re-opens for another cooldown;
//   - every counted failure counts (429 included); a success resets;
//   - threshold <= 0 disables it (always call).
//
// Python runs it on one event loop; here a mutex makes every transition
// atomic. Now is injectable (monotonic time.Time values).
type Breaker struct {
	mu        sync.Mutex
	threshold int
	cooldown  time.Duration
	name      string
	now       func() time.Time
	log       *slog.Logger

	failures int
	open     bool
	openedAt time.Time
	trial    bool
}

// NewBreaker builds a breaker; now nil = time.Now, log nil = slog.Default().
func NewBreaker(threshold int, cooldown time.Duration, name string, now func() time.Time, log *slog.Logger) *Breaker {
	if now == nil {
		now = time.Now
	}
	if log == nil {
		log = slog.Default()
	}
	return &Breaker{threshold: threshold, cooldown: cooldown, name: name, now: now, log: log}
}

func (b *Breaker) Threshold() int          { return b.threshold }
func (b *Breaker) Cooldown() time.Duration { return b.cooldown }

// ConsecutiveFailures is the current count.
func (b *Breaker) ConsecutiveFailures() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.failures
}

// State is CircuitBreaker.state.
func (b *Breaker) State() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case b.threshold <= 0:
		return BreakerDisabled
	case !b.open:
		return BreakerClosed
	case b.trial || b.now().Sub(b.openedAt) >= b.cooldown:
		return BreakerHalfOpen
	}
	return BreakerOpen
}

// Acquire is CircuitBreaker.acquire.
func (b *Breaker) Acquire() Decision {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.threshold <= 0 || !b.open {
		return Call
	}
	if b.trial || b.now().Sub(b.openedAt) < b.cooldown {
		return Skip
	}
	b.trial = true
	return Trial
}

// ReleaseTrial: a trial that ended with no verdict (canceled, or a
// request-specific refusal) hands the trial to the next request.
func (b *Breaker) ReleaseTrial() {
	b.mu.Lock()
	b.trial = false
	b.mu.Unlock()
}

// RecordSuccess closes the breaker and resets the count.
func (b *Breaker) RecordSuccess() {
	b.mu.Lock()
	wasOpen := b.open
	b.failures, b.open, b.trial = 0, false, false
	b.mu.Unlock()
	if wasOpen {
		b.log.Info("reranker circuit closed: answered again", "reranker", b.name)
	}
}

// RecordFailure counts one primary failure; trial says it was the
// half-open probe. A trial failure arriving after the breaker closed (a
// strict request or an older call succeeded meanwhile) is an ordinary one.
func (b *Breaker) RecordFailure(trial bool) {
	b.mu.Lock()
	b.failures++
	if b.threshold <= 0 {
		b.mu.Unlock()
		return
	}
	if trial && !b.open {
		trial = false
	}
	if trial {
		b.trial = false
		b.openedAt = b.now()
		b.mu.Unlock()
		b.log.Info("reranker circuit re-opened: failed its trial call", "reranker", b.name, "next_trial_in", b.cooldown.String())
		return
	}
	if !b.open && b.failures >= b.threshold {
		b.open = true
		b.openedAt = b.now()
		n := b.failures
		b.mu.Unlock()
		b.log.Warn("reranker circuit OPEN: skipping it, the fallback reranks meanwhile",
			"reranker", b.name, "failures", n, "cooldown", b.cooldown.String())
		return
	}
	b.mu.Unlock()
}

// countsForBreaker is scorers.counts_for_breaker: 400 and 413 say THIS
// request was wrong, not that the primary is unwell (BREAKER_IGNORED_STATUSES).
func countsForBreaker(err error) bool {
	var h *HTTPError
	if errors.As(err, &h) {
		return h.Status != 400 && h.Status != 413
	}
	return true
}
