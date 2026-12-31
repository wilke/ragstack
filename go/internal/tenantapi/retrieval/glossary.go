package retrieval

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/ragstack/ragstack/internal/tenantapi/filters"
	"github.com/ragstack/ragstack/internal/tenantapi/text"
)

// target is one collection of the request and the stamp its results carry
// ("" on the single-collection path).
type target struct {
	stamp string
	c     Collection
}

func targetsOf(req *Request) []target {
	if !req.Multi {
		return []target{{"", req.Collections[0]}}
	}
	out := make([]target, len(req.Collections))
	for i, c := range req.Collections {
		out[i] = target{c.ID, c}
	}
	return out
}

// graphPrefix is glossary.py _GRAPH_PREFIX: graph pseudo-chunks are never
// looked up (phase 1 has no graph leg; kept for parity).
const graphPrefix = "graph-"

func needsGlossary(c Chunk) bool {
	return c.SymbolGlossary == "" && !strings.HasPrefix(c.ID, graphPrefix)
}

// tenantOf is tenancy.tenant_of: the chunk's stamped tenant_id, or
// "default" when unstamped.
func tenantOf(c Chunk) string {
	v, ok := c.Metadata[filters.OwnerField]
	if !ok {
		return "default"
	}
	return pyStr(v)
}

// hydrate is retrieval/glossary.py hydrate_symbol_glossary (199-262):
// every candidate without a glossary gets it from its OWN collection's text
// index, one batched lookup per collection with that collection's scope,
// concurrently, each bounded by RERANK_GLOSSARY_TIMEOUT. It never fails the
// request: a failed lookup leaves those chunks without a glossary (logged,
// rate-limited per collection). Only the request's own cancellation is
// returned.
func (r *Retriever) hydrate(ctx context.Context, targets []target, scored []Scored) ([]Scored, error) {
	need := false
	for _, s := range scored {
		if needsGlossary(s.Chunk) {
			need = true
			break
		}
	}
	if !need {
		return scored, nil
	}
	type group struct {
		t   target
		idx []int
	}
	byStamp := map[string]int{}
	var groups []group
	for _, t := range targets {
		byStamp[t.stamp] = -1
	}
	for i, s := range scored {
		gi, ok := byStamp[s.Collection]
		if !ok {
			continue
		}
		if gi < 0 {
			for _, t := range targets {
				if t.stamp == s.Collection {
					groups = append(groups, group{t: t})
					break
				}
			}
			gi = len(groups) - 1
			byStamp[s.Collection] = gi
		}
		groups[gi].idx = append(groups[gi].idx, i)
	}
	var jobs []group
	for _, g := range groups {
		if g.t.c.Text != nil {
			jobs = append(jobs, g)
		}
	}
	if len(jobs) == 0 {
		return scored, nil
	}
	found, err := fanOut(ctx, len(jobs), "glossary lookup", func(ctx context.Context, i int) (map[int]string, error) {
		chunks := make([]Chunk, len(jobs[i].idx))
		for j, k := range jobs[i].idx {
			chunks[j] = scored[k].Chunk
		}
		return r.lookupGlossaries(ctx, jobs[i].t, chunks)
	})
	if err != nil {
		return nil, err
	}
	filled := map[int]string{}
	for i, f := range found {
		for j, g := range f {
			filled[jobs[i].idx[j]] = g
		}
	}
	if len(filled) == 0 {
		return scored, nil
	}
	out := make([]Scored, len(scored))
	copy(out, scored)
	for i, g := range filled {
		out[i].Chunk.SymbolGlossary = g
	}
	return out, nil
}

// lookupGlossaries is glossary.py _lookup (127-170).
func (r *Retriever) lookupGlossaries(ctx context.Context, t target, chunks []Chunk) (map[int]string, error) {
	timeout := r.cfg.GlossaryTimeout
	if timeout <= 0 {
		return nil, nil
	}
	var positions []int
	var ids []string
	seen := map[string]bool{}
	for i, c := range chunks {
		if needsGlossary(c) {
			positions = append(positions, i)
			if !seen[c.ID] {
				seen[c.ID] = true
				ids = append(ids, c.ID)
			}
		}
	}
	if len(positions) == 0 {
		return nil, nil
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	got, err := t.c.Text.SymbolGlossaries(cctx, ids, t.c.Scope, timeout)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		label := t.stamp
		if label == "" {
			label = "-"
		}
		r.gwarn.note(r, label, err)
		return nil, nil
	}
	out := map[int]string{}
	for _, i := range positions {
		if g := got[text.GlossaryKey{Tenant: tenantOf(chunks[i]), ChunkID: chunks[i].ID}]; g != "" {
			out[i] = g
		}
	}
	return out, nil
}

// glossaryWarn is glossary.py _note_failure: at most one warning per
// collection per minute, with the count of suppressed ones.
type glossaryWarn struct {
	mu         sync.Mutex
	last       map[string]time.Time
	suppressed map[string]int
	total      map[string]int
}

func newGlossaryWarn() *glossaryWarn {
	return &glossaryWarn{last: map[string]time.Time{}, suppressed: map[string]int{}, total: map[string]int{}}
}

func (g *glossaryWarn) note(r *Retriever, label string, err error) {
	g.mu.Lock()
	g.total[label]++
	now := time.Now()
	if last, ok := g.last[label]; ok && now.Sub(last) < time.Minute {
		g.suppressed[label]++
		g.mu.Unlock()
		return
	}
	g.last[label] = now
	sup, total := g.suppressed[label], g.total[label]
	g.suppressed[label] = 0
	g.mu.Unlock()
	r.log.Warn("symbol glossary hydration failed; continuing without those glossaries",
		"collection", label, "error", err.Error(), "failures_total", total, "suppressed", sup)
}
