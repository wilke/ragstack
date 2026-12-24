package retrieval

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/ragstack/ragstack/internal/tenantapi/obs"
	"github.com/ragstack/ragstack/internal/tenantapi/vector"
	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

var obsFrom = obs.FromContext

// legFailure is a leg that failed but was answered around
// (QUERY_PARTIAL_LEGS=true only).
type legFailure struct {
	leg string
	err error
}

// RequestCanceledError is returned when the request's own context ended
// (client gone, or REQUEST_DEADLINE_SECONDS) while a leg was running.
// errors.Is matches context.Canceled / context.DeadlineExceeded, and
// errors.As still finds the leg's own client error.
type RequestCanceledError struct {
	Cause error     // the context's error
	Leg   *LegError // the leg that observed it, may be nil
}

func (e *RequestCanceledError) Error() string {
	what := "canceled"
	if errors.Is(e.Cause, context.DeadlineExceeded) {
		what = "deadline exceeded"
	}
	if e.Leg != nil {
		return "retrieval: request " + what + " during the " + e.Leg.Leg + " leg"
	}
	return "retrieval: request " + what
}

func (e *RequestCanceledError) Unwrap() []error {
	if e.Leg == nil {
		return []error{e.Cause}
	}
	return []error{e.Cause, e.Leg}
}

// protect runs fn, turning a panic into a *PanicError.
func protect[T any](where string, fn func() (T, error)) (out T, err error) {
	defer func() {
		if v := recover(); v != nil {
			var zero T
			out, err = zero, &PanicError{Where: where, Value: fmt.Sprint(v)}
		}
	}()
	return fn()
}

// fanOut runs fn(ctx, i) for i in [0, n) concurrently, as asyncio.gather
// without return_exceptions: the first error (in time) is the answer.
// Unlike gather, the first error cancels the others, and fanOut returns
// only after every goroutine has finished, so none outlives the call.
func fanOut[T any](ctx context.Context, n int, where string, fn func(ctx context.Context, i int) (T, error)) ([]T, error) {
	out := make([]T, n)
	if n == 1 {
		v, err := protect(where, func() (T, error) { return fn(ctx, 0) })
		out[0] = v
		return out, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		first error
	)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			v, err := protect(where, func() (T, error) { return fn(ctx, i) })
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if first == nil {
					first = err
					cancel()
				}
				return
			}
			out[i] = v
		}(i)
	}
	wg.Wait()
	return out, first
}

// retrieveCollection is HybridRetriever.retrieve (retriever.py:161-212)
// for one collection at the router's depth, with the vector chain (embed →
// vector search) and the BM25 search running CONCURRENTLY instead of one
// after the other. The fused lists are always [vector, text] in that order,
// whichever answered first, so fusion is Python's.
func (r *Retriever) retrieveCollection(ctx context.Context, c Collection, stamp, query string, depth int, mode string) ([]Scored, []legFailure, error) {
	legDepth := depth * r.cfg.CandidateMultiplier
	runVector := mode != wire.ModeBM25
	runText := mode != wire.ModeVector

	parent := ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	type done struct {
		leg  string
		list []Scored
		err  error
	}
	ch := make(chan done, 2)
	var wg sync.WaitGroup
	n := 0
	if runVector {
		n++
		wg.Add(1)
		go func() {
			defer wg.Done()
			l, err := protect("vector leg", func() ([]Scored, error) { return r.vectorLeg(ctx, c, query, legDepth) })
			ch <- done{LegVector, l, err}
		}()
	}
	if runText {
		n++
		wg.Add(1)
		go func() {
			defer wg.Done()
			l, err := protect("text leg", func() ([]Scored, error) { return r.textLeg(ctx, c, query, legDepth) })
			ch <- done{LegText, l, err}
		}()
	}

	var vList, tList []Scored
	var first *LegError
	failed := map[string]*LegError{}
	partial := r.cfg.PartialLegs && runVector && runText
	for i := 0; i < n; i++ {
		d := <-ch
		if d.err != nil {
			le := &LegError{Leg: d.leg, Collection: c.ID, Err: d.err}
			if first == nil {
				first = le
				failed[d.leg] = le
				// Parity: the first failure is the answer; stop the other
				// leg now. Partial: keep the other leg running unless this
				// failure cannot be answered around.
				if !partial || !degradable(d.err) {
					cancel()
				}
			} else {
				failed[d.leg] = le
			}
			continue
		}
		if d.leg == LegVector {
			vList = d.list
		} else {
			tList = d.list
		}
	}
	wg.Wait()

	answerable := first != nil && partial && len(failed) == 1 && degradable(first.Err)
	if perr := parent.Err(); perr != nil {
		// A caller cancel always fails; a request deadline fails unless
		// partial legs can answer from the leg that finished in time.
		if errors.Is(perr, context.Canceled) || (first != nil && !answerable) {
			return nil, nil, &RequestCanceledError{Cause: perr, Leg: first}
		}
	}
	var failures []legFailure
	if first != nil {
		if !answerable {
			return nil, nil, first
		}
		failures = append(failures, legFailure{first.Leg, first.Err})
	}

	var lists [][]Scored
	if runVector && failed[LegVector] == nil {
		lists = append(lists, vList)
	}
	if runText && failed[LegText] == nil {
		lists = append(lists, tList)
	}
	endFuse := r.stage(parent, "fuse")
	fused := Fuse(r.cfg.RRFK, lists)
	endFuse()
	out := r.shape.apply(fused)
	if len(out) > depth {
		out = out[:depth]
	}
	if stamp != "" {
		for i := range out {
			out[i].Collection = stamp
		}
	}
	return out, failures, nil
}

