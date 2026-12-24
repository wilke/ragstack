package compare

import (
	"errors"
	"strings"
	"testing"

	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

func it(id string, score float64) Item {
	s := score
	return Item{ChunkID: id, DocID: "doc-" + id, Content: "text " + id, Score: &s,
		Metadata: map[string]any{"start_char": 0.0, "end_char": 10.0}}
}

func list(pairs ...any) []Item {
	var out []Item
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, it(pairs[i].(string), pairs[i+1].(float64)))
	}
	return out
}

func TestTieGroups(t *testing.T) {
	cases := []struct {
		name  string
		items []Item
		eps   float64
		want  []Group
	}{
		{"distinct", list("a", .9, "b", .8, "c", .7), 1e-9, []Group{{0, 1}, {1, 2}, {2, 3}}},
		{"exact tie", list("a", .9, "b", .5, "c", .5), 1e-9, []Group{{0, 1}, {1, 3}}},
		{"within eps", list("a", .5, "b", .5+5e-10), 1e-9, []Group{{0, 2}}},
		{"beyond eps", list("a", .5, "b", .5+5e-9), 1e-9, []Group{{0, 1}, {1, 2}}},
		// Adjacent differences chain: a-c differ by 1.6e-9 > eps but are one run.
		{"chained", list("a", .5, "b", .5+8e-10, "c", .5+1.6e-9), 1e-9, []Group{{0, 3}}},
		{"rerank eps", list("a", .71234567, "b", .71234597), 1e-6, []Group{{0, 2}}},
		{"no scores", ItemsFromChunks([]wire.ChunkOut{{ChunkID: "a"}, {ChunkID: "b"}}), 1e-9, []Group{{0, 1}, {1, 2}}},
		{"empty", nil, 1e-9, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := TieGroups(c.items, c.eps)
			if len(got) != len(c.want) {
				t.Fatalf("got %v want %v", got, c.want)
			}
			for i := range got {
				if got[i] != c.want[i] {
					t.Fatalf("got %v want %v", got, c.want)
				}
			}
		})
	}
}

func TestCompareLists(t *testing.T) {
	withContent := func(items []Item, i int, content string) []Item {
		out := append([]Item(nil), items...)
		out[i].Content = content
		return out
	}
	noSpan := func(items []Item, i int) []Item {
		out := append([]Item(nil), items...)
		out[i].Metadata = map[string]any{"end_char": 10.0}
		return out
	}
	base := list("a", .9, "b", .5, "c", .5, "d", .3)
	cases := []struct {
		name      string
		a, b      []Item
		eps       float64
		cutoff    int
		want      Verdict
		firstDiff int
		cut       bool
	}{
		{"identical", base, base, 1e-9, 5, VerdictEqual, -1, false},
		// R3, correct port that looks wrong: Elasticsearch broke a score tie
		// by internal doc order.
		{"reordered within exact tie", base, list("a", .9, "c", .5, "b", .5, "d", .3), 1e-9, 5, VerdictTieReordered, -1, false},
		// R3, correct port that looks wrong: float32 reranker jitter.
		{"reordered within rerank eps", list("a", .9, "b", .7000001, "c", .7000004), list("a", .9, "c", .7000003, "b", .7000002), 1e-6, 5, VerdictTieReordered, -1, false},
		{"same jitter under fused eps", list("a", .9, "b", .7000001, "c", .7000004), list("a", .9, "c", .7000003, "b", .7000002), 1e-9, 5, VerdictMismatch, 1, false},
		{"reordered across scores", base, list("b", .5, "a", .9, "c", .5, "d", .3), 1e-9, 5, VerdictMismatch, 0, false},
		{"score drift beyond eps", base, list("a", .9, "b", .5, "c", .5, "d", .3000001), 1e-9, 5, VerdictMismatch, 3, false},
		{"missing chunk", base, list("a", .9, "b", .5, "c", .5), 1e-9, 5, VerdictMismatch, 3, false},
		{"extra chunk", list("a", .9), list("a", .9, "b", .8), 1e-9, 5, VerdictMismatch, 1, false},
		// R3, wrong port hidden inside a tie: same scores, one id swapped for
		// another the baseline never returned.
		{"foreign id inside tie", base, list("a", .9, "c", .5, "z", .5, "d", .3), 1e-9, 5, VerdictMismatch, 1, false},
		// R3, wrong port hidden inside a tie: ids agree as a set but the
		// content behind one differs.
		{"wrong content inside tie", base, withContent(list("a", .9, "c", .5, "b", .5, "d", .3), 2, "other"), 1e-9, 5, VerdictMismatch, 1, false},
		// R3: a wrong port that splits a tie by a score shift > eps.
		{"tie split by score", base, list("a", .9, "c", .5, "b", .4999, "d", .3), 1e-9, 5, VerdictMismatch, 1, false},
		{"span presence", base, noSpan(base, 3), 1e-9, 5, VerdictMismatch, 3, false},
		{"collection is part of the id", []Item{{Collection: "x", ChunkID: "a", Score: ptr(.5)}},
			[]Item{{Collection: "y", ChunkID: "a", Score: ptr(.5)}}, 1e-9, 5, VerdictMismatch, 0, false},
		// Cutoff rule: the final tie group touches top_k on both sides.
		{"tie cut by top_k", list("a", .9, "b", .5, "c", .5), list("a", .9, "b", .5, "d", .5), 1e-9, 3, VerdictTieAtCutoff, 1, true},
		{"tie at end but under top_k", list("a", .9, "b", .5, "c", .5), list("a", .9, "b", .5, "d", .5), 1e-9, 5, VerdictMismatch, 2, false},
		{"tie at cutoff same set", list("a", .9, "b", .5, "c", .5), list("a", .9, "c", .5, "b", .5), 1e-9, 3, VerdictTieReordered, -1, false},
		{"diff before the cut group", list("a", .9, "b", .5, "c", .5), list("z", .9, "b", .5, "d", .5), 1e-9, 3, VerdictMismatch, 0, false},
		{"chunks order is strict", ItemsFromChunks([]wire.ChunkOut{{ChunkID: "a"}, {ChunkID: "b"}}),
			ItemsFromChunks([]wire.ChunkOut{{ChunkID: "b"}, {ChunkID: "a"}}), 1e-9, 0, VerdictMismatch, 0, false},
		{"both empty", nil, nil, 1e-9, 5, VerdictEqual, -1, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := CompareLists(c.a, c.b, c.eps, c.cutoff)
			if got.Verdict != c.want || got.FirstDiff != c.firstDiff || got.NeedsCutoff != c.cut {
				t.Fatalf("got %+v, want verdict %s firstDiff %d cut %v", got, c.want, c.firstDiff, c.cut)
			}
		})
	}
}

