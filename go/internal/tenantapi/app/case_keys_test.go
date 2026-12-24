package app

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"testing"
)

// callSet is the calls of a request, every recorded field, in a stable order.
func callSet(cs []call) []string {
	out := make([]string, len(cs))
	for i, c := range cs {
		out[i] = fmt.Sprintf("%+v", c)
	}
	sort.Strings(out)
	return out
}

// A body key is matched byte for byte, as pydantic matches it: a case
// variant of a field name is an unknown key, which the API ignores, so the
// request is served exactly as the body without the variant. (encoding/json
// alone would let the variant replace the field, the last match winning.)
func TestCaseVariantKeysIgnored(t *testing.T) {
	a := newReadApp(t, nil, nil)
	// The seven bodies of the review (and a query the fixture knows), each
	// with its exact-key twin.
	cases := []struct{ body, exact string }{
		{`{"query":"q","collection":"pub","filters":{"year":2020},"Filters":{}}`,
			`{"query":"q","collection":"pub","filters":{"year":2020}}`},
		{`{"query":"q","collection":"pub","exclude_boilerplate":true,"Exclude_Boilerplate":false}`,
			`{"query":"q","collection":"pub","exclude_boilerplate":true}`},
		{`{"query":"q","collection":"pub","top_k":2,"TOP_K":50}`,
			`{"query":"q","collection":"pub","top_k":2}`},
		{`{"query":"q","collection":"pub","retrieval_mode":"bm25","Retrieval_Mode":"vector"}`,
			`{"query":"q","collection":"pub","retrieval_mode":"bm25"}`},
		{`{"query":"zzz","Query":"other","collection":"pub"}`,
			`{"query":"zzz","collection":"pub"}`},
		// the same with a query the fixture has vectors for, so the two
		// queries' answers differ
		{`{"query":"spike protein receptor","Query":"zzz","collection":"pub"}`,
			`{"query":"spike protein receptor","collection":"pub"}`},
		{`{"query":"q","collection":"pub","Collection":"solo"}`,
			`{"query":"q","collection":"pub"}`},
		{`{"query":"q","collection":"pub","FILTERS":null}`,
			`{"query":"q","collection":"pub"}`},
	}
	for _, c := range cases {
		got := a.retrieve("alice", json.RawMessage(c.body))
		gotCalls := callSet(a.w.taken())
		want := a.retrieve("alice", json.RawMessage(c.exact))
		wantCalls := callSet(a.w.taken())
		if got.Code != 200 || want.Code != 200 {
			t.Errorf("%s: status %d (exact-key body %d): %s", c.body, got.Code, want.Code, got.Body)
			continue
		}
		if g, w := normalise(t, got.Body.Bytes()), normalise(t, want.Body.Bytes()); g != w {
			t.Errorf("%s: response differs from the exact-key body's\n got  %s\n want %s", c.body, g, w)
		}
		if len(gotCalls) == 0 || !reflect.DeepEqual(gotCalls, wantCalls) {
			t.Errorf("%s: calls\n got  %v\n want %v (the exact-key body's)", c.body, gotCalls, wantCalls)
		}
	}
}
