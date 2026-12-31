package vector

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
)

func cannedPool(t *testing.T, reply string) (*recorder, Collection) {
	t.Helper()
	rec := newRecorder(t, "default")
	rec.reply = func(w http.ResponseWriter, _ *http.Request, _ []byte) bool {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, reply)
		return true
	}
	p := newTestPool(t, Config{URL: rec.srv.URL})
	coll, _ := p.Collection(testEntry, "c")
	return rec, coll
}

func TestDecodeSearchPoints(t *testing.T) {
	_, coll := cannedPool(t, `{"status":"ok","time":0.002,"result":{"points":[
	 {"id":"d42dd4a0-eab8-5d22-bd0e-f288fc459e44","version":3,"score":0.875,
	  "payload":{"chunk_id":"c1","doc_id":"d1","content":"hello","start_char":10,"end_char":15,
	             "tenant_id":"acme","year":2025,"authors":["a","b"],"score_x":1.5},
	  "vector":[0.1,0.2]},
	 {"id":42,"score":1e-3,"payload":{"tenant_id":"public"},"vector":{"dense":[0.1],"sparse":{"indices":[1],"values":[0.5]}}},
	 {"id":"x","score":-0.5,"payload":null},
	 {"id":"y","score":2,"payload":{"chunk_id":7,"doc_id":null,"content":true,"start_char":"12","end_char":3.9}}
	]}}`)
	got, err := coll.Search(context.Background(), scopeOf(t, "acme", "public"), Query{Vector: []float64{1}, TopK: 4})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatalf("got %d", len(got))
	}
	a := got[0]
	if a.Score != 0.875 || a.PointID != "d42dd4a0-eab8-5d22-bd0e-f288fc459e44" || a.Chunk.ID != "c1" ||
		a.Chunk.DocID != "d1" || a.Chunk.Content != "hello" || a.Chunk.StartChar != 10 || a.Chunk.EndChar != 15 {
		t.Errorf("first: %+v", a)
	}
	for _, k := range []string{"chunk_id", "doc_id", "content", "start_char", "end_char"} {
		if _, ok := a.Chunk.Metadata[k]; ok {
			t.Errorf("reserved %s left in metadata", k)
		}
	}
	if a.Chunk.Metadata["tenant_id"] != "acme" || a.Chunk.Metadata["year"] != json.Number("2025") ||
		a.Chunk.Metadata["score_x"] != json.Number("1.5") {
		t.Errorf("metadata: %#v", a.Chunk.Metadata)
	}
	// Missing payload keys: id falls back to the point id, the rest empty/0.
	b := got[1]
	if b.PointID != "42" || b.Chunk.ID != "42" || b.Chunk.DocID != "" || b.Chunk.Content != "" || b.Score != 0.001 {
		t.Errorf("second: %+v", b)
	}
	c := got[2]
	if c.Chunk.ID != "x" || c.Chunk.Metadata == nil || len(c.Chunk.Metadata) != 0 || c.Score != -0.5 {
		t.Errorf("null payload: %+v", c)
	}
	// str() / int(x or 0) of odd payload values, as _chunk_from_payload.
	d := got[3]
	if d.Chunk.ID != "7" || d.Chunk.DocID != "None" || d.Chunk.Content != "True" || d.Chunk.StartChar != 12 || d.Chunk.EndChar != 3 {
		t.Errorf("odd payload: %+v", d.Chunk)
	}
}

