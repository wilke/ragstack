package retrieval

import (
	"context"
	"errors"
	"fmt"

	"github.com/ragstack/ragstack/internal/tenantapi/embed"
	"github.com/ragstack/ragstack/internal/tenantapi/text"
	"github.com/ragstack/ragstack/internal/tenantapi/vector"
	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// Leg names, as the error names them. The embedding call is part of the
// vector leg (plan 5.2).
const (
	LegVector = "vector"
	LegText   = "text"
)

// Degraded components for a partial-legs answer (plan 5.2): the contract's
// DegradedEntry.component values since step P21, taken from wire so there is
// one spelling. Emitted only with QUERY_PARTIAL_LEGS=true.
const (
	ComponentVector = wire.ComponentVector
	ComponentText   = wire.ComponentText
)

// LegError is a failed leg: which leg, which collection (registry id, ""
// on the single-collection path) and the client's own error, unchanged, so
// errors.As finds the *vector.Error, *text.Error or *embed.Error the HTTP
// layer maps (Python lets the store's exception propagate the same way).
type LegError struct {
	Leg        string // LegVector | LegText
	Collection string
	Err        error
}

func (e *LegError) Error() string {
	if e.Collection != "" {
		return fmt.Sprintf("retrieval: %s leg of %s: %v", e.Leg, e.Collection, e.Err)
	}
	return fmt.Sprintf("retrieval: %s leg: %v", e.Leg, e.Err)
}

func (e *LegError) Unwrap() error { return e.Err }

// PanicError is a panic recovered inside a leg (or an expansion or glossary
// goroutine): the request fails with it, the process does not. Value is
// fmt.Sprint of the recovered value; no stack is kept in the error text.
type PanicError struct {
	Where string
	Value string
}

func (e *PanicError) Error() string { return "retrieval: panic in " + e.Where + ": " + e.Value }

// ErrDuplicateCollection is _resolve_retrieval's 422 (query.py:1062-1066):
// two members of `collections` resolved to the same registry entry.
var ErrDuplicateCollection = &RequestError{Status: 422, Detail: "collections: two ids resolve to the same collection"}

// RequestError is a request the caller must fix (the HTTP layer answers
// Status with {"detail": Detail}).
type RequestError struct {
	Status int
	Detail string
}

func (e *RequestError) Error() string { return e.Detail }

// legReason is the degraded reason for a failed leg under
// QUERY_PARTIAL_LEGS: Python's StoreUnavailable kinds
// (timeout|unreachable|error), plan 5.2.
func legReason(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var ve *vector.Error
	if errors.As(err, &ve) {
		return ve.Reason()
	}
	var te *text.Error
	if errors.As(err, &te) && te.Reason() != "" {
		return te.Reason()
	}
	var ee *embed.Error
	if errors.As(err, &ee) {
		switch ee.Kind {
		case embed.KindTimeout:
			return "timeout"
		case embed.KindTransport:
			return "unreachable"
		}
	}
	return "error"
}

// degradable reports whether a leg failure may be answered from the other
// leg under QUERY_PARTIAL_LEGS: an availability failure of the store or the
// embedder (what Python answers 503 StoreUnavailable, or a deadline). A
// scope, filter, configuration or dimension error, a protocol bug of our own
// (vector KindBadRequest), a panic or a caller cancel always fails the
// request: degrading would hide a defect.
func degradable(err error) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}
	var pe *PanicError
	if errors.As(err, &pe) {
		return false
	}
	var ve *vector.Error
	if errors.As(err, &ve) {
		return ve.Kind != vector.KindCanceled && ve.Kind != vector.KindBadRequest
	}
	var te *text.Error
	if errors.As(err, &te) {
		return te.Unavailable()
	}
	var ee *embed.Error
	if errors.As(err, &ee) {
		switch ee.Kind {
		case embed.KindStatus, embed.KindTransport, embed.KindTimeout, embed.KindAllFailed:
			return true
		}
		return false
	}
	return errors.Is(err, context.DeadlineExceeded)
}
