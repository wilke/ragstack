package httpapi

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/ragstack/ragstack/internal/tenantapi/obs"
	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// The error model (plan 4.1). Every error body this server writes goes
// through one of the functions below, and all of them through writeJSON with
// a wire.Error; there is no other error writer.
//
//   - Fail: {"detail": ...}, a plain HTTPException body, NO request_id.
//   - FailStore: the three-field 503 {detail, reason, request_id} with
//     Retry-After: 5 (StoreUnavailable in api/main.py).
//   - FailValidation: FastAPI's 422 {"detail": [{type, loc, msg}]}.

// Fixed texts, byte-compatible with Starlette/FastAPI where Python has them.
const (
	DetailNotFound         = "Not Found"
	DetailMethodNotAllowed = "Method Not Allowed"
	DetailInternal         = "Internal Server Error"
	DetailNotImplemented   = "not implemented in this build of the Go API; this route is served by the Python API"
	DetailBodyTooLarge     = "request body too large"
	DetailDeadline         = "request deadline exceeded"
	DetailTenantBusy       = "tenant concurrency limit reached; retry later"
)

// RetryAfterStore is the Retry-After of a store 503; RetryAfterBusy that of
// the concurrency-limit 503 (plan 5.3).
const (
	RetryAfterStore = 5
	RetryAfterBusy  = 1
)

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := wire.Marshal(v)
	if err != nil {
		status = http.StatusInternalServerError
		b = []byte(`{"detail":"` + DetailInternal + `"}`)
	}
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

// Fail writes {"detail": detail}. detail is a string for nearly every error.
func Fail(w http.ResponseWriter, status int, detail any) {
	writeJSON(w, status, wire.Error{Detail: detail})
}

// FailStore writes the three-field 503 of a store or deadline failure.
// reason is one of wire.Reason*.
func FailStore(w http.ResponseWriter, r *http.Request, reason, detail string) {
	rid := ""
	if rq := obs.FromContext(r.Context()); rq != nil {
		rid = rq.ID
	}
	w.Header().Set("Retry-After", strconv.Itoa(RetryAfterStore))
	writeJSON(w, http.StatusServiceUnavailable, wire.Error{Detail: detail, Reason: reason, RequestID: rid})
}

// FailValidation writes a 422 from a request-decoding error.
func FailValidation(w http.ResponseWriter, err *wire.ValidationError) {
	writeJSON(w, http.StatusUnprocessableEntity, wire.Error{Detail: err.Items()})
}

// FailDecode maps an error from ReadBody or a wire.Decode* function onto its
// response: 413 for an oversized body, 422 for a validation error, 400
// otherwise. It reports whether it wrote anything (false for a nil err).
func FailDecode(w http.ResponseWriter, err error) bool {
	if err == nil {
		return false
	}
	var mbe *http.MaxBytesError
	var ve *wire.ValidationError
	switch {
	case errors.As(err, &mbe):
		Fail(w, http.StatusRequestEntityTooLarge, DetailBodyTooLarge)
	case errors.As(err, &ve):
		FailValidation(w, ve)
	default:
		Fail(w, http.StatusBadRequest, "could not read the request body")
	}
	return true
}
