// Package compare is the comparison run of docs/design/go-api-phase1.md
// section 6.3 (step P24): the same read requests against the tenant's Python
// API and a Go API on the same stores must return the same chunks in the same
// order. The equality rule lives in this file; the HTTP side in client.go and
// run.go; the query-file format and its generator in queries.go.
package compare

import (
	"fmt"
	"math"
	"reflect"
	"sort"

	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// Verdict is the per-request outcome (section 6.3 "Output").
type Verdict string

const (
	VerdictEqual        Verdict = "equal"
	VerdictTieReordered Verdict = "tie_reordered"
	VerdictTieAtCutoff  Verdict = "tie_at_cutoff"
	VerdictUnstable     Verdict = "unstable_baseline"
	VerdictMismatch     Verdict = "mismatch"
	VerdictError        Verdict = "error"
)

// severity orders verdicts for "worst over the repeats". unstable_baseline is
// decided separately (it excludes a request from the A-versus-B verdict).
func severity(v Verdict) int {
	switch v {
	case VerdictEqual:
		return 0
	case VerdictTieReordered:
		return 1
	case VerdictTieAtCutoff:
		return 2
	case VerdictMismatch:
		return 3
	case VerdictUnstable:
		return 4
	case VerdictError:
		return 5
	}
	return 6
}

// Item is one result in a comparable form. Score is nil for /v1/chunks,
// which carries none: every such item is its own tie group.
type Item struct {
	Collection     string
	ChunkID        string
	DocID          string
	Content        string
	Score          *float64
	Metadata       map[string]any
	Context        []wire.ContextChunk
	SymbolGlossary *string
}

// Key is the identity compared in order: (collection, chunk_id).
func (it Item) Key() string {
	if it.Collection == "" {
		return it.ChunkID
	}
	return it.Collection + "/" + it.ChunkID
}

// ItemsFromSources converts /v1/retrieve or /v1/query sources.
func ItemsFromSources(src []wire.Source) []Item {
	out := make([]Item, len(src))
	for i, s := range src {
		score := s.Score
		it := Item{ChunkID: s.ChunkID, DocID: s.DocID, Content: s.Content, Score: &score,
			Metadata: s.Metadata, Context: s.Context, SymbolGlossary: s.SymbolGlossary}
		if s.Collection != nil {
			it.Collection = *s.Collection
		}
		out[i] = it
	}
	return out
}

// ItemsFromChunks converts a /v1/chunks body.
func ItemsFromChunks(ch []wire.ChunkOut) []Item {
	out := make([]Item, len(ch))
	for i, c := range ch {
		out[i] = Item{ChunkID: c.ChunkID, DocID: c.DocID, Content: c.Content, Metadata: c.Metadata}
	}
	return out
}

// IDs lists the items' keys in order.
func IDs(items []Item) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.Key()
	}
	return out
}

// Group is a tie group: items [Start, End) of one list.
type Group struct{ Start, End int }

// TieGroups splits a ranked list into maximal runs of adjacent results whose
// scores differ by at most eps (adjacent differences, so a run can chain).
// Items without a score are singleton groups.
func TieGroups(items []Item, eps float64) []Group {
	var out []Group
	for i := 0; i < len(items); {
		j := i + 1
		for j < len(items) && items[j-1].Score != nil && items[j].Score != nil &&
			math.Abs(*items[j-1].Score-*items[j].Score) <= eps {
			j++
		}
		out = append(out, Group{i, j})
		i = j
	}
	return out
}

// ListResult is the outcome of comparing two ranked lists.
type ListResult struct {
	Verdict         Verdict
	FirstDiff       int // first differing rank, -1 when none
	Detail          string
	ReorderedGroups int
	// NeedsCutoff: everything before CutStart is equal under the rule, and the
	// final tie group, which the top_k boundary cuts on both sides, holds
	// different sets. Only a re-request with a larger top_k can decide it
	// (ResolveCutoff); until then the verdict is not final.
	NeedsCutoff bool
	CutStart    int
}

func mismatch(rank int, format string, args ...any) ListResult {
	return ListResult{Verdict: VerdictMismatch, FirstDiff: rank, Detail: fmt.Sprintf(format, args...)}
}

