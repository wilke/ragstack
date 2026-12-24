package text

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func cannedStore(t *testing.T, status int, body string) (Store, *recorder) {
	t.Helper()
	rec := newRecorder(t)
	rec.respond = func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
	return storeAt(t, rec.URL, "ragstack", 0, false), rec
}

func TestDecodeSearchHits(t *testing.T) {
	st, _ := cannedStore(t, 200, `{"hits":{"total":{"value":7,"relation":"gte"},"hits":[
	  {"_id":"acme:c1","_score":3.5,"_source":{"chunk_id":"c1","doc_id":"d1","content":"hello",
	     "start_char":10,"end_char":20,"metadata":{"tenant_id":"acme","year":2025,"w":2025.0},
	     "symbol_glossary":"Qb = breathing rate"}},
	  {"_id":"acme:c2","_score":1,"_source":{}},
	  {"_id":"x:c3","_score":0.5,"_source":{"chunk_id":null,"doc_id":42,"content":"",
	     "start_char":null,"end_char":"7","metadata":null,"symbol_glossary":null}},
	  {"_id":"x:c4","_score":0.25,"_source":{"start_char":3.9,"end_char":true,"doc_id":1.5,"chunk_id":false}}
	]}}`)
	res, err := st.Search(context.Background(), "q", 5, scoped(t, "{}", false, tset{"acme"}))
	if err != nil {
		t.Fatal(err)
	}
	if !res.TotalKnown || res.Total != 7 || res.TotalRelation != "gte" {
		t.Fatalf("total %+v", res)
	}
	want := []Hit{
		{ChunkID: "c1", DocID: "d1", Content: "hello", StartChar: 10, EndChar: 20,
			Metadata:       map[string]any{"tenant_id": "acme", "year": json.Number("2025"), "w": json.Number("2025.0")},
			SymbolGlossary: "Qb = breathing rate", Score: 3.5},
		// missing fields: chunk_id falls back to _id, tenant_id to "default"
		{ChunkID: "acme:c2", Metadata: map[string]any{"tenant_id": "default"}, Score: 1},
		// Python's str()/int(... or 0) on odd values
		{ChunkID: "None", DocID: "42", EndChar: 7, Metadata: map[string]any{"tenant_id": "default"}, Score: 0.5},
		{ChunkID: "False", DocID: "1.5", StartChar: 3, EndChar: 1, Metadata: map[string]any{"tenant_id": "default"}, Score: 0.25},
	}
	if !reflect.DeepEqual(res.Hits, want) {
		t.Fatalf("hits\n got %#v\nwant %#v", res.Hits, want)
	}
}

func TestDecodeTotalShapes(t *testing.T) {
	for body, want := range map[string]SearchResult{
		`{"hits":{"total":12,"hits":[]}}`:                                {Hits: []Hit{}, Total: 12, TotalRelation: "eq", TotalKnown: true},
		`{"hits":{"total":{"value":3,"relation":"eq"},"hits":[]}}`:       {Hits: []Hit{}, Total: 3, TotalRelation: "eq", TotalKnown: true},
		`{"hits":{"hits":[]}}`:                                           {Hits: []Hit{}},
		`{"hits":{"total":null,"hits":[]},"_shards":{"failed":0}}`:       {Hits: []Hit{}},
		`{"hits":{"total":{"value":10000,"relation":"gte"},"hits":[]}} `: {Hits: []Hit{}, Total: 10000, TotalRelation: "gte", TotalKnown: true},
	} {
		got, err := decodeSearch([]byte(body))
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v %v", body, got, err)
		}
	}
}

