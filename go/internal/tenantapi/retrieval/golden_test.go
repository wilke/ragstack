package retrieval

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/tenantapi/rerank"
	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// testdata/golden.json is written by testdata/gen_golden.py from the Python
// code (RRFScorer.fuse, HybridRetriever, MultiCollectionRetriever and the
// router's _retrieve_fused / _glossary_for_sources / _expand_sources /
// _to_sources over in-process fakes). Float comparison: EXACT, by bits
// (math.Float64bits); the generator writes fused scores as float.hex() and
// the response through json.dumps (repr, which round-trips).

type fxRRFEntry struct {
	ID         string  `json:"id"`
	Collection *string `json:"collection"`
	Doc        string  `json:"doc"`
}

type fxFused struct {
	ID         string  `json:"id"`
	Collection *string `json:"collection"`
	Content    string  `json:"content"`
	ScoreHex   string  `json:"score_hex"`
}

type fxRRF struct {
	K     int            `json:"k"`
	Lists [][]fxRRFEntry `json:"lists"`
	Fused []fxFused      `json:"fused"`
}

type fxReranker struct {
	Model           string  `json:"model"`
	IncludeGlossary bool    `json:"include_glossary"`
	Fail            *string `json:"fail"`
}

type fxCase struct {
	Name   string `json:"name"`
	Config struct {
		Multiplier       int     `json:"multiplier"`
		RerankCandidates int     `json:"rerank_candidates"`
		MaxPerDoc        int     `json:"max_per_doc"`
		Demote           bool    `json:"demote"`
		GlossaryTimeout  float64 `json:"glossary_timeout"`
	} `json:"config"`
	Request struct {
		Query                 string      `json:"query"`
		Variants              []string    `json:"variants"`
		TopK                  int         `json:"top_k"`
		Mode                  string      `json:"mode"`
		Multi                 bool        `json:"multi"`
		Rerank                *bool       `json:"rerank"`
		RerankCandidates      *int        `json:"rerank_candidates"`
		Reranker              *fxReranker `json:"reranker"`
		RerankRequired        bool        `json:"rerank_required"`
		ContextWindow         int         `json:"context_window"`
		IncludeSymbolGlossary bool        `json:"include_symbol_glossary"`
	} `json:"request"`
	Collections []fxCollection `json:"collections"`
	Readable    []string       `json:"readable"`
	Expect      struct {
		Response *json.RawMessage `json:"response"`
		Error    *struct {
			Class   string `json:"class"`
			Message string `json:"message"`
			Status  *int   `json:"status"`
		} `json:"error"`
		VectorCalls    [][]any             `json:"vector_calls"`
		TextCalls      [][]any             `json:"text_calls"`
		GetChunksCalls [][]json.RawMessage `json:"get_chunks_calls"`
		GlossaryCalls  [][]json.RawMessage `json:"glossary_calls"`
		RerankPassages [][]string          `json:"rerank_passages"`
	} `json:"expect"`
}

type goldenFile struct {
	RRF         []fxRRF         `json:"rrf"`
	Pipeline    []fxCase        `json:"pipeline"`
	Boilerplate map[string]bool `json:"boilerplate"`
}

var (
	goldenOnce sync.Once
	golden     goldenFile
	goldenErr  error
)

func loadGolden(t *testing.T) *goldenFile {
	t.Helper()
	goldenOnce.Do(func() {
		raw, err := os.ReadFile("testdata/golden.json")
		if err != nil {
			goldenErr = err
			return
		}
		goldenErr = json.Unmarshal(raw, &golden)
	})
	if goldenErr != nil {
		t.Fatal(goldenErr)
	}
	return &golden
}

