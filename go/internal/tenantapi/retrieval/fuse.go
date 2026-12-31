package retrieval

import "sort"

// Chunk is ragstack.models.Chunk as the read path carries it: what a leg
// returned, before shaping into a wire.Source. Metadata is shared with the
// store's decoded value and is never mutated here.
type Chunk struct {
	ID             string
	DocID          string
	Content        string
	StartChar      int64
	EndChar        int64
	Metadata       map[string]any
	SymbolGlossary string
}

// Scored is ragstack.models.ScoredChunk: a chunk, its score and the
// multi-collection stamp. Collection "" is Python's None (the
// single-collection path); registry ids are never empty.
type Scored struct {
	Chunk      Chunk
	Score      float64
	Collection string
}

type fuseKey struct {
	collection string
	id         string
}

// Fuse is scoring/scorers.py RRFScorer.fuse (61-87), statement for
// statement:
//
//   - identity is (collection, chunk id);
//   - every list contributes 1/(k + rank + 1), rank from 0, summed in float64
//     in list order then rank order, so equal inputs give bit-equal sums;
//   - the chunk object kept for a key is the one from the LAST list that
//     contains it (Python's chunks[key] = scored.chunk on every hit);
//   - the result is sorted by score descending with a STABLE sort, so ties
//     keep first-insertion order (Python's dict insertion order under
//     sorted(..., reverse=True), which is stable);
//   - incoming scores are discarded.
//
// Fuse is applied even to a single list (RRF is always applied).
func Fuse(k int, lists [][]Scored) []Scored {
	index := map[fuseKey]int{}
	var keys []fuseKey
	var scores []float64
	var chunks []Chunk
	for _, ranked := range lists {
		for rank, s := range ranked {
			key := fuseKey{s.Collection, s.Chunk.ID}
			i, ok := index[key]
			if !ok {
				i = len(keys)
				index[key] = i
				keys = append(keys, key)
				scores = append(scores, 0.0)
				chunks = append(chunks, Chunk{})
			}
			scores[i] = scores[i] + 1.0/float64(k+rank+1)
			chunks[i] = s.Chunk
		}
	}
	out := make([]Scored, len(keys))
	for i, key := range keys {
		out[i] = Scored{Chunk: chunks[i], Score: scores[i], Collection: key.collection}
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].Score > out[b].Score })
	return out
}
