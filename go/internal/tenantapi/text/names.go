package text

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxIndexNameBytes is Elasticsearch's MAX_INDEX_NAME_BYTES.
const maxIndexNameBytes = 255

// ErrIndexName is matched (errors.Is) by every *IndexNameError.
var ErrIndexName = errors.New("text: not a single concrete Elasticsearch index name")

// IndexNameError is a refused index name. Its text names the rule, never the
// name itself beyond a quoted, length-bounded copy.
type IndexNameError struct {
	Name   string
	Reason string
}

func (e *IndexNameError) Error() string {
	n := e.Name
	if len(n) > 64 {
		n = n[:64] + "..."
	}
	return fmt.Sprintf("text: index name %s refused: %s", strconv.QuoteToASCII(n), e.Reason)
}

// Is matches ErrIndexName.
func (e *IndexNameError) Is(target error) bool { return target == ErrIndexName }

// ValidateIndexName accepts only a name that Elasticsearch reads as exactly
// one concrete index. Index names reach this package from a registry Entry
// (Entry.ESIndex()) or an ES_COLLECTION_ROUTES key, NEVER from request data;
// this check is the backstop that keeps one Store on one index even so.
//
// The rules are Elasticsearch's own for index names
// (MetadataCreateIndexService.validateIndexOrAliasName and validateIndexName;
// https://www.elastic.co/guide/en/elasticsearch/reference/8.19/indices-create-index.html#indices-create-api-path-params):
// lowercase only; none of \ / * ? " < > | , # or a space; no ':' (which
// also names a remote cluster, "cluster:index"); must not start with '-',
// '_' or '+'; must not be "." or ".."; at most 255 bytes. On top of those,
// so that no name is a pattern, an expression or a path trick even where ES
// would resolve it: "_all" (already refused by the leading '_'), '%'
// (percent-encoding), any whitespace or control character, and invalid
// UTF-8 are refused too. A leading '.' (hidden and system indices) is
// allowed, as ES allows it.
func ValidateIndexName(name string) error {
	bad := func(reason string) error { return &IndexNameError{Name: name, Reason: reason} }
	switch {
	case name == "":
		return bad("empty")
	case name == "." || name == "..":
		return bad(`"." and ".." are not index names`)
	case name == "_all":
		return bad(`"_all" addresses every index`)
	case len(name) > maxIndexNameBytes:
		return bad("longer than 255 bytes")
	case !utf8.ValidString(name):
		return bad("not valid UTF-8")
	}
	switch name[0] {
	case '-', '_', '+':
		return bad("must not start with '-', '_' or '+'")
	}
	for _, r := range name {
		switch {
		case strings.ContainsRune(`,*?"<>|\/#%:`, r):
			return bad("must not contain any of , * ? \" < > | \\ / # % :")
		case unicode.IsSpace(r) || unicode.IsControl(r):
			return bad("must not contain whitespace or control characters")
		}
	}
	if strings.ToLower(name) != name {
		return bad("must be lowercase")
	}
	return nil
}

// Endpoint is an Elasticsearch base URL. The URL as configured (which may
// carry userinfo, i.e. basic-auth credentials) is kept in an unexported
// field; String, GoString, Format, MarshalText and every fmt verb print the
// redacted form, with userinfo, query and fragment removed.
type Endpoint struct{ raw string }

// NewEndpoint wraps a configured base URL.
func NewEndpoint(raw string) Endpoint { return Endpoint{raw: raw} }

// IsZero reports whether no URL was configured.
func (e Endpoint) IsZero() bool { return e.raw == "" }

// String is the URL without userinfo, query or fragment; a URL that does
// not parse prints as "<invalid URL>" (its text might hold a credential).
func (e Endpoint) String() string { return redactURL(e.raw) }

// GoString keeps %#v from printing the raw field.
func (e Endpoint) GoString() string { return "text.Endpoint(" + strconv.Quote(e.String()) + ")" }

// Format handles every fmt verb.
func (e Endpoint) Format(f fmt.State, verb rune) {
	if verb == 'v' && f.Flag('#') {
		_, _ = io.WriteString(f, e.GoString())
		return
	}
	_, _ = io.WriteString(f, e.String())
}

// MarshalText writes the redacted form (JSON, slog text).
func (e Endpoint) MarshalText() ([]byte, error) { return []byte(e.String()), nil }

func redactURL(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return "<invalid URL>"
	}
	u.User = nil
	u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = "", false, "", ""
	return strings.TrimRight(u.String(), "/")
}
