package retrieval

import (
	"github.com/ragstack/ragstack/internal/tenantapi/filters"
	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// StampKey is retriever.py STAMP_KEY (520): Python writes the
// multi-collection stamp into a per-leg copy of the chunk's metadata so it
// survives a reranker, and _source_metadata strips it again. Go carries the
// stamp on Scored.Collection only (a rerank result is mapped back to its pool
// member by index, so nothing can lose it) and strips any key of this name
// from a source's metadata, as Python does on every path.
const StampKey = "_rs_collection"

// shaping is HybridRetriever.shape (retriever.py:214-238): boilerplate
// demotion, then the per-document cap. Both are stable demotions: every
// input element is in the output.
type shaping struct {
	maxPerDoc     int
	demote        bool
	isBoilerplate func(content string) bool
}

func (s shaping) active() bool { return s.maxPerDoc > 0 || s.demote }

func (s shaping) apply(in []Scored) []Scored {
	if s.demote {
		in = s.demoteBoilerplate(in)
	}
	if s.maxPerDoc > 0 {
		in = s.capPerDoc(in)
	}
	return in
}

// demoteBoilerplate is _demote_boilerplate (240-260): the ingest stamp
// metadata["is_boilerplate"] when it is a bool, else the classifier over the
// chunk text.
func (s shaping) demoteBoilerplate(in []Scored) []Scored {
	keep := make([]Scored, 0, len(in))
	var demoted []Scored
	for _, sc := range in {
		var flagged bool
		if b, ok := sc.Chunk.Metadata[filters.BoilerplateKey].(bool); ok {
			flagged = b
		} else {
			flagged = s.isBoilerplate(sc.Chunk.Content)
		}
		if flagged {
			demoted = append(demoted, sc)
		} else {
			keep = append(keep, sc)
		}
	}
	return append(keep, demoted...)
}

// capPerDoc is _cap_per_doc (262-278).
func (s shaping) capPerDoc(in []Scored) []Scored {
	seen := map[string]int{}
	keep := make([]Scored, 0, len(in))
	var overflow []Scored
	for _, sc := range in {
		seen[sc.Chunk.DocID]++
		if seen[sc.Chunk.DocID] <= s.maxPerDoc {
			keep = append(keep, sc)
		} else {
			overflow = append(overflow, sc)
		}
	}
	return append(keep, overflow...)
}

// sourceMetadata is api/routers/query.py _source_metadata (881-898): a copy
// of the metadata without the stamp key, plus start_char/end_char (only when
// end > start, and never overwriting a metadata key of that name).
func sourceMetadata(c Chunk) map[string]any {
	md := make(map[string]any, len(c.Metadata)+2)
	for k, v := range c.Metadata {
		md[k] = v
	}
	delete(md, StampKey)
	if c.EndChar > c.StartChar {
		if _, ok := md["start_char"]; !ok {
			md["start_char"] = c.StartChar
		}
		if _, ok := md["end_char"]; !ok {
			md["end_char"] = c.EndChar
		}
	}
	return md
}

// toSources is _to_sources (776-807).
func toSources(scored []Scored, ctx map[fuseKey][]wire.ContextChunk, includeGlossary bool) []wire.Source {
	out := make([]wire.Source, 0, len(scored))
	for _, r := range scored {
		src := wire.Source{
			DocID:    r.Chunk.DocID,
			ChunkID:  r.Chunk.ID,
			Content:  r.Chunk.Content,
			Score:    r.Score,
			Metadata: sourceMetadata(r.Chunk),
		}
		if c, ok := ctx[fuseKey{r.Collection, r.Chunk.ID}]; ok {
			src.Context = c
		}
		if r.Collection != "" {
			coll := r.Collection
			src.Collection = &coll
		}
		if includeGlossary {
			g := r.Chunk.SymbolGlossary
			src.SymbolGlossary = &g
		}
		out = append(out, src)
	}
	return out
}
