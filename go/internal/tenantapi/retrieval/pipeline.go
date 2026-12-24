package retrieval

import (
	"context"
	"errors"
	"fmt"

	"github.com/ragstack/ragstack/internal/tenantapi/rerank"
	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// ErrInvalidRequest wraps a Request this package refuses before any I/O:
// a programming error of the caller (the HTTP layer validates the wire).
var ErrInvalidRequest = errors.New("retrieval: invalid request")

func invalidf(format string, a ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrInvalidRequest}, a...)...)
}

func (req *Request) check() error {
	if req.TopK < 1 {
		return invalidf("top_k must be >= 1")
	}
	if req.ContextWindow < 0 || req.ContextWindow > wire.MaxContextWindow {
		return invalidf("context_window must be in [0, %d]", wire.MaxContextWindow)
	}
	n := len(req.Collections)
	if n == 0 {
		return invalidf("no collection")
	}
	if !req.Multi && n != 1 {
		return invalidf("a single-collection request has exactly one collection")
	}
	if n > wire.MaxQueryCollections {
		return invalidf("at most %d collections", wire.MaxQueryCollections)
	}
	seen := map[string]bool{}
	for _, c := range req.Collections {
		if req.Multi {
			if c.ID == "" {
				return invalidf("a multi-collection member needs its registry id")
			}
			if seen[c.ID] {
				return ErrDuplicateCollection
			}
			seen[c.ID] = true
		}
		// The scope must have been made for this collection: a scope built
		// for another registry entry is refused here, before any I/O (the
		// store handles check it again on every read).
		if err := c.Scope.For(c.ID); err != nil {
			return fmt.Errorf("%w: collection %q: %w", ErrInvalidRequest, c.ID, err)
		}
		if req.Mode != wire.ModeBM25 && (c.Vector == nil || c.Embedder == nil) {
			return invalidf("collection %q has no vector store or embedder", c.ID)
		}
		if req.Mode != wire.ModeVector && c.Text == nil {
			return invalidf("collection %q has no text index", c.ID)
		}
		if req.ContextWindow > 0 && c.Vector == nil {
			return invalidf("collection %q has no vector store for context expansion", c.ID)
		}
	}
	return nil
}

// Retrieve is the retrieval half of POST /v1/retrieve and /v1/query:
// _retrieve_fused (query.py:667-767), then _glossary_for_sources (when
// include_symbol_glossary), _expand_sources and _to_sources (1234-1249).
//
//  1. depth = top_k, or max(top_k, rerank_candidates | RERANK_CANDIDATES)
//     when a reranker is active (rerank != false) (query.py:703-708);
//  2. per variant, per collection: embed → vector search ∥ BM25 search at
//     depth × RETRIEVAL_CANDIDATE_MULTIPLIER, RRF over [vector, text],
//     shape, cut to depth (retriever.py:161-212);
//  3. multi-collection: members concurrently, stamped, RRF in request order
//     (retriever.py:721-746); variants: concurrently, RRF in variant order
//     (query.py:714-726);
//  4. a multi-collection union is cut to depth before a rerank (738-739);
//  5. rerank (glossaries hydrated first when the reranker reads them) over
//     the pool, asking for top_k, or for the whole pool when shaping is on
//     (745-764, rerank.Apply);
//  6. shape again when shaping is on (765-766), cut to top_k (767);
//  7. glossaries for the final sources when asked (1237-1238);
//  8. context expansion per collection with that collection's scope
//     (1242-1243), and shaping into wire.Source.
func (r *Retriever) Retrieve(ctx context.Context, req Request) (Result, error) {
	if err := req.check(); err != nil {
		return Result{}, err
	}
	if err := rerank.CheckRequired(req.RerankRequired, req.Reranker, req.Rerank); err != nil {
		return Result{}, err
	}
	active := req.Reranker
	if req.Rerank != nil && !*req.Rerank {
		active = nil
	}
	depth := req.TopK
	if active != nil {
		pool := r.cfg.RerankCandidates
		if req.RerankCandidates != nil {
			pool = *req.RerankCandidates
		}
		depth = max(req.TopK, pool)
	}
	variants := req.Variants
	if len(variants) == 0 {
		variants = []string{req.Query}
	}

	scored, failures, err := r.retrieveVariants(ctx, &req, variants, depth)
	if err != nil {
		return Result{}, err
	}
	var res Result
	res.Degraded = partialEntries(failures)

	if active != nil && req.Multi && len(req.Collections) > 1 && len(scored) > depth {
		scored = scored[:depth]
	}
	targets := targetsOf(&req)
	shaping := r.shape.active()

	if active != nil && len(scored) > 0 {
		end := r.stage(ctx, "rerank")
		pool := scored
		if active.IncludeSymbolGlossary() {
			pool, err = r.hydrate(ctx, targets, scored)
			if err != nil {
				end()
				return Result{}, err
			}
		}
		cands := make([]rerank.Candidate, len(pool))
		for i, s := range pool {
			cands[i] = rerank.Candidate{Content: s.Chunk.Content, SymbolGlossary: s.Chunk.SymbolGlossary}
		}
		topK := req.TopK
		if shaping {
			topK = rerank.NoTopK
		}
		applied, err := rerank.Apply(ctx, active, req.Query, cands, rerank.ApplyOptions{
			TopK: topK, Strict: req.RerankRequired, StrictMaxWait: r.cfg.StrictMaxWait,
			Sleep: r.cfg.Sleep, Logger: r.log,
		})
		end()
		res.RerankVerdict = applied.Verdict
		if err != nil {
			return res, err
		}
		if applied.Reranked {
			out := make([]Scored, 0, len(applied.Results))
			for _, x := range applied.Results {
				if x.Index < 0 || x.Index >= len(pool) {
					return res, fmt.Errorf("retrieval: reranker returned index %d for a pool of %d", x.Index, len(pool))
				}
				s := pool[x.Index]
				s.Score = x.Score
				out = append(out, s)
			}
			scored = out
		}
		res.Degraded = append(res.Degraded, applied.Degraded...)
		res.RerankerModel = applied.Model
	}
	if shaping {
		scored = r.shape.apply(scored)
	}
	if len(scored) > req.TopK {
		scored = scored[:req.TopK]
	}

	if req.IncludeSymbolGlossary && len(scored) > 0 {
		end := r.stage(ctx, "glossary")
		scored, err = r.hydrate(ctx, targets, scored)
		end()
		if err != nil {
			return Result{}, err
		}
	}
	end := r.stage(ctx, "expand")
	ctxs, err := r.expandSources(ctx, targets, scored, req.ContextWindow)
	end()
	if err != nil {
		return Result{}, err
	}
	res.Scored = scored
	res.Sources = toSources(scored, ctxs, req.IncludeSymbolGlossary)
	return res, nil
}

// partialEntries is one degraded entry per failed component, in the order
// the failures are listed (variant, then collection, request order).
func partialEntries(fs []legFailure) []wire.DegradedEntry {
	var out []wire.DegradedEntry
	seen := map[string]bool{}
	for _, f := range fs {
		comp := ComponentVector
		if f.leg == LegText {
			comp = ComponentText
		}
		if seen[comp] {
			continue
		}
		seen[comp] = true
		out = append(out, wire.DegradedEntry{Component: comp, Reason: legReason(f.err)})
	}
	return out
}
