package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func postCreateCollection(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/collections", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	HandleCreateCollection(rec, req)
	return rec
}

// The scaffold decodes the four embedding input policy fields of
// collection_create_request.json: well-typed values (and nulls) are accepted.
func TestCreateCollectionAcceptsEmbedPolicyFields(t *testing.T) {
	for _, body := range []string{
		`{"id":"p","embedding_extra_body":{"input_type":"query"},` +
			`"embedding_input_normalize":["strip_whitespace","uppercase"],` +
			`"embedding_max_input_chars":512,"embedding_input_overflow":"refuse"}`,
		`{"id":"p","embedding_extra_body":null,"embedding_input_normalize":null,` +
			`"embedding_max_input_chars":null,"embedding_input_overflow":null}`,
	} {
		if rec := postCreateCollection(t, body); rec.Code != http.StatusCreated {
			t.Fatalf("%s: status = %d, want 201: %s", body, rec.Code, rec.Body)
		}
	}
}

// A value of the wrong JSON type is a 422, as on the Python side.
func TestCreateCollectionEmbedPolicyWrongTypeIs422(t *testing.T) {
	for _, body := range []string{
		`{"embedding_extra_body":"not-an-object"}`,
		`{"embedding_extra_body":[1,2]}`,
		`{"embedding_input_normalize":"uppercase"}`,
		`{"embedding_max_input_chars":"many"}`,
		`{"embedding_input_overflow":5}`,
	} {
		if rec := postCreateCollection(t, body); rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s: status = %d, want 422: %s", body, rec.Code, rec.Body)
		}
	}
}

// vector_datatype (#1059): exactly float32|float16, null/omitted accepted; an
// accepted value is echoed on the CollectionInfo, an omitted one is omitted.
func TestCreateCollectionAcceptsVectorDatatype(t *testing.T) {
	for body, want := range map[string]string{
		`{"id":"v","vector_datatype":"float32"}`: `"vector_datatype":"float32"`,
		`{"id":"v","vector_datatype":"float16"}`: `"vector_datatype":"float16"`,
	} {
		rec := postCreateCollection(t, body)
		if rec.Code != http.StatusCreated {
			t.Fatalf("%s: status = %d, want 201: %s", body, rec.Code, rec.Body)
		}
		if !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("%s: body %s does not carry %s", body, rec.Body, want)
		}
	}
	for _, body := range []string{`{"id":"v"}`, `{"id":"v","vector_datatype":null}`} {
		rec := postCreateCollection(t, body)
		if rec.Code != http.StatusCreated {
			t.Fatalf("%s: status = %d, want 201: %s", body, rec.Code, rec.Body)
		}
		if strings.Contains(rec.Body.String(), "vector_datatype") {
			t.Fatalf("%s: scaffold must not claim a type it did not record: %s", body, rec.Body)
		}
	}
}

// A value outside the contract's enum, or of the wrong JSON type, is a 422, as
// on the Python side (no case folding, no whitespace, uint8 not offered).
func TestCreateCollectionRejectsBadVectorDatatype(t *testing.T) {
	for _, body := range []string{
		`{"vector_datatype":"uint8"}`,
		`{"vector_datatype":"float64"}`,
		`{"vector_datatype":"FLOAT16"}`,
		`{"vector_datatype":" float16"}`,
		`{"vector_datatype":""}`,
		`{"vector_datatype":5}`,
		`{"vector_datatype":["float16"]}`,
	} {
		if rec := postCreateCollection(t, body); rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s: status = %d, want 422: %s", body, rec.Code, rec.Body)
		}
	}
}

// Role-aware embedding (#1061): well-typed values and nulls are accepted (the
// scaffold neither records nor echoes them); a wrong JSON type, a prefix over
// 2000 characters or an output dimension below 1 is a 422.
func TestCreateCollectionAcceptsEmbeddingRoleFields(t *testing.T) {
	for _, body := range []string{
		`{"id":"r","embedding_query_prefix":"query: ","embedding_passage_prefix":"passage: ",` +
			`"embedding_query_extra_body":{"input_type":"query"},"embedding_output_dim":1024}`,
		`{"id":"r","embedding_query_prefix":null,"embedding_passage_prefix":null,` +
			`"embedding_query_extra_body":null,"embedding_output_dim":null}`,
		`{"id":"r","embedding_query_prefix":"` + strings.Repeat("é", 2000) + `"}`,
		// Tab and newline are allowed (an instruction prefix ends its line).
		`{"id":"r","embedding_query_prefix":"Instruct: retrieve\nQuery:\t"}`,
	} {
		rec := postCreateCollection(t, body)
		if rec.Code != http.StatusCreated {
			t.Fatalf("%.80s: status = %d, want 201: %s", body, rec.Code, rec.Body)
		}
		if strings.Contains(rec.Body.String(), "embedding_") {
			t.Fatalf("scaffold must not claim role fields it did not record: %s", rec.Body)
		}
	}
}

func TestCreateCollectionRejectsBadEmbeddingRoleFields(t *testing.T) {
	for _, body := range []string{
		`{"embedding_query_prefix":5}`,
		`{"embedding_passage_prefix":["passage: "]}`,
		`{"embedding_query_extra_body":"input_type=query"}`,
		`{"embedding_query_extra_body":[1]}`,
		`{"embedding_output_dim":"1024"}`,
		`{"embedding_output_dim":1.5}`,
		`{"embedding_output_dim":0}`,
		`{"embedding_output_dim":-3}`,
		`{"embedding_query_prefix":"` + strings.Repeat("x", 2001) + `"}`,
		`{"embedding_passage_prefix":"` + strings.Repeat("é", 2001) + `"}`,
		// Any other C0 control character or DEL (embed_input.validate_prefix).
		`{"embedding_query_prefix":"query\u0000: "}`,
		`{"embedding_passage_prefix":"passage:\r\n"}`,
		`{"embedding_query_prefix":"\u001b[1mquery: "}`,
		`{"embedding_passage_prefix":"passage\u007f: "}`,
	} {
		if rec := postCreateCollection(t, body); rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%.80s: status = %d, want 422: %s", body, rec.Code, rec.Body)
		}
	}
}
