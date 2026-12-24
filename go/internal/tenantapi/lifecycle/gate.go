package lifecycle

import (
	"context"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ragstack/ragstack/internal/tenantapi/registry"
)

// Lookup is the registry read the gate memoises: registry.Store.Lookup. A
// non-nil error means the registry is stale (registry.ErrStale); the gate
// returns it uncached and the handler answers 503, never 404.
type Lookup func(ctx context.Context, id string) (*registry.Entry, bool, error)

// GateConfig parameterises a Gate.
type GateConfig struct {
	Lookup Lookup
	// Tracker receives a Touch for every request the gate lets through on a
	// registry-tracked collection. nil = no tracking.
	Tracker *Tracker
	// CacheTTL memoises the lookup per id, as COLLECTION_STATE_CACHE_SECONDS
	// does in Python. <= 0 disables the cache (every Check asks Lookup), as
	// in Python. The Go API passes 0: registry.Store.Lookup is already
	// current and cheap, and a TTL would serve a stale lifecycle state.
	CacheTTL time.Duration
	// RetryAfter is COLLECTION_RESTORE_RETRY_AFTER; values below 1 become 1
	// (lifecycle.py:143).
	RetryAfter int
	// Now is the cache clock. nil = time.Now (monotonic).
	Now func() time.Time
	// MaxCache bounds the cache (misses are cached too, so unknown ids from
	// callers could otherwise grow it). 0 = 8192.
	MaxCache int
}

// Decision is the gate's answer for one request.
type Decision struct {
	// Allow: the request proceeds. Otherwise Status and Detail are the HTTP
	// answer ({"detail": Detail}) and RetryAfter, when > 0, the Retry-After
	// header in seconds.
	Allow      bool
	Status     int
	Detail     string
	RetryAfter int
	// State is the registry state the decision was made on; "" when the id is
	// not a registry row.
	State string
	// Tracked: the id is a registry row. An untracked id (the
	// settings-derived default) passes and is never touched.
	Tracked bool
}

// Header returns the response headers of a refusal (nil when there are none).
func (d Decision) Header() http.Header {
	if d.Allow || d.RetryAfter <= 0 {
		return nil
	}
	return http.Header{"Retry-After": []string{strconv.Itoa(d.RetryAfter)}}
}

type cached struct {
	expires time.Time
	found   bool
	state   string
	reason  string
}

// Gate is LifecycleGate.enforce without its writes. Safe for concurrent use.
type Gate struct {
	lookup     Lookup
	tracker    *Tracker
	ttl        time.Duration
	retryAfter int
	now        func() time.Time
	max        int

	mu    sync.Mutex
	cache map[string]cached
	reads atomic.Int64
}

// NewGate builds a gate. Lookup is required.
func NewGate(c GateConfig) *Gate {
	if c.Lookup == nil {
		panic("lifecycle: GateConfig.Lookup is nil")
	}
	g := &Gate{lookup: c.Lookup, tracker: c.Tracker, ttl: c.CacheTTL, retryAfter: c.RetryAfter,
		now: c.Now, max: c.MaxCache, cache: map[string]cached{}}
	if g.retryAfter < 1 {
		g.retryAfter = 1
	}
	if g.now == nil {
		g.now = time.Now
	}
	if g.max <= 0 {
		g.max = 8192
	}
	return g
}

// Reads is the number of registry lookups performed (cache misses).
func (g *Gate) Reads() int64 { return g.reads.Load() }

// Invalidate drops the cached state of id, or of every id when id is "".
func (g *Gate) Invalidate(id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if id == "" {
		clear(g.cache)
	} else {
		delete(g.cache, id)
	}
}

// record is LifecycleGate.record (lifecycle.py:159-168): a hit is valid while
// now < expiry; a miss in the registry is cached like a row.
func (g *Gate) record(ctx context.Context, id string) (cached, error) {
	now := g.now()
	if g.ttl > 0 {
		g.mu.Lock()
		hit, ok := g.cache[id]
		g.mu.Unlock()
		if ok && now.Before(hit.expires) {
			return hit, nil
		}
	}
	g.reads.Add(1)
	e, found, err := g.lookup(ctx, id)
	if err != nil {
		return cached{}, err
	}
	c := cached{expires: now.Add(g.ttl), found: found && e != nil}
	if c.found {
		c.state, c.reason = e.State, e.StateReason
	}
	if g.ttl > 0 {
		g.mu.Lock()
		if _, have := g.cache[id]; !have && len(g.cache) >= g.max {
			for k, v := range g.cache {
				if !now.Before(v.expires) {
					delete(g.cache, k)
				}
			}
			if len(g.cache) >= g.max {
				clear(g.cache)
			}
		}
		g.cache[id] = c
		g.mu.Unlock()
	}
	return c, nil
}