func TestDecodeSearchErrors(t *testing.T) {
	for body, kind := range map[string]Kind{
		`not json`:   KindStore,
		`[1,2]`:      KindStore,
		`{"took":1}`: KindBadResponse,
		`{"hits":{"hits":[{"_id":"a","_score":1}]}}`:                              KindBadResponse, // no _source
		`{"hits":{"hits":[{"_source":{},"_score":1}]}}`:                           KindBadResponse, // no _id
		`{"hits":{"hits":[{"_id":"a","_score":null,"_source":{}}]}}`:              KindBadResponse,
		`{"hits":{"hits":[{"_id":"a","_score":1,"_source":{"start_char":"x"}}]}}`: KindBadResponse,
		`{"hits":{"hits":[{"_id":"a","_score":1,"_source":{"metadata":[1]}}]}}`:   KindBadResponse,
	} {
		st, _ := cannedStore(t, 200, body)
		_, err := st.Search(context.Background(), "q", 5, scoped(t, "{}", false, tset{"acme"}))
		var e *Error
		if !errors.As(err, &e) || e.Kind != kind {
			t.Errorf("%s: err %v, want kind %v", body, err, kind)
		}
	}
}

func TestDecodeCount(t *testing.T) {
	st, _ := cannedStore(t, 200, `{"count":1234,"_shards":{"total":1}}`)
	n, err := st.CountTenants(context.Background(), scoped(t, "{}", false, tset{"acme"}))
	if err != nil || n != 1234 {
		t.Fatalf("%d %v", n, err)
	}
	st, _ = cannedStore(t, 200, `{"_shards":{}}`)
	if _, err := st.CountTenants(context.Background(), scoped(t, "{}", false, tset{"acme"})); !errors.Is(err, ErrBadResponse) {
		t.Fatalf("missing count: %v", err)
	}
}

func listResponse(afterKey string, buckets ...string) string {
	return `{"aggregations":{"docs":{` + afterKey + `"buckets":[` + strings.Join(buckets, ",") + `]}}}`
}

func bucket(docID string, n int, meta string) string {
	hits := `[]`
	if meta != "" {
		hits = `[{"_id":"x","_source":{"doc_id":"` + docID + `","metadata":` + meta + `}}]`
	}
	return `{"key":{"doc_id":"` + docID + `"},"doc_count":` + itoa(n) + `,"exemplar":{"hits":{"total":{"value":1},"hits":` + hits + `}}}`
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

// The composite after_key becomes the next cursor only on a full page, and
// that cursor, sent back, is the next request's composite.after.
func TestListDocumentsCursorRoundTrip(t *testing.T) {
	rec := newRecorder(t)
	pages := []string{
		listResponse(`"after_key":{"doc_id":"café/2"},`,
			bucket("café/1", 3, `{"tenant_id":"acme","title":"T","source_path":"/p/a.pdf","chunk_index":4,"content":"x","doc_id":"d"}`),
			bucket("café/2", 1, `{"filename":"b.pdf","prev_chunk_id":"p"}`)),
		listResponse(`"after_key":{"doc_id":"z"},`, bucket("z", 2, "")), // short page, exemplar gone
	}
	call := 0
	rec.respond = func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		_, _ = io.WriteString(w, pages[call])
		call++
	}
	st := storeAt(t, rec.URL, "ragstack", 0, false)
	s := scoped(t, "{}", false, tset{"acme", "public"})
	p1, err := st.ListDocuments(context.Background(), s, 2, "")
	if err != nil {
		t.Fatal(err)
	}
	wantDocs := []DocumentSummary{
		{DocID: "café/1", Source: "/p/a.pdf", ChunkCount: 3, Metadata: map[string]any{"tenant_id": "acme", "title": "T", "source_path": "/p/a.pdf"}},
		{DocID: "café/2", Source: "b.pdf", ChunkCount: 1, Metadata: map[string]any{"filename": "b.pdf"}},
	}
	if !reflect.DeepEqual(p1.Documents, wantDocs) {
		t.Fatalf("docs %#v", p1.Documents)
	}
	if p1.NextCursor != EncodeCursor("café/2") {
		t.Fatalf("cursor %q", p1.NextCursor)
	}
	rec.take(t)
	p2, err := st.ListDocuments(context.Background(), s, 2, p1.NextCursor)
	if err != nil {
		t.Fatal(err)
	}
	req := rec.one(t)
	if !strings.Contains(req.Body, `"after":{"doc_id":"café/2"}`) {
		t.Fatalf("after not sent: %s", req.Body)
	}
	if len(p2.Documents) != 0 || p2.NextCursor != "" {
		t.Fatalf("short page: %+v", p2)
	}
}

