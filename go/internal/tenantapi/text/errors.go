package text

import (
	"errors"
	"fmt"
	"strconv"
	"time"
)

// Kind classifies a failed store call. Python's _failure_kind turns only a
// transport timeout, a refused/DNS/TLS failure, a 5xx and an unusable
// response into StoreUnavailable (503 with reason timeout|unreachable|error);
// every 4xx propagates as the caller's problem. Kind keeps that split and
// names the 4xx cases later steps tell apart.
type Kind uint8

const (
	// KindTimeout: the per-request timeout or the caller's deadline expired
	// (Python: ConnectionTimeout → reason "timeout"). Like Python's aiohttp
	// node, a connect-phase timeout is a timeout too.
	KindTimeout Kind = iota + 1
	// KindUnreachable: refused, DNS, TLS, reset (Python: ConnectionError →
	// "unreachable").
	KindUnreachable
	// KindStore: a 5xx, or a 2xx body that is not JSON (Python: ApiError
	// >= 500 or SerializationError → "error").
	KindStore
	// KindIndexNotFound: 404 index_not_found_exception. Not an outage in
	// Python (it propagates); list_documents degrades it to [], the glossary
	// lookup to "no glossaries".
	KindIndexNotFound
	// KindTooManyClauses: 400 too_many_clauses / too_many_nested_clauses
	// (indices.query.bool.max_clause_count, "maxClauseCount") or a terms
	// query over index.max_terms_count. Python has no handling of its own;
	// this is a refined KindBadRequest.
	KindTooManyClauses
	// KindBadRequest: any other 400.
	KindBadRequest
	// KindRejected: any other 4xx (401, 403, 404 without an index, 409, 429
	// after the client's retries). Python lets these propagate (a 500).
	KindRejected
	// KindBadResponse: a 2xx JSON body without the fields the call reads
	// (Python: KeyError/TypeError outside the guard, a 500).
	KindBadResponse
	// KindTooLarge: a 2xx body over Options.MaxResponseBytes (default
	// DefaultMaxResponseBytes). Not retried, not an outage: a 500. Python
	// has no cap.
	KindTooLarge
)

func (k Kind) String() string {
	switch k {
	case KindTimeout:
		return "timeout"
	case KindUnreachable:
		return "unreachable"
	case KindStore:
		return "error"
	case KindIndexNotFound:
		return "index_not_found"
	case KindTooManyClauses:
		return "too_many_clauses"
	case KindBadRequest:
		return "bad_request"
	case KindRejected:
		return "rejected"
	case KindBadResponse:
		return "bad_response"
	case KindTooLarge:
		return "response_too_large"
	}
	return "unknown"
}

// Sentinels for errors.Is; an *Error matches the one of its Kind, and
// KindTooManyClauses also matches ErrBadRequest.
var (
	ErrTimeout        = errors.New("text: elasticsearch timed out")
	ErrUnreachable    = errors.New("text: elasticsearch unreachable")
	ErrStore          = errors.New("text: elasticsearch error")
	ErrIndexNotFound  = errors.New("text: elasticsearch index not found")
	ErrTooManyClauses = errors.New("text: elasticsearch refused the query: too many clauses or terms")
	ErrBadRequest     = errors.New("text: elasticsearch refused the query")
	ErrRejected       = errors.New("text: elasticsearch rejected the request")
	ErrBadResponse    = errors.New("text: elasticsearch response not understood")
	ErrTooLarge       = errors.New("text: elasticsearch response over the size limit")
)

var kindSentinel = map[Kind]error{
	KindTimeout:        ErrTimeout,
	KindUnreachable:    ErrUnreachable,
	KindStore:          ErrStore,
	KindIndexNotFound:  ErrIndexNotFound,
	KindTooManyClauses: ErrTooManyClauses,
	KindBadRequest:     ErrBadRequest,
	KindRejected:       ErrRejected,
	KindBadResponse:    ErrBadResponse,
	KindTooLarge:       ErrTooLarge,
}

// Error is a failed store call. Its text is _describe_failure's shape
// (operation, index, URL, kind, applied timeout and its setting) and carries
// no query text, no filter value, no credential and no Elasticsearch
// "reason" string (which can quote the query): only the error TYPE ES named.
// URL has its userinfo removed.
type Error struct {
	Op     string // "search", "count", "list_documents", "get_symbol_glossaries", "probe"
	Index  string
	URL    string
	Kind   Kind
	Status int    // HTTP status, 0 when none was received
	ESType string // the root error type ES reported, e.g. "index_not_found_exception"
	// Timeout is the per-request bound applied; TimeoutSet says whether it
	// came from ELASTICSEARCH_TIMEOUT (or the call's own bound) rather than
	// the client default.
	Timeout    time.Duration
	TimeoutSet bool
	Elapsed    time.Duration
	cause      error
}

func (e *Error) Error() string {
	detail := e.Kind.String()
	if e.Status != 0 {
		detail += " (HTTP " + strconv.Itoa(e.Status)
		if e.ESType != "" {
			detail += " " + e.ESType
		}
		detail += ")"
	} else if e.cause != nil && e.Kind != KindTimeout {
		detail += ": " + causeText(e.cause)
	}
	bound := fmt.Sprintf("client default %ss (ELASTICSEARCH_TIMEOUT unset)", secs(e.Timeout))
	if e.TimeoutSet {
		bound = secs(e.Timeout) + "s (ELASTICSEARCH_TIMEOUT)"
	}
	return fmt.Sprintf("elasticsearch %s on %q at %s failed — %s; per-request timeout is %s",
		e.Op, e.Index, e.URL, detail, bound)
}

// causeText is a transport error's text without the request URL that
// net/http prefixes (the URL is already in the message).
func causeText(err error) string {
	var ue interface{ Unwrap() error }
	if errors.As(err, &ue) {
		if inner := ue.Unwrap(); inner != nil {
			return inner.Error()
		}
	}
	return err.Error()
}

func secs(d time.Duration) string {
	return strconv.FormatFloat(d.Seconds(), 'g', -1, 64)
}

func (e *Error) Unwrap() error { return e.cause }

func (e *Error) Is(target error) bool {
	if target == ErrBadRequest && e.Kind == KindTooManyClauses {
		return true
	}
	return kindSentinel[e.Kind] == target
}

// Unavailable reports whether Python would raise StoreUnavailable (a 503
// with Retry-After) for this failure.
func (e *Error) Unavailable() bool {
	return e.Kind == KindTimeout || e.Kind == KindUnreachable || e.Kind == KindStore
}

// Reason is StoreUnavailable's kind ("timeout", "unreachable", "error"), or
// "" when Unavailable is false.
func (e *Error) Reason() string {
	if !e.Unavailable() {
		return ""
	}
	return e.Kind.String()
}
