package retrieval

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// linkKeys are ingestion.chunkers.link_neighbors' metadata keys
// (retriever.py:754), by direction.
func linkKey(direction int) string {
	if direction < 0 {
		return "prev_chunk_id"
	}
	return "next_chunk_id"
}

// neighbourID is _neighbour_id (757-766): "" at a document edge, for an
// absent or null link, an empty one, or the literal "None" older bulk loads
// stamped.
func neighbourID(c Chunk, direction int) string {
	raw, ok := c.Metadata[linkKey(direction)]
	if !ok || raw == nil {
		return ""
	}
	link := strings.TrimSpace(pyStr(raw))
	if link == "" || link == "None" {
		return ""
	}
	return link
}

// pyStr is Python's str() for the JSON value types a payload decodes to.
func pyStr(v any) string {
	switch t := v.(type) {
	case nil:
		return "None"
	case string:
		return t
	case bool:
		if t {
			return "True"
		}
		return "False"
	case json.Number:
		return t.String()
	case float64:
		if t == math.Trunc(t) && math.Abs(t) < 1e16 {
			return strconv.FormatFloat(t, 'f', 1, 64)
		}
		return strconv.FormatFloat(t, 'g', -1, 64)
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	}
	return fmt.Sprint(v)
}

type walk struct {
	source string
	at     [2]*Chunk // [0] = prev direction, [1] = next direction; nil = over
}

func dirIndex(direction int) int {
	if direction < 0 {
		return 0
	}
	return 1
}

// expandContext is retriever.py expand_context (769-843) for the sources
// of ONE collection, with that collection's scope: one batched GetChunks
// per hop for the ids not yet in hand, in Python's order (source order,
// prev before next). A neighbour the store does not return (out of scope,
// or dangling) ends that direction's walk. A neighbour that is itself a
// source is walked through but not attached. Defence in depth: a returned
// chunk is also re-checked against the scope (Scoped.Matches), so a store
// that ignored the filter cannot attach another tenant's text.
func (r *Retriever) expandContext(ctx context.Context, c Collection, scored []Scored, window int) (map[string][]wire.ContextChunk, error) {
	if window <= 0 || len(scored) == 0 {
		return nil, nil
	}
	known := map[string]Chunk{}
	var order []string
	for _, s := range scored {
		if _, ok := known[s.Chunk.ID]; !ok {
			order = append(order, s.Chunk.ID)
		}
		known[s.Chunk.ID] = s.Chunk
	}
	sources := make(map[string]bool, len(known))
	walks := make([]*walk, 0, len(order))
	for _, id := range order {
		sources[id] = true
		ch := known[id]
		walks = append(walks, &walk{source: id, at: [2]*Chunk{&ch, &ch}})
	}
	found := map[string][]wire.ContextChunk{}
	type step struct {
		w         *walk
		direction int
		nid       string
	}
	for hop := 1; hop <= window; hop++ {
		var steps []step
		var needed []string
		need := map[string]bool{}
		for _, w := range walks {
			for _, direction := range [2]int{-1, 1} {
				at := w.at[dirIndex(direction)]
				if at == nil {
					continue
				}
				nid := neighbourID(*at, direction)
				if nid == "" {
					w.at[dirIndex(direction)] = nil
					continue
				}
				steps = append(steps, step{w, direction, nid})
				if _, ok := known[nid]; !ok && !need[nid] {
					need[nid] = true
					needed = append(needed, nid)
				}
			}
		}
		if len(steps) == 0 {
			break
		}
		if len(needed) > 0 {
			got, err := c.Vector.GetChunks(ctx, c.Scope, needed)
			if err != nil {
				return nil, err
			}
			for _, g := range got {
				if !c.Scope.Matches(g.Metadata) {
					continue
				}
				known[g.ID] = fromVector(g)
			}
		}
		for _, s := range steps {
			nb, ok := known[s.nid]
			if !ok {
				s.w.at[dirIndex(s.direction)] = nil
				continue
			}
			s.w.at[dirIndex(s.direction)] = &nb
			if sources[s.nid] {
				continue
			}
			found[s.w.source] = append(found[s.w.source], wire.ContextChunk{
				ChunkID: s.nid, Position: s.direction * hop, Content: nb.Content,
			})
		}
	}
	for _, ctxs := range found {
		sort.SliceStable(ctxs, func(a, b int) bool { return ctxs[a].Position < ctxs[b].Position })
	}
	return found, nil
}

// expandSources is query.py _expand_sources (844-878): one expandContext
// per collection over that collection's sources, concurrently, each with
// the SAME scope its retrieval legs used. Keys are (stamp, chunk id).
func (r *Retriever) expandSources(ctx context.Context, targets []target, scored []Scored, window int) (map[fuseKey][]wire.ContextChunk, error) {
	if window <= 0 || len(scored) == 0 {
		return nil, nil
	}
	type job struct {
		t      target
		subset []Scored
	}
	var jobs []job
	for _, t := range targets {
		var subset []Scored
		for _, s := range scored {
			if s.Collection == t.stamp {
				subset = append(subset, s)
			}
		}
		if t.c.Vector == nil || len(subset) == 0 {
			continue
		}
		jobs = append(jobs, job{t, subset})
	}
	if len(jobs) == 0 {
		return nil, nil
	}
	res, err := fanOut(ctx, len(jobs), "context expansion", func(ctx context.Context, i int) (map[string][]wire.ContextChunk, error) {
		return r.expandContext(ctx, jobs[i].t.c, jobs[i].subset, window)
	})
	if err != nil {
		return nil, err
	}
	out := map[fuseKey][]wire.ContextChunk{}
	for i, found := range res {
		for id, ctxs := range found {
			out[fuseKey{jobs[i].t.stamp, id}] = ctxs
		}
	}
	return out, nil
}
