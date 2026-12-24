package embed

import (
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"unicode"
)

// Kind classifies an *Error for the HTTP layer.
type Kind int

const (
	// KindConfig: the deployment or the collection cannot be embedded for
	// (unknown api, openai without a model, an invalid spec). Not retried.
	KindConfig Kind = iota + 1
	// KindStatus: an endpoint answered a non-2xx status (Status is set).
	KindStatus
	// KindTransport: no answer (connection refused, reset, TLS, ...).
	KindTransport
	// KindTimeout: the per-call timeout or the caller's deadline expired.
	KindTimeout
	// KindCanceled: the caller's context was canceled.
	KindCanceled
	// KindAllFailed: every endpoint of a pool failed over
	// (embed_pool.py:178, "all embedding endpoints failed").
	KindAllFailed
	// KindBadResponse: a 2xx answer that is not the documented shape.
	KindBadResponse
)

// Error is every failure of the embedding client except *DimensionError and
// *InputTooLongError. Its message names the endpoint (userinfo removed) and
// the class of failure; it never contains a key, a header, the text that was
// embedded or the response body.
type Error struct {
	Kind     Kind
	Status   int    // KindStatus only
	Endpoint string // the URL called, userinfo removed; "" for KindConfig
	msg      string
	cause    error
}

func (e *Error) Error() string { return e.msg }

// Unwrap exposes the cause for errors.Is (context.Canceled,
// context.DeadlineExceeded). The cause of a transport error is not part of
// Error(): Go's transport errors quote the URL.
func (e *Error) Unwrap() error { return e.cause }

// Retriable reports whether a pool fails over on this error
// (embed_pool.py:24-29,138-147): transport errors, timeouts, 5xx and the
// "busy" 4xx (408, 425, 429). Any other 4xx is the input's fault.
func (e *Error) retriable() bool {
	switch e.Kind {
	case KindTransport, KindTimeout:
		return true
	case KindStatus:
		if e.Status >= 400 && e.Status < 500 {
			return e.Status == 408 || e.Status == 425 || e.Status == 429
		}
		return true
	}
	return false
}

// demotes reports whether the failure marks the endpoint unhealthy: a
// network fault or a 5xx, not a "busy" 4xx (embed_pool.py:149-153).
func (e *Error) demotes() bool {
	return e.Kind == KindTransport || e.Kind == KindTimeout || (e.Kind == KindStatus && e.Status >= 500)
}

func configErr(msg string) *Error { return &Error{Kind: KindConfig, msg: msg} }

// IsConfig reports whether err is a configuration error.
func IsConfig(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Kind == KindConfig
}

// DimensionError: the embedding service answered a vector of the wrong
// size for the collection. Never padded or cut to fit: the API answers 502
// (api/main.py:147-158).
type DimensionError struct {
	Got, Want int
	// OutputDim: the answer is shorter than embedding_output_dim (Python's
	// EmbeddingDimensionError, embed_input.py:88-99). Otherwise the vector,
	// after any cut, differs from the collection's stored size — a check
	// Python does not make (Qdrant refuses the search instead).
	OutputDim bool
}

func (e *DimensionError) Error() string {
	if e.OutputDim {
		return fmt.Sprintf("the embedding service returned a %d-dimensional vector; this "+
			"collection keeps the first %d components (embedding_output_dim), "+
			"so the answer is too short. Check the collection's embedding model.", e.Got, e.Want)
	}
	return fmt.Sprintf("the embedding service returned a %d-dimensional vector; this "+
		"collection stores %d-dimensional vectors. Check the collection's embedding model.", e.Got, e.Want)
}

// InputTooLongError is embed_input.EmbeddingInputTooLong: a query over the
// input limit under overflow=refuse; the API answers 400 with reason
// embedding_input_too_long.
type InputTooLongError struct {
	Chars, Limit int
	Collection   string // set only when the request names several
}

func (e *InputTooLongError) Error() string {
	where := ""
	if e.Collection != "" {
		where = fmt.Sprintf(" (collection %s)", pyRepr(e.Collection))
	}
	return fmt.Sprintf("%s: the query has %d non-whitespace characters; "+
		"the embedding input limit%s is %d "+
		"(EMBEDDING_MAX_INPUT_CHARS, overflow=refuse). Shorten the query.",
		InputTooLongReason, e.Chars, where, e.Limit)
}

// redactURL removes userinfo and any query string from a URL for messages.
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<unparseable url>"
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

func sortStrings(s []string) { sort.Strings(s) }

// statusLine is "<code> <phrase>" as the server sent it (control
// characters removed, at most 64 code points: it is upstream free text),
// else the code.
func statusLine(code int, status string) string {
	s := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == 0x2028 || r == 0x2029 {
			return -1
		}
		return r
	}, status)
	if s = strings.TrimSpace(s); s != "" {
		if r := []rune(s); len(r) > 64 {
			s = string(r[:64])
		}
		return s
	}
	return fmt.Sprintf("%d", code)
}