// CompareLists applies rules 2 and 3 of section 6.3 to two ranked lists.
// cutoff is the requested top_k (0 when the operation has none, /v1/chunks).
func CompareLists(a, b []Item, eps float64, cutoff int) ListResult {
	ga, gb := TieGroups(a, eps), TieGroups(b, eps)
	reordered := 0
	for k := 0; k < len(ga) || k < len(gb); k++ {
		if k >= len(ga) || k >= len(gb) {
			rank := min(len(a), len(b))
			return mismatch(rank, "result count differs: %d vs %d", len(a), len(b))
		}
		x, y := ga[k], gb[k]
		// Starts are equal here: every earlier group matched in extent.
		lastCut := cutoff > 0 && len(a) == cutoff && len(b) == cutoff &&
			x.End == len(a) && y.End == len(b)
		if x.End != y.End {
			return mismatch(firstKeyDiff(a, b, x.Start, max(x.End, y.End)),
				"tie groups at rank %d differ in extent: %d vs %d results", x.Start, x.End-x.Start, y.End-y.Start)
		}
		ia, ib := indexByKey(a[x.Start:x.End]), indexByKey(b[y.Start:y.End])
		// Rule 3 on every id both sides hold in this group.
		for i := x.Start; i < x.End; i++ {
			key := a[i].Key()
			j, ok := ib[key]
			if !ok {
				continue
			}
			if d := compareItem(a[i], b[y.Start+j], eps); d != "" {
				return mismatch(i, "%s: %s", key, d)
			}
		}
		sameSet := len(ia) == len(ib)
		for key := range ia {
			if _, ok := ib[key]; !ok {
				sameSet = false
				break
			}
		}
		if !sameSet {
			if lastCut {
				return ListResult{Verdict: VerdictTieAtCutoff, FirstDiff: x.Start,
					NeedsCutoff: true, CutStart: x.Start, ReorderedGroups: reordered,
					Detail: fmt.Sprintf("tie group at ranks %d-%d is cut by top_k=%d and holds different ids", x.Start, x.End-1, cutoff)}
			}
			return mismatch(firstKeyDiff(a, b, x.Start, x.End), "tie group at ranks %d-%d holds different ids", x.Start, x.End-1)
		}
		if firstKeyDiff(a, b, x.Start, x.End) >= 0 {
			reordered++
		}
	}
	if reordered > 0 {
		return ListResult{Verdict: VerdictTieReordered, FirstDiff: -1, ReorderedGroups: reordered,
			Detail: fmt.Sprintf("%d tie group(s) reordered", reordered)}
	}
	return ListResult{Verdict: VerdictEqual, FirstDiff: -1}
}

// ResolveCutoff decides a NeedsCutoff result from responses re-requested at
// extTopK > cutoff. The extended pair must itself compare equal under the rule
// over the ranks that matter; the "tie-extended set" C is the extended list's
// ids from the start of the group holding rank cutStart to the end of the
// group holding rank cutoff-1 (identical on both sides once the pair passed).
// Both sides' original ids from cutStart on must lie in C. A window whose
// group is cut again by extTopK cannot be decided and is a mismatch: R3 forbids
// letting a wrong port hide inside a tie.
func ResolveCutoff(origA, origB, extA, extB []Item, cutStart, cutoff, extTopK int, eps float64) ListResult {
	if extTopK <= cutoff {
		return mismatch(cutStart, "tie at cutoff top_k=%d cannot be extended (max top_k reached); unverifiable", cutoff)
	}
	if len(extA) < cutoff {
		return mismatch(cutStart, "extended request returned %d results, fewer than the original %d", len(extA), cutoff)
	}
	ga := TieGroups(extA, eps)
	gs, ge := groupOf(ga, cutStart), groupOf(ga, cutoff-1)
	winEnd := ge.End
	if winEnd == len(extA) && len(extA) == extTopK {
		return mismatch(cutStart, "tie group still cut at extended top_k=%d; unverifiable", extTopK)
	}
	r := CompareLists(extA, extB, eps, extTopK)
	switch {
	case r.NeedsCutoff && r.CutStart >= winEnd:
		// The extended pair disagrees only in its own final cut group,
		// beyond the window this check needs.
	case r.Verdict == VerdictMismatch || r.NeedsCutoff:
		return mismatch(cutStart, "extended (top_k=%d) responses differ at rank %d: %s", extTopK, r.FirstDiff, r.Detail)
	}
	window := map[string]bool{}
	for i := gs.Start; i < winEnd; i++ {
		window[extA[i].Key()] = true
	}
	for _, side := range []struct {
		name string
		orig []Item
	}{{"A", origA}, {"B", origB}} {
		orig := side.orig
		for i := cutStart; i < len(orig); i++ {
			if !window[orig[i].Key()] {
				return mismatch(i, "side %s id %s at rank %d is outside the tie-extended set at top_k=%d",
					side.name, orig[i].Key(), i, extTopK)
			}
		}
	}
	return ListResult{Verdict: VerdictTieAtCutoff, FirstDiff: cutStart,
		Detail: fmt.Sprintf("tie at cutoff top_k=%d verified against top_k=%d", cutoff, extTopK)}
}