func strOrEmpty(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func TestGoldenRRF(t *testing.T) {
	g := loadGolden(t)
	if len(g.RRF) < 300 {
		t.Fatalf("only %d RRF cases", len(g.RRF))
	}
	ties, empties := 0, 0
	for n, c := range g.RRF {
		lists := make([][]Scored, len(c.Lists))
		for li, l := range c.Lists {
			if len(l) == 0 {
				empties++
			}
			for _, e := range l {
				lists[li] = append(lists[li], Scored{
					Chunk:      Chunk{ID: e.ID, DocID: e.Doc, Content: "L" + strconv.Itoa(li) + ":" + e.ID},
					Score:      0.5,
					Collection: strOrEmpty(e.Collection),
				})
			}
		}
		got := Fuse(c.K, lists)
		if len(got) != len(c.Fused) {
			t.Fatalf("case %d: %d fused, Python %d", n, len(got), len(c.Fused))
		}
		for i, want := range c.Fused {
			ws, err := strconv.ParseFloat(want.ScoreHex, 64)
			if err != nil {
				t.Fatalf("case %d: bad hex %q: %v", n, want.ScoreHex, err)
			}
			g := got[i]
			if g.Chunk.ID != want.ID || g.Collection != strOrEmpty(want.Collection) || g.Chunk.Content != want.Content ||
				math.Float64bits(g.Score) != math.Float64bits(ws) {
				t.Fatalf("case %d pos %d: got (%q,%q,%q,%x) want (%q,%q,%q,%s)", n, i,
					g.Collection, g.Chunk.ID, g.Chunk.Content, math.Float64bits(g.Score),
					strOrEmpty(want.Collection), want.ID, want.Content, want.ScoreHex)
			}
			if i > 0 && c.Fused[i-1].ScoreHex == want.ScoreHex {
				ties++
			}
		}
	}
	if ties < 100 || empties < 20 {
		t.Fatalf("golden too easy: %d adjacent ties, %d empty lists", ties, empties)
	}
	t.Logf("%d RRF cases, %d adjacent ties, %d empty lists: all bit-equal", len(g.RRF), ties, empties)
}

func buildCase(t *testing.T, g *goldenFile, c *fxCase) (*Retriever, Request, *calls) {
	t.Helper()
	cfg := Config{
		RRFK:                60,
		CandidateMultiplier: c.Config.Multiplier,
		RerankCandidates:    c.Config.RerankCandidates,
		MaxPerDoc:           c.Config.MaxPerDoc,
		DemoteBoilerplate:   c.Config.Demote,
		IsBoilerplate: func(content string) bool {
			v, ok := g.Boilerplate[content]
			if !ok {
				panic("content not in the golden boilerplate table: " + content)
			}
			return v
		},
		GlossaryTimeout: time.Duration(c.Config.GlossaryTimeout * float64(time.Second)),
		Logger:          quietLog,
	}
	r, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cl := newCalls()
	rq := c.Request
	req := Request{
		Query: rq.Query, Variants: rq.Variants, TopK: rq.TopK, Mode: rq.Mode, Multi: rq.Multi,
		Rerank: rq.Rerank, RerankCandidates: rq.RerankCandidates, RerankRequired: rq.RerankRequired,
		ContextWindow: rq.ContextWindow, IncludeSymbolGlossary: rq.IncludeSymbolGlossary,
	}
	if rq.Reranker != nil {
		req.Reranker = &FakeReranker{model: rq.Reranker.Model, include: rq.Reranker.IncludeGlossary,
			fail: strOrEmpty(rq.Reranker.Fail), calls: cl}
	}
	for _, col := range c.Collections {
		req.Collections = append(req.Collections, Collection{
			ID:       col.ID,
			Vector:   newFakeVector(col, rq.Variants, cl),
			Text:     newFakeText(col, cl),
			Embedder: fakeEmbedder{rq.Variants},
			Scope:    mustScope(t, col.ID, c.Readable...),
		})
	}
	return r, req, cl
}

func normJSON(t *testing.T, raw []byte) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func callStrings(calls [][]any) []string {
	out := make([]string, len(calls))
	for i, c := range calls {
		out[i] = callKey(c[0].(string), c[1].(string), int(c[2].(float64)))
	}
	sort.Strings(out)
	return out
}

func perCollection(t *testing.T, raw [][]json.RawMessage) map[string][][]string {
	out := map[string][][]string{}
	for _, c := range raw {
		var cid string
		var ids []string
		if err := json.Unmarshal(c[0], &cid); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(c[1], &ids); err != nil {
			t.Fatal(err)
		}
		out[cid] = append(out[cid], ids)
	}
	return out
}

func eqStrings(a, b []string) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	return reflect.DeepEqual(a, b)
}

