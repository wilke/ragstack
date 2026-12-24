// Package authn is the Go tenant API's authentication seam (plan 4.1).
//
// This step (P4) defines only the seam: the Principal handlers read from the
// request context, the Authenticator interface the HTTP layer calls at one
// fixed position in the chain, and Interim, which stands in that position
// until step P9 lands the real key table and bearer verification. Interim
// never verifies a credential, so it never lets a caller in on a server that
// authenticates: it serves the keyless dev/test arrangement exactly as Python
// does (the "default" tenant with DEFAULT_ROLE) and refuses everything else.
package authn

import (
	"context"
	"net/http"
	"strings"
)

// DefaultTenant is tenancy.DEFAULT_TENANT.
const DefaultTenant = "default"

// Roles (api/security.py).
const (
	RoleAdmin      = "admin"
	RoleUser       = "user"
	roleResearcher = "researcher" // deprecated alias for user
)

// Principal is the authenticated caller. Step P9 adds the token fields
// (Token, TokenID, TokenExp) of the Python dataclass, as settings.Hidden.
type Principal struct {
	Tenant  string
	Role    string
	Issuer  string
	Subject string
}

// Error is an authentication refusal: the HTTP layer writes
// {"detail": Detail} with Status.
type Error struct {
	Status int
	Detail string
}

func (e *Error) Error() string { return e.Detail }

// Authenticator resolves the principal of a request. Handlers never look at
// credential headers; they read the principal from the context.
type Authenticator interface {
	Authenticate(r *http.Request) (Principal, error)
}

type ctxKey struct{}

// WithPrincipal returns ctx carrying p.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, ctxKey{}, p)
}

// FromContext returns the principal and whether one was set.
func FromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(ctxKey{}).(Principal)
	return p, ok
}

// NormalizeRole maps the deprecated "researcher" alias to "user".
func NormalizeRole(role string) string {
	if role == roleResearcher {
		return RoleUser
	}
	return role
}

// Refusal texts. MissingKey is Python's exact 401 detail.
const (
	MissingKey      = "missing or invalid API key"
	BothCredentials = "present exactly one credential: X-API-Key or Authorization, not both"
	NotAvailable    = "authentication is not available in this build of the Go API; this route is served by the Python API"
)

// Interim is the P4 placeholder. KeysConfigured is len(API_KEYS) > 0;
// IdentityProvider is IDENTITY_PROVIDER ("none" or "" means off).
//
//   - nothing configured: the caller is DefaultTenant with DefaultRole, as in
//     Python's keyless path;
//   - identity provider on and both X-API-Key and a bearer credential: 400,
//     as in Python;
//   - auth configured and no credential (or a non-ASCII key): 401
//     "missing or invalid API key", as in Python;
//   - any credential that would need verifying: 503, because this build
//     cannot verify it. Never 200.
type Interim struct {
	KeysConfigured   bool
	IdentityProvider string
	DefaultRole      string
}

func (a Interim) providerOn() bool {
	p := strings.TrimSpace(a.IdentityProvider)
	return p != "" && !strings.EqualFold(p, "none")
}

// Authenticate implements Authenticator.
func (a Interim) Authenticate(r *http.Request) (Principal, error) {
	keyless := Principal{Tenant: DefaultTenant, Role: NormalizeRole(a.DefaultRole)}
	apiKey := r.Header.Get("X-API-Key")
	if a.providerOn() {
		bearer := bearerCredential(r.Header.Get("Authorization"))
		if bearer != "" && apiKey != "" {
			return Principal{}, &Error{Status: http.StatusBadRequest, Detail: BothCredentials}
		}
		if bearer != "" {
			return Principal{}, &Error{Status: http.StatusServiceUnavailable, Detail: NotAvailable}
		}
	}
	if !a.KeysConfigured {
		return keyless, nil
	}
	if apiKey == "" || !isASCII(apiKey) {
		return Principal{}, &Error{Status: http.StatusUnauthorized, Detail: MissingKey}
	}
	return Principal{}, &Error{Status: http.StatusServiceUnavailable, Detail: NotAvailable}
}

// bearerCredential strips an optional "Bearer " prefix (api/security.py
// _bearer_credential); "" means no credential.
func bearerCredential(h string) string {
	h = strings.TrimSpace(h)
	if len(h) >= 7 && strings.EqualFold(h[:7], "bearer ") {
		h = strings.TrimSpace(h[7:])
	}
	return h
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}
