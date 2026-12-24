package compare

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeKeyFile(t *testing.T, body string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "keys")
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadKeyFile(t *testing.T) {
	secret := "rk-very-secret-value"
	p := writeKeyFile(t, "# comment\n\nadmin = "+secret+"\nowner=rk-2\n", 0o600)
	k, err := LoadKeyFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := k.Get("admin"); v != secret {
		t.Fatalf("admin key not loaded")
	}
	if _, ok := k.Only(); ok {
		t.Fatal("Only must refuse with two keys")
	}

	if _, err := LoadKeyFile(writeKeyFile(t, "admin="+secret+"\n", 0o644)); err == nil ||
		!strings.Contains(err.Error(), "0600") {
		t.Fatalf("group/other-readable key file must be refused, got %v", err)
	}
	for _, bad := range []string{secret + "\n", "admin=\n", "a=1\na=2\n", "# only comments\n"} {
		_, err := LoadKeyFile(writeKeyFile(t, bad, 0o600))
		if err == nil {
			t.Fatalf("%q: want error", bad)
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error leaks key material: %v", err)
		}
	}
}

func TestFingerprint(t *testing.T) {
	// sha256("abc") = ba7816bf8f01cfea...
	if got := Fingerprint("abc"); got != "sha256:ba7816bf8f01cfea" {
		t.Fatalf("got %s", got)
	}
}

func TestLoadQueries(t *testing.T) {
	good := `{"id":"1","op":"retrieve","principal":"admin","body":{"query":"q","top_k":20}}
{"id":"2","op":"chunks","body":{"ids":["a","b"],"collection":"c"}}

{"id":"3","op":"query","body":{"query":"q","stream":false,"llm":"x","template":"t","template_vars":{}}}
`
	reqs, err := LoadQueries(strings.NewReader(good))
	if err != nil {
		t.Fatal(err)
	}
	if len(reqs) != 3 || reqs[0].TopK() != 20 || reqs[1].TopK() != 0 || reqs[2].TopK() != 5 {
		t.Fatalf("got %+v", reqs)
	}
	for _, bad := range []string{
		`{"id":"1","op":"delete","body":{}}`,
		`{"op":"retrieve","body":{}}`,
		`{"id":"1","op":"retrieve","body":[]}`,
		`{"id":"1","op":"retrieve","body":{},"key":"rk"}`,
		"{\"id\":\"1\",\"op\":\"retrieve\",\"body\":{}}\n{\"id\":\"1\",\"op\":\"retrieve\",\"body\":{}}",
	} {
		if _, err := LoadQueries(strings.NewReader(bad)); err == nil {
			t.Fatalf("%s: want error", bad)
		}
	}
}

func TestRequestHTTP(t *testing.T) {
	q := Request{ID: "1", Op: OpQuery, Body: json.RawMessage(`{"query":"q","top_k":5,"stream":false,"llm":"m","template":null,"template_vars":{},"rerank":true}`)}
	m, path, body, err := q.HTTP(true, 0)
	if err != nil || m != "POST" || path != "/v1/retrieve" {
		t.Fatalf("%s %s %v", m, path, err)
	}
	var got map[string]any
	_ = json.Unmarshal(body, &got)
	for _, f := range queryOnlyFields {
		if _, ok := got[f]; ok {
			t.Fatalf("%s must be dropped for /v1/retrieve: %s", f, body)
		}
	}
	if got["rerank"] != true || got["query"] != "q" {
		t.Fatalf("other fields must survive: %s", body)
	}
	_, path, _, _ = q.HTTP(false, 0)
	if path != "/v1/query" {
		t.Fatalf("skip-generation off must send /v1/query, got %s", path)
	}
	r := Request{ID: "2", Op: OpRetrieve, Body: json.RawMessage(`{"query":"q","top_k":5}`)}
	if _, _, body, _ := r.HTTP(true, 0); string(body) != `{"query":"q","top_k":5}` {
		t.Fatalf("retrieve body must be sent byte-for-byte, got %s", body)
	}
	_, _, body, _ = r.HTTP(true, 10)
	_ = json.Unmarshal(body, &got)
	if got["top_k"] != 10.0 {
		t.Fatalf("top_k override: %s", body)
	}
	c := Request{ID: "3", Op: OpChunks, Body: json.RawMessage(`{"ids":["a","b c"],"collection":"x"}`)}
	m, path, body, _ = c.HTTP(true, 0)
	if m != "GET" || path != "/v1/chunks?collection=x&ids=a%2Cb+c" || body != nil {
		t.Fatalf("%s %s %s", m, path, body)
	}
}

func TestGenerate(t *testing.T) {
	spec := DefaultGenSpec()
	spec.Texts = []string{"t1", "t2"}
	spec.Collections = []string{"c1", "c2"}
	spec.MultiSets = [][]string{{"c1", "c2"}}
	spec.Principals = []string{"admin", "public"}
	spec.Filters = []map[string]any{{}, {"year": 2020}}
	spec.Rerank = true
	var buf bytes.Buffer
	n, err := Generate(spec, &buf)
	if err != nil {
		t.Fatal(err)
	}
	// principals 2 x targets 3 x texts 2 x modes 3 x top_k 3 x windows 2 x filters 2 x rerank 2
	if want := 2 * 3 * 2 * 3 * 3 * 2 * 2 * 2; n != want {
		t.Fatalf("n = %d, want %d", n, want)
	}
	reqs, err := LoadQueries(&buf)
	if err != nil || len(reqs) != n {
		t.Fatalf("generated file must load: %v (%d)", err, len(reqs))
	}
	var multi int
	for _, q := range reqs {
		if len(q.Collections()) == 2 {
			multi++
		}
	}
	if multi != n/3 {
		t.Fatalf("multi-collection requests %d, want %d", multi, n/3)
	}
	if _, err := Generate(GenSpec{}, &buf); err == nil {
		t.Fatal("empty spec must be refused")
	}
}