// Check is LifecycleGate.enforce (lifecycle.py:191-257) for a server with no
// restore workflow. Call it AFTER authorization allowed the request (Python
// runs it inside enforce_access, access.py:139-145, for the same reason: a
// lifecycle answer must not reveal a collection the caller may not see).
//
// bvbrcBearer is `gowe_caller(principal) is not None` (security.py:917): the
// caller authenticated with a verified BV-BRC bearer token and has a subject.
// It only selects which of Python's two dormant messages is returned.
//
//	state                      answer
//	(no registry row)          pass, not touched              lifecycle.py:195-196
//	active, archiving          pass, touched                  lifecycle.py:198-201
//	unknown value, "", NULL    as active (the registry reader normalises it,
//	                           collection_store.py:431-434, 1629)
//	lost                       409 "collection 'x' is lost: its archive could not
//	                           be restored[ (reason)]; repair the Workspace
//	                           archive and POST /v1/collections/x/restore"
//	                                                          lifecycle.py:202-211
//	restoring                  503 + Retry-After "collection 'x' is restoring: a
//	                           restore is in progress; retry shortly"
//	                                                          lifecycle.py:212-219
//	dormant, no BV-BRC bearer  503 + Retry-After "collection 'x' is dormant: its
//	                           stores were evicted and only its Workspace archive
//	                           remains; a BV-BRC user (bearer) token is required
//	                           to restore it — retry with one"
//	                                                          lifecycle.py:236-242
//	dormant, BV-BRC bearer     503 + Retry-After "collection 'x' is dormant: its
//	                           stores were evicted and this server has no restore
//	                           workflow configured"           lifecycle.py:244-248
//
// Differences from a Python API that HAS a restore workflow, all because Go
// phase 1 writes nothing here (plan 4.3.10, risk R4): a dormant collection
// is not moved to restoring and no restore is submitted; a `restoring` row
// older than COLLECTION_RESTORE_TIMEOUT is not reset to dormant (Python's
// watchdog write, lifecycle.py:220-231) and keeps answering the `restoring`
// 503 until a Python process resets it.
//
// A refusal never touches the tracker and never writes. The error is the
// registry's (stale): answer 503.
func (g *Gate) Check(ctx context.Context, id string, bvbrcBearer bool) (Decision, error) {
	rec, err := g.record(ctx, id)
	if err != nil {
		return Decision{}, err
	}
	if !rec.found {
		return Decision{Allow: true}, nil
	}
	d := Decision{State: rec.state, Tracked: true}
	switch rec.state {
	case registry.StateLost:
		d.Status = http.StatusConflict
		d.Detail = "collection " + pyRepr(id) + " is lost: its archive could not be restored"
		if rec.reason != "" {
			d.Detail += " (" + rec.reason + ")"
		}
		d.Detail += "; repair the Workspace archive and POST /v1/collections/" + id + "/restore"
	case registry.StateRestoring:
		g.retry(&d, id, registry.StateRestoring, "a restore is in progress; retry shortly")
	case registry.StateDormant:
		if !bvbrcBearer {
			g.retry(&d, id, registry.StateDormant,
				"its stores were evicted and only its Workspace archive remains; "+
					"a BV-BRC user (bearer) token is required to restore it — retry with one")
		} else {
			g.retry(&d, id, registry.StateDormant,
				"its stores were evicted and this server has no restore workflow configured")
		}
	default: // active, archiving, and anything the reader did not normalise
		d.Allow = true
		if g.tracker != nil {
			g.tracker.Touch(id)
		}
	}
	return d, nil
}

// retry is LifecycleGate._retry (lifecycle.py:177-182).
func (g *Gate) retry(d *Decision, id, state, detail string) {
	d.Status = http.StatusServiceUnavailable
	d.Detail = "collection " + pyRepr(id) + " is " + state + ": " + detail
	d.RetryAfter = g.retryAfter
}