func TestGoldenPipeline(t *testing.T) {
	g := loadGolden(t)
	var nOK, nErr, nMulti, nRerank, nDegraded, nContext, nShaping int
	for i := range g.Pipeline {
		c := &g.Pipeline[i]
		t.Run(c.Name, func(t *testing.T) {
			r, req, cl := buildCase(t, g, c)
			res, err := r.Retrieve(context.Background(), req)
			if c.Expect.Error != nil {
				nErr++
				want := c.Expect.Error
				if err == nil {
					t.Fatalf("Python failed with %s %q; Go succeeded", want.Class, want.Message)
				}
				switch want.Class {
				case "RerankUnavailable":
					var ue *rerank.UnavailableError
					if !errors.As(err, &ue) {
						t.Fatalf("want *rerank.UnavailableError, got %T %v", err, err)
					}
					// Python names an unnamed reranker by its class; Go by %T.
					msg := strings.ReplaceAll(err.Error(), "*retrieval.FakeReranker", "FakeReranker")
					if msg != want.Message {
						t.Fatalf("message\n got %q\nwant %q", msg, want.Message)
					}
				case "HTTPException":
					var re *rerank.RequestError
					if !errors.As(err, &re) || re.Status != *want.Status || re.Detail != want.Message {
						t.Fatalf("got %T %v, want %d %q", err, err, *want.Status, want.Message)
					}
				default:
					t.Fatalf("unexpected Python error class %s", want.Class)
				}
			} else {
				if err != nil {
					t.Fatalf("Go failed: %v", err)
				}
				nOK++
				resp := wire.RetrieveResponse{Sources: res.Sources, Degraded: res.Degraded}
				if res.RerankerModel != "" {
					m := res.RerankerModel
					resp.RerankerModel = &m
				}
				gotRaw, err := json.Marshal(resp)
				if err != nil {
					t.Fatal(err)
				}
				got, want := normJSON(t, gotRaw), normJSON(t, *c.Expect.Response)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("response differs\n got %s\nwant %s", gotRaw, *c.Expect.Response)
				}
				if len(res.Degraded) > 0 {
					nDegraded++
				}
				if strings.Contains(string(gotRaw), `"context":`) {
					nContext++
				}
			}
			if gv, wv := cl.sortedVector(), callStrings(c.Expect.VectorCalls); !eqStrings(gv, wv) {
				t.Fatalf("vector calls\n got %v\nwant %v", gv, wv)
			}
			if gt, wt := cl.sortedText(), callStrings(c.Expect.TextCalls); !eqStrings(gt, wt) {
				t.Fatalf("text calls\n got %v\nwant %v", gt, wt)
			}
			if want := perCollection(t, c.Expect.GetChunksCalls); !(len(want) == 0 && len(cl.get) == 0) && !reflect.DeepEqual(cl.get, want) {
				t.Fatalf("get_chunks calls\n got %v\nwant %v", cl.get, want)
			}
			if want := perCollection(t, c.Expect.GlossaryCalls); !(len(want) == 0 && len(cl.glossary) == 0) && !reflect.DeepEqual(cl.glossary, want) {
				t.Fatalf("glossary calls\n got %v\nwant %v", cl.glossary, want)
			}
			if !(len(cl.passages) == 0 && len(c.Expect.RerankPassages) == 0) && !reflect.DeepEqual(cl.passages, c.Expect.RerankPassages) {
				t.Fatalf("rerank passages\n got %q\nwant %q", cl.passages, c.Expect.RerankPassages)
			}
			if c.Request.Multi && len(c.Collections) > 1 {
				nMulti++
			}
			if len(c.Expect.RerankPassages) > 0 {
				nRerank++
			}
			if c.Config.MaxPerDoc > 0 || c.Config.Demote {
				nShaping++
			}
		})
	}
	t.Logf("%d pipeline cases: %d responses equal, %d errors equal; %d multi-collection (>1), %d reranked, %d degraded, %d with context, %d shaping",
		len(g.Pipeline), nOK, nErr, nMulti, nRerank, nDegraded, nContext, nShaping)
}