func ptr(f float64) *float64 { return &f }

func TestResolveCutoff(t *testing.T) {
	origA := list("a", .9, "b", .5, "c", .5)
	origB := list("a", .9, "b", .5, "d", .5)
	extA := list("a", .9, "b", .5, "c", .5, "d", .5, "e", .3, "f", .2)
	cases := []struct {
		name         string
		oa, ob       []Item
		ea, eb       []Item
		ext          int
		want         Verdict
		detailSubstr string
	}{
		{"verified", origA, origB, extA, list("a", .9, "d", .5, "c", .5, "b", .5, "e", .3, "f", .2), 6, VerdictTieAtCutoff, "verified"},
		// R3, wrong port hidden at the cutoff: z has the tie score but is not
		// in the tie-extended set.
		{"foreign id at the cut", origA, list("a", .9, "b", .5, "z", .5), extA, extA, 6, VerdictMismatch, "outside the tie-extended set"},
		{"still cut at extended top_k", origA, origB,
			list("a", .9, "b", .5, "c", .5, "d", .5, "e", .5, "f", .5),
			list("a", .9, "b", .5, "c", .5, "d", .5, "e", .5, "f", .5), 6, VerdictMismatch, "unverifiable"},
		{"cannot extend past max", origA, origB, nil, nil, 3, VerdictMismatch, "max top_k"},
		{"extended pair differs in window", origA, origB, extA, list("a", .9, "b", .5, "c", .5, "z", .5, "e", .3, "f", .2), 6, VerdictMismatch, "extended"},
		{"extended pair differs only past window", origA, origB,
			list("a", .9, "b", .5, "c", .5, "d", .5, "e", .3, "f", .1, "g", .1),
			list("a", .9, "c", .5, "b", .5, "d", .5, "e", .3, "f", .1, "h", .1), 7, VerdictTieAtCutoff, "verified"},
		{"extended shorter than original", origA, origB, list("a", .9), list("a", .9), 6, VerdictMismatch, "fewer"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ResolveCutoff(c.oa, c.ob, c.ea, c.eb, 1, 3, c.ext, 1e-9)
			if got.Verdict != c.want || !strings.Contains(got.Detail, c.detailSubstr) {
				t.Fatalf("got %+v, want %s containing %q", got, c.want, c.detailSubstr)
			}
		})
	}
}