func (r *Retriever) vectorLeg(ctx context.Context, c Collection, query string, legDepth int) ([]Scored, error) {
	end := r.stage(ctx, "embed")
	vec, err := c.Embedder.EmbedQuery(ctx, query)
	end()
	if err != nil {
		return nil, err
	}
	end = r.stage(ctx, "vector")
	hits, err := c.Vector.Search(ctx, c.Scope, vector.Query{Vector: vec, TopK: legDepth})
	end()
	if err != nil {
		return nil, err
	}
	out := make([]Scored, len(hits))
	for i, h := range hits {
		out[i] = Scored{Chunk: fromVector(h.Chunk), Score: h.Score}
	}
	return out, nil
}

func (r *Retriever) textLeg(ctx context.Context, c Collection, query string, legDepth int) ([]Scored, error) {
	end := r.stage(ctx, "text")
	res, err := c.Text.Search(ctx, query, legDepth, c.Scope)
	end()
	if err != nil {
		return nil, err
	}
	out := make([]Scored, len(res.Hits))
	for i, h := range res.Hits {
		out[i] = Scored{Chunk: Chunk{
			ID: h.ChunkID, DocID: h.DocID, Content: h.Content,
			StartChar: h.StartChar, EndChar: h.EndChar,
			Metadata: h.Metadata, SymbolGlossary: h.SymbolGlossary,
		}, Score: h.Score}
	}
	return out, nil
}

// fromVector: a Qdrant point carries no symbol glossary (glossary.py).
func fromVector(c vector.Chunk) Chunk {
	return Chunk{ID: c.ID, DocID: c.DocID, Content: c.Content,
		StartChar: c.StartChar, EndChar: c.EndChar, Metadata: c.Metadata}
}

// retrieveOnce is one variant over the request's collections: the single
// collection's retriever, or MultiCollectionRetriever.retrieve
// (retriever.py:721-746): one leg is returned as-is with its stamp; two or
// more run concurrently and are RRF-fused in request order (so at equal
// score the earlier collection wins), un-truncated.
func (r *Retriever) retrieveOnce(ctx context.Context, req *Request, query string, depth int) ([]Scored, []legFailure, error) {
	if !req.Multi {
		return r.retrieveCollection(ctx, req.Collections[0], "", query, depth, req.Mode)
	}
	if len(req.Collections) == 1 {
		c := req.Collections[0]
		return r.retrieveCollection(ctx, c, c.ID, query, depth, req.Mode)
	}
	type legOut struct {
		list []Scored
		fail []legFailure
	}
	outs, err := fanOut(ctx, len(req.Collections), "collection leg", func(ctx context.Context, i int) (legOut, error) {
		c := req.Collections[i]
		l, f, err := r.retrieveCollection(ctx, c, c.ID, query, depth, req.Mode)
		return legOut{l, f}, err
	})
	if err != nil {
		return nil, nil, err
	}
	var lists [][]Scored
	var fails []legFailure
	for _, o := range outs {
		if len(o.list) > 0 {
			lists = append(lists, o.list)
		}
		fails = append(fails, o.fail...)
	}
	return Fuse(r.cfg.RRFK, lists), fails, nil
}

// retrieveVariants is the head of _retrieve_fused (query.py:709-726): one
// variant is retrieved directly; several run concurrently and are fused
// with RRF in variant order.
func (r *Retriever) retrieveVariants(ctx context.Context, req *Request, variants []string, depth int) ([]Scored, []legFailure, error) {
	if len(variants) == 1 {
		return r.retrieveOnce(ctx, req, variants[0], depth)
	}
	type varOut struct {
		list []Scored
		fail []legFailure
	}
	outs, err := fanOut(ctx, len(variants), "variant", func(ctx context.Context, i int) (varOut, error) {
		l, f, err := r.retrieveOnce(ctx, req, variants[i], depth)
		return varOut{l, f}, err
	})
	if err != nil {
		return nil, nil, err
	}
	lists := make([][]Scored, len(outs))
	var fails []legFailure
	for i, o := range outs {
		lists[i] = o.list
		fails = append(fails, o.fail...)
	}
	end := r.stage(ctx, "fuse")
	defer end()
	return Fuse(r.cfg.RRFK, lists), fails, nil
}
