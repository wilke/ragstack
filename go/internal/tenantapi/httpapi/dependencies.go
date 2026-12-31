package httpapi

import (
	"time"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// Request-path dependency verdicts (observability/dependencies.py
// DependencyHealth.record; api/routers/query.py _maybe_rerank and
// _rerank_strict; api/routers/health_deep.py _from_verdict).
//
// GET /v1/health/deep serves, for the dependencies a request can route
// around, the verdict of a per-process cache that BOTH the deep-health
// probes and the request path write, so that the endpoint says what the
// last real call saw. The rules, as the reference implements them:
//
//   - What is recorded, and from where: the reranker only. Every real rerank
//     of a /v1/retrieve or /v1/query request whose reranker is the server's
//     own (no per-request `reranker` override) records one verdict when the
//     rerank stage ends: "ok" with "last rerank call succeeded" on success;
//     "degraded" with the fallback reason when a chain's fallback ranked;
//     "down" with the failure reason on a transport error, an error status,
//     or a strict (rerank_required) failure; an invalid answer is
//     "degraded" from a single reranker and "down" from a chain (a chain
//     only fails when both members failed). A cancelled request records
//     nothing. A per-request override records nothing: it is not the
//     dependency deep health reports. The embedder, the vector store, the
//     text index and the LLM are NOT recorded from the request path: the
//     stores are probed live on every deep-health call (no cache), the
//     embedder and the LLM are probed and cached. GET /v1/chunks records
//     nothing.
//   - Key: the global name ("reranker"). There is no per-collection
//     verdict; deep health lists one reranker, the server's own.
//   - Ordering: newest evidence wins, whichever side produced it. A record
//     replaces the cached verdict at once (a recorded "ok" replaces a cached
//     "down", a recorded "down" replaces a fresh probed "ok"); a probe that
//     completes after a record replaces it in turn.
//   - TTL: a recorded verdict is served for VerdictTTL like a probed one;
//     while it is fresh no probe runs; once it is stale the next deep-health
//     call probes as before.
//   - Projection: a recorded verdict is served with " [request path]"
//     appended to its detail and latency_ms null (the request path does
//     not time the dependency for deep health).
//   - Concurrency: a record never waits for a probe (it takes only the
//     cache's map lock, never the per-name probe lock), never fails and
//     never makes a call.
//
// Go's text rule on top: the recorded detail is the request path's own
// closed-set reason (rerank.DegradedReason over Go's error types, which
// quote no upstream answer), passed through the sanitiser (credentials
// removed, control characters dropped, 200 bytes) with every URL in it
// replaced by recordedURL; only the four cached names and the states ok,
// degraded and down are accepted, anything else is ignored.

// DependencyRecorder is what the request path is handed to record the
// outcome of a real dependency call. A nil recorder records nothing.
// RecordDependency must not block, fail or call anything.
type DependencyRecorder interface {
	RecordDependency(name, state, detail string)
}

// recordedURL replaces every URL in a recorded detail.
const recordedURL = "<url>"

// recordable are the names deep health serves from the verdict cache.
var recordable = map[string]bool{"reranker": true, "embedder": true, "llm": true, "ingest_engine": true}

// DependencyHealth is the per-process verdict cache shared by the request
// path (RecordDependency) and GET /v1/health/deep (AdminOptions.Dependencies).
type DependencyHealth struct {
	cache *verdictCache
	clean *sanitiser
}

// NewDependencyHealth returns an empty cache over the credentials of s.
// now is its clock (tests); nil = time.Now.
func NewDependencyHealth(s *settings.Settings, now func() time.Time) *DependencyHealth {
	if now == nil {
		now = time.Now
	}
	return &DependencyHealth{cache: newVerdictCache(VerdictTTL, now), clean: newSanitiser(s)}
}

// RecordDependency implements DependencyRecorder.
func (d *DependencyHealth) RecordDependency(name, state, detail string) {
	if d == nil || !recordable[name] {
		return
	}
	switch state {
	case wire.StateOK, wire.StateDegraded, wire.StateDown:
	default:
		return
	}
	d.cache.record(name, state, urlInText.ReplaceAllString(d.clean.text(detail), recordedURL))
}

// recordDependency records through r when there is one.
func recordDependency(r DependencyRecorder, name, state, detail string) {
	if r != nil && state != "" {
		r.RecordDependency(name, state, detail)
	}
}
