package vector

import (
	"context"
	"errors"
	"net"
	"strconv"
	"time"
)

// Kind classifies a failed call.
type Kind uint8

const (
	// KindTimeout: connected (or the deadline ran out before an answer),
	// then too slow: the context's deadline or Config.Timeout expired.
	KindTimeout Kind = iota + 1
	// KindUnreachable: the store was never reached (connection refused,
	// DNS, dial timeout). Python checks ConnectTimeout before
	// TimeoutException, so a dial timeout is unreachable, not timeout.
	KindUnreachable
	// KindNotFound: Qdrant answered 404 (collection does not exist).
	KindNotFound
	// KindBadRequest: Qdrant answered 400 or 422 (it refused the request).
	KindBadRequest
	// KindUpstream: any other non-2xx answer (5xx, 429, 401, 403, ...),
	// including every 3xx: redirects are never followed (qdrant-client
	// raises UnexpectedResponse for one, which _failure_kind maps to
	// KIND_ERROR), and a 3xx body is never decoded.
	KindUpstream
	// KindProtocol: a 2xx answer this client could not decode.
	KindProtocol
	// KindCanceled: the caller's context was canceled (not a deadline).
	KindCanceled
	// KindReplyTooLarge: a 2xx reply body exceeded Config.MaxReplyBytes;
	// nothing of it is decoded. Reason() is "error".
	KindReplyTooLarge
)

func (k Kind) String() string {
	switch k {
	case KindTimeout:
		return "timeout"
	case KindUnreachable:
		return "unreachable"
	case KindNotFound:
		return "not_found"
	case KindBadRequest:
		return "bad_request"
	case KindUpstream:
		return "upstream"
	case KindProtocol:
		return "protocol"
	case KindCanceled:
		return "canceled"
	case KindReplyTooLarge:
		return "reply_too_large"
	}
	return "unknown"
}

// Sentinels for errors.Is; an *Error matches the one of its Kind.
var (
	ErrTimeout       = errors.New("vector: qdrant timed out")
	ErrUnreachable   = errors.New("vector: qdrant unreachable")
	ErrNotFound      = errors.New("vector: qdrant collection not found")
	ErrBadRequest    = errors.New("vector: qdrant refused the request")
	ErrUpstream      = errors.New("vector: qdrant answered with an error")
	ErrProtocol      = errors.New("vector: qdrant reply not understood")
	ErrReplyTooLarge = errors.New("vector: qdrant reply exceeds the size cap")
)

// ErrInvalidArgument is returned, before anything is sent, for a call this
// client refuses: an empty query vector, top_k below 1, an empty collection
// name.
var ErrInvalidArgument = errors.New("vector: invalid argument")

// Error is a failed Qdrant call. Its text names the operation, the physical
// collection and the HTTP status only: never a vector, filter, response body
// or key.
type Error struct {
	Kind       Kind
	Op         string // "search", "retrieve", "count", "info", "health"
	Collection string // physical name; "" for health
	Status     int    // HTTP status, 0 when there was no answer
	// Elapsed is the store's own latency for this call (Python's elapsed_s).
	Elapsed time.Duration
	err     error // the transport or context error; never shown in Error()
	// timedOut: a 5xx whose body said "timed out" (Qdrant's own operation
	// timeout). Read from the body, never shown in Error().
	timedOut bool
}

func (e *Error) Error() string {
	s := "qdrant " + e.Op
	if e.Collection != "" {
		s += " on " + strconv.Quote(e.Collection)
	}
	s += " failed: " + e.Kind.String()
	if e.Status != 0 {
		s += " (HTTP " + strconv.Itoa(e.Status) + ")"
	}
	return s
}

// Unwrap exposes the context error (so errors.Is(err, context.Canceled) and
// context.DeadlineExceeded work) but not transport errors, whose text can
// carry the URL.
func (e *Error) Unwrap() error {
	if errors.Is(e.err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(e.err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	return nil
}

// Is matches the sentinel of the Kind.
func (e *Error) Is(target error) bool {
	switch target {
	case ErrTimeout:
		return e.Kind == KindTimeout
	case ErrUnreachable:
		return e.Kind == KindUnreachable
	case ErrNotFound:
		return e.Kind == KindNotFound
	case ErrBadRequest:
		return e.Kind == KindBadRequest
	case ErrUpstream:
		return e.Kind == KindUpstream
	case ErrProtocol:
		return e.Kind == KindProtocol
	case ErrReplyTooLarge:
		return e.Kind == KindReplyTooLarge
	}
	return false
}

// Reason is Python's StoreUnavailable kind (stores/errors.py
// STORE_FAILURE_KINDS) for the 503 body: "timeout", "unreachable" or
// "error" (every Qdrant-side answer, as _failure_kind gives KIND_ERROR for
// UnexpectedResponse).
func (e *Error) Reason() string {
	switch e.Kind {
	case KindTimeout:
		return "timeout"
	case KindUnreachable:
		return "unreachable"
	}
	return "error"
}

// classifyTransport maps a Do error (no response) to a Kind.
// ctx is the call's own context (with Config.Timeout applied); parent is the
// caller's, to tell a caller cancel from a deadline.
func classifyTransport(err error, parent context.Context) Kind {
	if errors.Is(parent.Err(), context.Canceled) {
		return KindCanceled
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return KindUnreachable
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return KindUnreachable
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return KindTimeout
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return KindTimeout
	}
	if errors.Is(err, context.Canceled) {
		return KindCanceled
	}
	// EOF / reset after connecting: Python's ResponseHandlingException over
	// a RemoteProtocolError, which _failure_kind maps to KIND_ERROR.
	return KindUpstream
}

func kindOfStatus(status int) Kind {
	switch {
	case status == 404:
		return KindNotFound
	case status == 400 || status == 422:
		return KindBadRequest
	}
	return KindUpstream
}
