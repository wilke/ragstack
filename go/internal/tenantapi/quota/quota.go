// Package quota is the per-tenant concurrency limiter (plan 5.3).
//
// Same key and same three operations as Python's tenant_slot (query,
// retrieve, chunks; keyed by the principal's tenant; admins not exempt), with
// two Go changes the plan makes: the limit defaults to 8 when
// TENANT_MAX_CONCURRENCY is absent (an explicit 0 still means unlimited, which
// is Python's behaviour exactly), and a request waits at most
// TENANT_QUEUE_WAIT_SECONDS, and never past its own deadline, before it is
// refused with ErrBusy.
package quota

import (
	"context"
	"errors"
	"sync"
	"time"
)

// ErrBusy is the refusal: the tenant's slots stayed full for the whole wait.
var ErrBusy = errors.New("tenant concurrency limit reached; retry later")

// Limiter hands out at most Max concurrent slots per key.
type Limiter struct {
	max  int
	wait time.Duration

	mu   sync.Mutex
	keys map[string]*entry
}

type entry struct {
	sem  chan struct{}
	refs int // holders plus waiters; the entry is dropped at zero
}

// New returns a limiter; max <= 0 means unlimited.
func New(max int, wait time.Duration) *Limiter {
	if wait < 0 {
		wait = 0
	}
	return &Limiter{max: max, wait: wait, keys: map[string]*entry{}}
}

// Enabled reports whether any limit applies.
func (l *Limiter) Enabled() bool { return l != nil && l.max > 0 }

// Max is the per-key limit (0 = unlimited).
func (l *Limiter) Max() int { return l.max }

// Acquire takes a slot for key, waiting at most the queue wait and never
// past ctx. On success the returned release must be called exactly once.
// It returns ErrBusy when the wait ran out, and ctx.Err() when the context
// ended first, so a caller can tell a client disconnect from a full tenant
// (a deadline that ends the wait is reported as ErrBusy: the refusal is the
// same either way, plan 5.3).
func (l *Limiter) Acquire(ctx context.Context, key string) (release func(), err error) {
	if !l.Enabled() {
		return func() {}, nil
	}
	l.mu.Lock()
	e := l.keys[key]
	if e == nil {
		e = &entry{sem: make(chan struct{}, l.max)}
		l.keys[key] = e
	}
	e.refs++
	l.mu.Unlock()

	done := func() {
		l.mu.Lock()
		e.refs--
		if e.refs == 0 {
			delete(l.keys, key)
		}
		l.mu.Unlock()
	}
	var once sync.Once
	rel := func() {
		once.Do(func() {
			<-e.sem
			done()
		})
	}

	select {
	case e.sem <- struct{}{}:
		return rel, nil
	default:
	}
	if l.wait == 0 {
		done()
		return nil, ErrBusy
	}
	t := time.NewTimer(l.wait)
	defer t.Stop()
	select {
	case e.sem <- struct{}{}:
		return rel, nil
	case <-t.C:
		done()
		return nil, ErrBusy
	case <-ctx.Done():
		done()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, ErrBusy
		}
		return nil, ctx.Err()
	}
}

// InFlight is the number of slots key holds now (tests and diagnostics).
func (l *Limiter) InFlight(key string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	if e := l.keys[key]; e != nil {
		return len(e.sem)
	}
	return 0
}
