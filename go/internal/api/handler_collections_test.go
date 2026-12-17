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
