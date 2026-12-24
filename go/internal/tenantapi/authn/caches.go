package authn

import (
	"sync"
	"time"
)

// verdictCacheMax is _DISABLED_CACHE_MAX / _ROLE_CACHE_MAX.
const verdictCacheMax = 10_000

// verdictCache memoizes one boolean per subject for a TTL: the shape of
// security.py's _disabled_cache and _role_cache, including the generation
// counter that keeps a flush from being undone by a lookup that started
// before it. Keys are subjects (tenant strings), never credentials. Times
// are monotonic. Safe for concurrent use.
type verdictCache struct {
	mu  sync.Mutex
	m   map[string]verdict
	gen uint64
	max int
}

type verdict struct {
	expiry time.Duration
	value  bool
}

func newVerdictCache(max int) *verdictCache {
	return &verdictCache{m: map[string]verdict{}, max: max}
}

// get returns the unexpired verdict for subject, and the generation to hand
// back to put: sampled BEFORE the store read, compared after.
func (c *verdictCache) get(subject string, now time.Duration) (value, hit bool, gen uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if v, ok := c.m[subject]; ok && now < v.expiry {
		return v.value, true, c.gen
	}
	return false, false, c.gen
}

// put stores a verdict read at now unless a reset landed since gen was
// sampled. At the bound it drops the expired entries and, if that is not
// enough, everything (Python's prune).
func (c *verdictCache) put(subject string, value bool, now, ttl time.Duration, gen uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if gen != c.gen {
		return
	}
	if len(c.m) >= c.max {
		for k, v := range c.m {
			if v.expiry <= now {
				delete(c.m, k)
			}
		}
		if len(c.m) >= c.max {
			clear(c.m)
		}
	}
	c.m[subject] = verdict{expiry: now + ttl, value: value}
}

// reset drops everything and invalidates every lookup in flight.
func (c *verdictCache) reset() {
	c.mu.Lock()
	clear(c.m)
	c.gen++
	c.mu.Unlock()
}

func (c *verdictCache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.m)
}

// debounce is _should_upsert: at most one last-seen write per subject per
// window. The attempt is recorded when it is scheduled, not when it
// completes, so a failing store is not asked once per request.
type debounce struct {
	mu     sync.Mutex
	last   map[string]time.Duration
	window time.Duration
	max    int
}

func newDebounce(window time.Duration, max int) *debounce {
	return &debounce{last: map[string]time.Duration{}, window: window, max: max}
}

func (d *debounce) should(subject string, now time.Duration) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if last, ok := d.last[subject]; ok && now-last < d.window {
		return false
	}
	if len(d.last) >= d.max {
		cutoff := now - d.window
		for k, at := range d.last {
			if at < cutoff {
				delete(d.last, k)
			}
		}
		if len(d.last) >= d.max {
			// Python stops at the prune and lets the dict grow; this one is
			// bounded. The cost is an early repeat of an idempotent write.
			clear(d.last)
		}
	}
	d.last[subject] = now
	return true
}
