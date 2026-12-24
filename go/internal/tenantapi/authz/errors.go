package authz

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ragstack/ragstack/internal/tenantapi/authn"
)

// Error is an authorization refusal. The HTTP layer writes {"detail":
// Detail} with Status (httpapi.Fail) and nothing else: no Retry-After, no
// request_id (a plain HTTPException body, plan 4.1). Cause is for the log
// only and never reaches the response.
type Error struct {
	Status int
	Detail string
	Cause  error
	kind   error
}

func (e *Error) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("%s: %v", e.Detail, e.Cause)
	}
	return e.Detail
}

// Unwrap exposes the sentinel (ErrUnavailable, ...) and the cause.
func (e *Error) Unwrap() []error {
	var out []error
	if e.kind != nil {
		out = append(out, e.kind)
	}
	if e.Cause != nil {
		out = append(out, e.Cause)
	}
	return out
}

// Sentinels for errors.Is.
var (
	// ErrUnavailable: the ACL database or the collection registry could not
	// answer. Status 503. The decision is DENY.
	ErrUnavailable = errors.New("authorization unavailable")
	// ErrNotFound: 404, for a missing collection and for one the caller may
	// not see alike.
	ErrNotFound = errors.New("collection not found or not readable")
	// ErrForbidden: 403, a write or owner denial on a readable collection.
	ErrForbidden = errors.New("action not permitted")
	// ErrUnauthenticated: there is no usable caller: no principal, or one
	// whose subject is empty or whitespace-only. Status 401, the detail of
	// a missing credential. The decision is DENY.
	ErrUnauthenticated = errors.New("no authenticated principal")
	// ErrInvalid: a programming error (zero Decision, unknown action, a
	// principal whose subject and tenant differ). Status 500.
	ErrInvalid = errors.New("invalid authorization input")
	// ErrDuplicate: 422, two ids of a multi-collection read resolve to the
	// same collection.
	ErrDuplicate = errors.New("duplicate collection")
)

// Detail texts, byte-equal to Python's.
const (
	// DetailUnavailable is access.py:77.
	DetailUnavailable = "authorization store unavailable; refusing to serve (fail closed)"
	// DetailRegistryUnavailable has no Python counterpart (Python's registry
	// is in-process): the registry snapshot is stale or unusable.
	DetailRegistryUnavailable = "collection registry unavailable; refusing to serve (fail closed)"
	// DetailNoAccessible is default_collection.py:105.
	DetailNoAccessible = "no collection is accessible to this caller"
	// DetailDuplicate is query.py:1064.
	DetailDuplicate = "collections: two ids resolve to the same collection"
	// DetailUnauthenticated is security.py's 401 detail (authn.MissingKey).
	DetailUnauthenticated = authn.MissingKey
	detailInternal        = "Internal Server Error"
)

func errUnavailable(cause error) *Error {
	return &Error{Status: http.StatusServiceUnavailable, Detail: DetailUnavailable, Cause: cause, kind: ErrUnavailable}
}

func errRegistry(cause error) *Error {
	return &Error{Status: http.StatusServiceUnavailable, Detail: DetailRegistryUnavailable, Cause: cause, kind: ErrUnavailable}
}

// errUnknown is the 404 of access.py:162-165 and query.py:928-931, 975-978.
func errUnknown(id string) *Error {
	return &Error{Status: http.StatusNotFound,
		Detail: "unknown collection " + pyRepr(id) + "; see GET /v1/collections", kind: ErrNotFound}
}

// errDenied is the 403 of access.py:158-161.
func errDenied(action Action, id string) *Error {
	return &Error{Status: http.StatusForbidden,
		Detail: "you do not have " + string(action) + " access to collection " + pyRepr(id), kind: ErrForbidden}
}

func errNoAccessible() *Error {
	return &Error{Status: http.StatusNotFound, Detail: DetailNoAccessible, kind: ErrNotFound}
}

func errDuplicate() *Error {
	return &Error{Status: http.StatusUnprocessableEntity, Detail: DetailDuplicate, kind: ErrDuplicate}
}

// errUnauthenticated is the refusal for a missing or blank principal. The
// detail is authentication's own (authn.MissingKey), so the caller cannot
// tell it from a request that carried no credential.
func errUnauthenticated(why string) *Error {
	return &Error{Status: http.StatusUnauthorized, Detail: DetailUnauthenticated,
		Cause: errors.New("authz: " + why), kind: ErrUnauthenticated}
}

func errPrincipal(why string) *Error {
	return &Error{Status: http.StatusInternalServerError, Detail: detailInternal,
		Cause: errors.New("authz: " + why), kind: ErrInvalid}
}

func errInvalid(why string) *Error {
	return &Error{Status: http.StatusInternalServerError, Detail: detailInternal,
		Cause: errors.New("authz: " + why), kind: ErrInvalid}
}

// pyRepr is CPython's repr() of a str (unicode_repr): single quotes unless
// the text contains a single quote and no double quote; backslash, the
// chosen quote, \t, \n and \r escaped; other non-printable code points as
// \xhh, \uhhhh or \Uhhhhhhhh. (The same function as filters.pyStr, which is
// unexported.) The matrix test checks it against Python for every id used.
func pyRepr(s string) string {
	quote := byte('\'')
	if strings.IndexByte(s, '\'') >= 0 && strings.IndexByte(s, '"') < 0 {
		quote = '"'
	}
	var b strings.Builder
	b.WriteByte(quote)
	for _, r := range s {
		switch {
		case r == rune(quote) || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r < ' ' || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		case r < utf8.RuneSelf:
			b.WriteRune(r)
		case unicode.IsPrint(r):
			b.WriteRune(r)
		case r <= 0xff:
			fmt.Fprintf(&b, `\x%02x`, r)
		case r <= 0xffff:
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			fmt.Fprintf(&b, `\U%08x`, r)
		}
	}
	b.WriteByte(quote)
	return b.String()
}
