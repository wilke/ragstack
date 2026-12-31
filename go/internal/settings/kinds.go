// Package settings is the Go definition of the tenant API's settings: one
// field table mirroring python/ragstack/config.py's Settings class (name,
// kind, default, allowed values, bounds, secrecy class), the parsers that
// decode a value the way pydantic-settings does, and Load, which turns an
// environment into a typed Settings value.
//
// The package is shared: the tenant API reads settings with it and the
// control plane (internal/ctl/settings) imports its parsers. It imports
// nothing under internal/ctl. It holds no mutable package state: a loaded
// Settings is a value the caller passes on, never a singleton.
//
// Plan: docs/design/go-api-phase1.md, section 3 (step P2).
package settings

import "fmt"

// Kind is how a value is decoded. It follows the field's annotation in
// config.py and, where config.py adds a validator that changes the decoding,
// that validator.
type Kind int

const (
	// String: `str`, taken verbatim (pydantic does not strip a str).
	String Kind = iota
	// Int: `int` (pydantic's lax int-from-string rules, see ParseInt).
	Int
	// Float: `float` (pydantic-core's float-from-string rules, see ParseFloat).
	Float
	// Bool: `bool` (exactly pydantic's twelve spellings, see ParseBool).
	Bool
	// JSONList: `list[str]` without NoDecode; pydantic-settings JSON-decodes it.
	JSONList
	// JSONMap: `dict[str, str]`, JSON-decoded.
	JSONMap
	// JSONListMap: `dict[str, list[str]]`, JSON-decoded (TENANT_COLLECTIONS).
	JSONListMap
	// SplitList: `Annotated[list[str], NoDecode]` through config.py's
	// _split_list_env: a JSON array or a comma list (see SplitListEnv).
	SplitList
	// ExtraBody: `Annotated[dict[str, Any], NoDecode]` through
	// embed_input.validate_extra_body (see ParseExtraBody).
	ExtraBody
	// Prefix: a `str` through embed_input.decode_prefix_setting and
	// validate_prefix (see ParsePrefix).
	Prefix
	// Normalize: `Annotated[list[str], NoDecode]` through
	// embed_input.validate_normalize (see ParseNormalize).
	Normalize
	// Enum: a `str` whose field validator restricts it to Field.Allowed
	// (after strip+lower when Field.Fold is set).
	Enum
)

func (k Kind) String() string {
	switch k {
	case String:
		return "string"
	case Int:
		return "int"
	case Float:
		return "float"
	case Bool:
		return "bool"
	case JSONList:
		return "json-list"
	case JSONMap:
		return "json-map"
	case JSONListMap:
		return "json-list-map"
	case SplitList:
		return "split-list"
	case ExtraBody:
		return "extra-body"
	case Prefix:
		return "prefix"
	case Normalize:
		return "normalize"
	case Enum:
		return "enum"
	}
	return fmt.Sprintf("Kind(%d)", int(k))
}

// Class is the secrecy class of a key. The values and their String forms are
// those of internal/ctl/settings.Class; a test keeps the two tables equal.
type Class int

const (
	// Unsupported: not a key an operator sets (GOWE_TOOL_IMAGE, retired).
	Unsupported Class = iota
	// Public: a plain setting; its value may be shown.
	Public
	// Secret: a credential; its value never reaches a formatter or a log.
	Secret
	// ExecutableSurface: a path, URL or interpreter knob deciding what code
	// runs or where the process reaches. Shown, but set only by an operator.
	ExecutableSurface
)

func (c Class) String() string {
	switch c {
	case Public:
		return "public"
	case Secret:
		return "secret"
	case ExecutableSurface:
		return "executable-surface"
	default:
		return "unsupported"
	}
}

// Range is a numeric bound from a pydantic Field(ge=, gt=, le=) or a field
// validator. Finite is Field(allow_inf_nan=False): pydantic otherwise accepts
// inf and nan for a float.
type Range struct {
	HasMin, HasMax bool
	Min, Max       float64
	MinExclusive   bool // gt= rather than ge=
	Finite         bool
}

// Field is one setting.
type Field struct {
	// Name is the environment name: config.py's field name, upper-cased
	// (no prefix, no aliases).
	Name string
	Kind Kind
	// Optional: `int | None` / `float | None` / `bool | None`. An absent key
	// is nil (a Phase-1 member is then *int / *float64 / *bool).
	Optional bool
	// BlankIsUnset: a blank value means "unset" (nil). Only the fields whose
	// config.py mode="before" validator maps a blank string to None have it
	// (QDRANT_SEARCH_HNSW_EF and the two QDRANT_SEARCH_QUANTIZATION_*); every
	// other Optional field refuses an empty value, as pydantic does.
	BlankIsUnset bool
	// Default is Python's default in the textual form a tenant.env would
	// carry: "" for an empty string or None, JSON for lists and maps.
	Default string
	// GoDefault, when non-empty, replaces Default in Load: a deliberate,
	// documented divergence of the Go API from Python when the key is
	// ABSENT. An explicit value always means what it means in Python.
	GoDefault string
	// Allowed are the Enum values; Fold: strip and lower-case first.
	Allowed []string
	Fold    bool
	Range   Range
	Class   Class
	// Phase is 1 when the phase-1 Go API reads the field (including the
	// fields GET /v1/config only echoes), 0 when it is known and not read.
	// A Phase-0 field is still decoded by Load, so a value Python would
	// refuse at start-up is refused by Go too; its value is not kept.
	Phase int
	// Source is where the field is defined: "config.py:<line>", or "go" for
	// a setting only the Go API has (GoOnly).
	Source string
	// GoOnly: a new setting of the Go API (plan section 5). Python ignores it
	// when it arrives as process environment; see the Q4 note in load.go.
	GoOnly bool
	// URL: the value is a URL, a list of URLs or a map whose values are
	// URLs. Every textual view of Settings (String, Format, LogValue,
	// MarshalJSON, Redacted) renders it through RedactURL, and its userinfo
	// and query values count as credentials (CredentialValues).
	URL bool
}
