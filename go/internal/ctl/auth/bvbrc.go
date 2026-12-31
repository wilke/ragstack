// Package auth resolves the calling principal of a control-plane request:
// BV-BRC signed tokens (this file), ctl API keys (keys.go), opaque sessions
// and the HTTP middleware that binds the three together (middleware.go).
//
// The BV-BRC verifier itself lives in internal/tenantapi/identity since plan
// step P9 (docs/design/go-api-phase1.md): one verifier, shared with the Go
// tenant API, replayed against contracts/fixtures/identity/bvbrc/vectors.json
// by both packages' tests. This file keeps the control plane's names and its
// key-server policy (identity.PolicyControlPlane: a stale cached key is used
// while the key server is down, failed fetches are negatively cached), which
// New pins, so nothing in the ctl changes behaviour.
package auth

import "github.com/ragstack/ragstack/internal/tenantapi/identity"

// The verifier's types, under the names the control plane has always used.
type (
	Identity      = identity.Identity
	IdentityError = identity.IdentityError
	FetchFunc     = identity.FetchFunc
	Options       = identity.Options
	Verifier      = identity.Verifier
)

// DefaultSigningSubjects is identity.DefaultSigningSubjects.
var DefaultSigningSubjects = identity.DefaultSigningSubjects

// Issuer is the issuer id the verifier stamps on the identities it returns.
const Issuer = identity.Issuer

// The two error kinds every failure wraps (see identity.ErrInvalid).
var (
	ErrInvalid     = identity.ErrInvalid
	ErrUnavailable = identity.ErrUnavailable
)

// New builds the control plane's Verifier. It always applies
// identity.PolicyControlPlane, whatever opts.Policy says.
func New(opts Options) (*Verifier, error) {
	opts.Policy = identity.PolicyControlPlane
	return identity.New(opts)
}

func invalid(reason string) error { return identity.Invalid(reason) }
