// Package retrieval is the retrieval core of the Go tenant API (plan
// docs/design/go-api-phase1.md, sections 4.3.8, 5.1, 5.2, step P16): leg
// orchestration, Reciprocal Rank Fusion, shaping, rerank, multi-collection
// fan-out, symbol-glossary hydration and context-window expansion. It does
// no HTTP and builds no filter: it composes the store, embedding and
// reranking clients behind small interfaces (VectorSearcher, TextSearcher,
// QueryEmbedder, rerank.Reranker), so tests inject fakes.
//
// Source of truth: python/ragstack/retrieval/retriever.py (HybridRetriever,
// MultiCollectionRetriever, expand_context), scoring/scorers.py
// (RRFScorer.fuse), retrieval/glossary.py and api/routers/query.py
// (_retrieve_fused, _maybe_rerank, _glossary_for_sources, _expand_sources,
// _to_sources, _source_metadata). Retriever.Retrieve lists the steps with
// their Python lines.
//
// # The tenant seam
//
// Every Collection carries the caller's filters.Scoped for that collection,
// built by the caller (tenancy + the request's filters, exclude_boilerplate
// included via filters.Expr.WithExcludeBoilerplate). The same value is
// passed, unchanged, to the vector search, the BM25 search, the glossary
// lookup and every context-expansion GetChunks of that collection; nothing
// here builds, widens or swaps one. A neighbour returned by GetChunks is
// re-checked with Scoped.Matches before it is attached.
//
// # Fusion and ties
//
// RRF_K (default 60). Score = sum over lists of 1/(k + rank + 1), rank from
// 0, float64, summed in list order ([vector, text] inside a collection;
// collections in request order; variants in variant order). Identity is
// (collection stamp, chunk id); the chunk kept is the one from the LAST list
// containing it. Order: score descending, STABLE, so ties keep first
// insertion order (Python's dict order under sorted(reverse=True)).
// testdata/golden.json is generated from the Python code and replayed with
// exact float64 bit equality.
//
// # Concurrency, deadline, failures
//
// Inside a collection the vector chain (embed, then search) and the BM25
// search run concurrently (Python runs them one after the other); members
// of a multi-collection request, rewrite variants, glossary lookups and
// expansion per collection fan out as in Python. Every call takes the
// request context (REQUEST_DEADLINE_SECONDS is the handler's). No goroutine
// outlives Retrieve: every fan-out waits for all its goroutines after
// cancelling them. A panic in a goroutine becomes a *PanicError.
//
// QUERY_PARTIAL_LEGS=false (parity, default): the first leg to fail fails
// the request with a *LegError wrapping the client's own typed error, and
// the other leg is cancelled. A request context that ends is a
// *RequestCanceledError (errors.Is context.Canceled / DeadlineExceeded).
// QUERY_PARTIAL_LEGS=true: in hybrid mode, when exactly one leg of a
// collection fails with an availability error (store or embedder
// timeout/unreachable/5xx, or the deadline), the other leg is fused alone
// and Result.Degraded gets one {component: "vector"|"text", reason:
// timeout|unreachable|error} per component (the contract's values since
// step P21: wire.ComponentVector, wire.ComponentText).
//
// # Deliberate differences from Python
//
//   - Legs run concurrently. When BOTH legs fail, Go reports the one that
//     failed first in time; Python always reports the vector leg (it never
//     starts BM25 after a vector failure).
//   - Python's gather lets sibling tasks run on after the first error; Go
//     cancels them.
//   - The multi-collection stamp lives on Scored.Collection only; Python
//     also writes it into a metadata copy (STAMP_KEY) and strips it again.
//     The response is the same: StampKey is removed from every source's
//     metadata.
//   - No graph leg (phase 1 runs GRAPH_BACKEND=disabled; plan 4.3.9).
//   - RETRIEVAL_DEMOTE_BOILERPLATE needs a classifier for unstamped chunks
//     (Config.IsBoilerplate); ingestion/boilerplate.py is not ported, so New
//     refuses the setting without one rather than ranking differently.
//   - Embedding is per collection, as in Python (the plan's "embed once for
//     collections sharing a policy" is not done).
package retrieval