func TestDecodeSearchBadReplies(t *testing.T) {
	for name, reply := range map[string]string{
		"not json":       `nope`,
		"no result":      `{"status":"ok"}`,
		"null result":    `{"result":null}`,
		"no points":      `{"result":{}}`,
		"no score":       `{"result":{"points":[{"id":"a","payload":{}}]}}`,
		"object id":      `{"result":{"points":[{"id":{"a":1},"score":1}]}}`,
		"bad start_char": `{"result":{"points":[{"id":"a","score":1,"payload":{"start_char":"x"}}]}}`,
	} {
		_, coll := cannedPool(t, reply)
		_, err := coll.Search(context.Background(), scopeOf(t, "acme"), Query{Vector: []float64{1}, TopK: 1})
		var e *Error
		if !asError(err, &e) || e.Kind != KindProtocol || e.Reason() != "error" {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestGetChunksRecheckAndOrder(t *testing.T) {
	// Three ids x two tenants; the reply holds a record of another tenant
	// (must be dropped by the payload re-check), a duplicate (first kept), and
	// a record failing the caller filter.
	rec, coll := cannedPool(t, `{"result":[
	  {"id":"p1","payload":{"chunk_id":"c2","tenant_id":"public","collection":"lib","content":"two-public"}},
	  {"id":"p2","payload":{"chunk_id":"c1","tenant_id":"victim","collection":"lib","content":"leak"}},
	  {"id":"p3","payload":{"chunk_id":"c1","tenant_id":"acme","collection":"lib","content":"one"}},
	  {"id":"p4","payload":{"chunk_id":"c2","tenant_id":"acme","collection":"lib","content":"two-acme"}},
	  {"id":"p5","payload":{"chunk_id":"c3","tenant_id":"acme","collection":"other","content":"wrong-coll"}}
	]}`)
	c := captures{Tenant: "acme"}
	got, err := coll.GetChunks(context.Background(), scopedFrom(t, c, `{"collection":"lib"}`, false), []string{"c3", "c1", "c2", "c1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != "c1" || got[0].Content != "one" || got[1].ID != "c2" || got[1].Content != "two-public" {
		t.Fatalf("got %+v", got)
	}
	reqs := rec.take()
	var body struct {
		IDs []string `json:"ids"`
	}
	json.Unmarshal([]byte(reqs[0].Body), &body)
	want := []string{PointID("c3", "acme"), PointID("c3", "public"), PointID("c1", "acme"), PointID("c1", "public"), PointID("c2", "acme"), PointID("c2", "public")}
	if len(body.IDs) != len(want) {
		t.Fatalf("ids %v", body.IDs)
	}
	for i := range want {
		if body.IDs[i] != want[i] {
			t.Errorf("id %d = %s, want %s", i, body.IDs[i], want[i])
		}
	}
}

func TestGetChunksEmptyAndRefusedKeys(t *testing.T) {
	rec, coll := cannedPool(t, `{"result":[]}`)
	got, err := coll.GetChunks(context.Background(), scopeOf(t, "acme"), nil)
	if err != nil || got != nil {
		t.Fatalf("%v %v", got, err)
	}
	c := captures{Tenant: "acme"}
	// A refused key is refused even with no ids (validated before the early return).
	_, err = coll.GetChunks(context.Background(), scopedFrom(t, c, `{"content":"x"}`, false), nil)
	if err == nil || err.Error() != "unsupported get_chunks filter key: 'content'" {
		t.Fatalf("got %v", err)
	}
	if n := len(rec.take()); n != 0 {
		t.Fatalf("%d requests sent", n)
	}
}

func TestDecodeCount(t *testing.T) {
	_, coll := cannedPool(t, `{"result":{"count":24800000}}`)
	n, err := coll.CountTenants(context.Background(), scopeOf(t, "acme"))
	if err != nil || n != 24800000 {
		t.Fatalf("%d %v", n, err)
	}
	_, coll = cannedPool(t, `{"result":{}}`)
	if _, err := coll.CountTenants(context.Background(), scopeOf(t, "acme")); err == nil {
		t.Fatal("missing count accepted")
	}
}

func TestDecodeInfo(t *testing.T) {
	cases := []struct {
		name, reply string
		size        int64 // -1 = nil
		dt, status  string
		optOK       bool
	}{
		{"unnamed float16", `{"result":{"status":"green","optimizer_status":"ok","segments_count":8,"points_count":100,"indexed_vectors_count":90,
		  "config":{"params":{"vectors":{"size":768,"distance":"Cosine","datatype":"float16"}}}}}`, 768, "float16", "green", true},
		{"unnamed no datatype", `{"result":{"status":"Yellow","optimizer_status":"ok","segments_count":1,"points_count":null,"indexed_vectors_count":0,"config":{"params":{"vectors":{"size":4096,"distance":"Cosine"}}}}}`, 4096, "float32", "yellow", true},
		{"one named", `{"result":{"status":"green","optimizer_status":"ok","segments_count":1,"points_count":null,"indexed_vectors_count":0,"config":{"params":{"vectors":{"dense":{"size":1024,"datatype":"Uint8"}}}}}}`, 1024, "uint8", "green", true},
		{"two named", `{"result":{"status":"green","optimizer_status":"ok","segments_count":1,"points_count":null,"indexed_vectors_count":0,"config":{"params":{"vectors":{"a":{"size":1},"b":{"size":2}}}}}}`, -1, "", "green", true},
		{"no vectors", `{"result":{"status":"green","optimizer_status":{"error":"disk full"},"segments_count":0,"points_count":0,"indexed_vectors_count":0}}`, -1, "", "green", false},
		{"optimizer empty error", `{"result":{"status":"green","optimizer_status":{"error":""},"segments_count":0,"points_count":0,"indexed_vectors_count":0}}`, -1, "", "green", true},
	}
	for _, tc := range cases {
		_, coll := cannedPool(t, tc.reply)
		info, err := coll.Info(context.Background())
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if (tc.size < 0) != (info.VectorSize == nil) || (info.VectorSize != nil && *info.VectorSize != tc.size) ||
			info.VectorDatatype != tc.dt || info.Status != tc.status || info.OptimizerOK != tc.optOK {
			t.Errorf("%s: %+v", tc.name, info)
		}
	}
}

func TestPointIDKnownValue(t *testing.T) {
	// uuid.uuid5(uuid.NAMESPACE_URL, "acme:c1"), as in the captures' first retrieve.
	if got := PointID("c1", "acme"); got != "d42dd4a0-eab8-5d22-bd0e-f288fc459e44" {
		t.Fatal(got)
	}
}