func TestCompareResponses(t *testing.T) {
	ok := func(body string) Response { return DecodeResponse(OpRetrieve, 200, []byte(body)) }
	errResp := func(status int, body string) Response { return DecodeResponse(OpRetrieve, status, []byte(body)) }
	src := `{"sources":[{"doc_id":"d","chunk_id":"a","content":"x","score":0.5,"metadata":{"n":1}}]}`
	cases := []struct {
		name string
		a, b Response
		want Verdict
	}{
		{"equal bodies", ok(src), ok(src), VerdictEqual},
		{"1 vs 1.0 in metadata", ok(src), ok(strings.Replace(src, `"n":1`, `"n":1.0`, 1)), VerdictEqual},
		{"metadata differs", ok(src), ok(strings.Replace(src, `"n":1`, `"n":2`, 1)), VerdictMismatch},
		{"transport error", ok(src), Response{Err: errors.New("dial refused")}, VerdictError},
		{"5xx on one side", ok(src), errResp(500, `{"detail":"boom"}`), VerdictError},
		{"503 on both", errResp(503, `{"detail":"x","reason":"timeout"}`), errResp(503, `{"detail":"x","reason":"timeout"}`), VerdictError},
		{"429 on one side", ok(src), errResp(429, `{"detail":"slow down"}`), VerdictError},
		{"200 vs 404", ok(src), errResp(404, `{"detail":"Collection not found"}`), VerdictMismatch},
		{"same 404", errResp(404, `{"detail":"Collection not found"}`), errResp(404, `{"detail":"Collection not found"}`), VerdictEqual},
		{"404 detail differs", errResp(404, `{"detail":"Collection not found"}`), errResp(404, `{"detail":"nope"}`), VerdictMismatch},
		{"400 reason differs", errResp(400, `{"detail":"x","reason":"embedding_input_too_long"}`), errResp(400, `{"detail":"x"}`), VerdictMismatch},
		{"422 loc/type equal, msg differs",
			errResp(422, `{"detail":[{"type":"int_type","loc":["body","top_k"],"msg":"Input should be a valid integer"}]}`),
			errResp(422, `{"detail":[{"type":"int_type","loc":["body","top_k"],"msg":"top_k: not an int"}]}`), VerdictEqual},
		{"422 loc differs",
			errResp(422, `{"detail":[{"type":"int_type","loc":["body","top_k"],"msg":"m"}]}`),
			errResp(422, `{"detail":[{"type":"int_type","loc":["body","context_window"],"msg":"m"}]}`), VerdictMismatch},
		{"degraded set equal, order and dupes ignored",
			ok(`{"sources":[],"degraded":[{"component":"rerank","reason":"a"},{"component":"graph","reason":"b"}]}`),
			ok(`{"sources":[],"degraded":[{"component":"graph","reason":"c"},{"component":"rerank","reason":"d"},{"component":"rerank","reason":"e"}]}`), VerdictEqual},
		{"degraded differs", ok(`{"sources":[],"degraded":[{"component":"rerank","reason":"a"}]}`), ok(`{"sources":[]}`), VerdictMismatch},
		{"undecodable 200", ok(src), ok(`{"sources":`), VerdictError},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := CompareResponses(c.a, c.b, DefaultEpsilons, 5)
			if got.Verdict != c.want {
				t.Fatalf("got %+v, want %s", got, c.want)
			}
		})
	}
}

// The reranker epsilon applies only when a reranker scored the response.
func TestEpsilonFollowsReranker(t *testing.T) {
	a := `{"sources":[{"doc_id":"d","chunk_id":"a","content":"x","score":0.7000001,"metadata":{}}]%s}`
	b := `{"sources":[{"doc_id":"d","chunk_id":"a","content":"x","score":0.7000004,"metadata":{}}]%s}`
	fused := CompareResponses(DecodeResponse(OpRetrieve, 200, []byte(strings.Replace(a, "%s", "", 1))),
		DecodeResponse(OpRetrieve, 200, []byte(strings.Replace(b, "%s", "", 1))), DefaultEpsilons, 5)
	if fused.Verdict != VerdictMismatch {
		t.Fatalf("fused scores 3e-7 apart must mismatch, got %+v", fused)
	}
	rm := `,"reranker_model":"bge"`
	rr := CompareResponses(DecodeResponse(OpRetrieve, 200, []byte(strings.Replace(a, "%s", rm, 1))),
		DecodeResponse(OpRetrieve, 200, []byte(strings.Replace(b, "%s", rm, 1))), DefaultEpsilons, 5)
	if rr.Verdict != VerdictEqual {
		t.Fatalf("reranker scores 3e-7 apart are equal under 1e-6, got %+v", rr)
	}
}