func groupOf(gs []Group, rank int) Group {
	for _, g := range gs {
		if rank >= g.Start && rank < g.End {
			return g
		}
	}
	return Group{rank, rank + 1}
}

func indexByKey(items []Item) map[string]int {
	m := make(map[string]int, len(items))
	for i, it := range items {
		m[it.Key()] = i
	}
	return m
}

// firstKeyDiff is the first rank in [from, to) whose keys differ (a missing
// rank counts as different), or -1.
func firstKeyDiff(a, b []Item, from, to int) int {
	for i := from; i < to; i++ {
		if i >= len(a) || i >= len(b) || a[i].Key() != b[i].Key() {
			return i
		}
	}
	return -1
}

var spanKeys = []string{"start_char", "end_char"}

// compareItem is rule 3: score within eps, doc_id, content, metadata deep
// equal (numbers compare by value, since both are decoded to float64),
// start_char/end_char presence, context neighbours and symbol glossary.
func compareItem(a, b Item, eps float64) string {
	switch {
	case (a.Score == nil) != (b.Score == nil):
		return "score present on one side only"
	case a.Score != nil && math.Abs(*a.Score-*b.Score) > eps:
		return fmt.Sprintf("score %.17g vs %.17g (epsilon %g)", *a.Score, *b.Score, eps)
	case a.DocID != b.DocID:
		return fmt.Sprintf("doc_id %q vs %q", a.DocID, b.DocID)
	case a.Content != b.Content:
		return "content differs"
	}
	for _, k := range spanKeys {
		_, ina := a.Metadata[k]
		_, inb := b.Metadata[k]
		if ina != inb {
			return k + " present on one side only"
		}
	}
	if !jsonEqual(normMap(a.Metadata), normMap(b.Metadata)) {
		return "metadata differs: " + diffKeys(a.Metadata, b.Metadata)
	}
	if !reflect.DeepEqual(normCtx(a.Context), normCtx(b.Context)) {
		return "context differs"
	}
	if (a.SymbolGlossary == nil) != (b.SymbolGlossary == nil) ||
		(a.SymbolGlossary != nil && *a.SymbolGlossary != *b.SymbolGlossary) {
		return "symbol_glossary differs"
	}
	return ""
}

func normMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

func normCtx(c []wire.ContextChunk) []wire.ContextChunk {
	if len(c) == 0 {
		return nil
	}
	return c
}

func jsonEqual(a, b any) bool { return reflect.DeepEqual(a, b) }

// diffKeys names the metadata keys that differ (values are not printed:
// metadata can be large, and the report keeps both id lists instead).
func diffKeys(a, b map[string]any) string {
	var keys []string
	seen := map[string]bool{}
	for k, v := range a {
		seen[k] = true
		if w, ok := b[k]; !ok || !jsonEqual(v, w) {
			keys = append(keys, k)
		}
	}
	for k := range b {
		if !seen[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return fmt.Sprint(keys)
}