func TestListDocumentsFullPageWithSkippedBucketAdvances(t *testing.T) {
	st, _ := cannedStore(t, 200, listResponse(`"after_key":{"doc_id":"b"},`,
		bucket("a", 1, `{}`), bucket("b", 1, "")))
	p, err := st.ListDocuments(context.Background(), scoped(t, "{}", false, tset{"acme"}), 2, "")
	if err != nil || len(p.Documents) != 1 || p.NextCursor != EncodeCursor("b") {
		t.Fatalf("%+v %v", p, err)
	}
}

// A 200 listing reply without aggregations.docs.buckets is not an answer
// to the composite request: bad_response, as count treats a missing
// "count", never a silently empty page (Python's .get defaults would give
// one). An empty buckets list is still the empty page.
func TestListDocumentsMissingAggregationIsBadResponse(t *testing.T) {
	for _, body := range []string{
		`{"hits":{"hits":[]}}`,
		`{"aggregations":{}}`,
		`{"aggregations":{"docs":{}}}`,
		`{"aggregations":{"docs":{"after_key":{"doc_id":"x"}}}}`,
	} {
		st, _ := cannedStore(t, 200, body)
		p, err := st.ListDocuments(context.Background(), scoped(t, "{}", false, tset{"acme"}), 2, "")
		var e *Error
		if !errors.As(err, &e) || e.Kind != KindBadResponse || e.Unavailable() {
			t.Errorf("%s: %+v %v", body, p, err)
		}
	}
	st, _ := cannedStore(t, 200, `{"aggregations":{"docs":{"buckets":[]}}}`)
	if p, err := st.ListDocuments(context.Background(), scoped(t, "{}", false, tset{"acme"}), 2, ""); err != nil ||
		len(p.Documents) != 0 || p.NextCursor != "" {
		t.Fatalf("%+v %v", p, err)
	}
}

func TestListDocumentsMalformedCursorSendsNothing(t *testing.T) {
	rec := newRecorder(t)
	st := storeAt(t, rec.URL, "ragstack", 0, false)
	for _, c := range []string{"ZG9jLTAwNDI", "Z", "Yé", "gA=="} {
		_, err := st.ListDocuments(context.Background(), scoped(t, "{}", false, tset{"acme"}), 5, c)
		if !errors.Is(err, ErrMalformedCursor) {
			t.Errorf("%q: %v", c, err)
		}
		if strings.Contains(err.Error(), c) {
			t.Errorf("error echoes the cursor: %v", err)
		}
	}
	if n := len(rec.take(t)); n != 0 {
		t.Fatalf("%d requests", n)
	}
}

func TestDecodeGlossaries(t *testing.T) {
	st, rec := cannedStore(t, 200, `{"hits":{"hits":[
	  {"_id":"acme:c1","_source":{"chunk_id":"c1","symbol_glossary":"Qb = rate","metadata":{"tenant_id":"acme"}}},
	  {"_id":"public:c1","_source":{"chunk_id":"c1","symbol_glossary":"","metadata":{"tenant_id":"public"}}},
	  {"_id":"x:c2","_source":{"chunk_id":"c2","symbol_glossary":"g2"}}
	]}}`)
	got, err := st.SymbolGlossaries(context.Background(), []string{"c1", "c2"}, scoped(t, "{}", false, tset{"acme", "public"}), 0)
	if err != nil {
		t.Fatal(err)
	}
	want := map[GlossaryKey]string{{"acme", "c1"}: "Qb = rate", {"default", "c2"}: "g2"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%v", got)
	}
	rec.take(t)
	// No ids: no request.
	if got, err := st.SymbolGlossaries(context.Background(), nil, scoped(t, "{}", false, tset{"acme"}), 0); err != nil || len(got) != 0 {
		t.Fatal(got, err)
	}
	if n := len(rec.take(t)); n != 0 {
		t.Fatalf("%d requests for no ids", n)
	}
}
