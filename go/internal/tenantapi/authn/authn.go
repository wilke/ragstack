// Package authn authenticates a request to the Go tenant API (plan 4.1,
// step P9): a port of python/ragstack/api/security.py's `_authenticate` and
// everything it calls.
//
// # The decision order (Service.Authenticate)
//
//  1. Read X-API-Key (an empty value is no key, as in FastAPI's APIKeyHeader)
//     and, only when IDENTITY_PROVIDER names a provider, Authorization: the
//     value stripped, an optional case-insensitive "Bearer " removed, stripped
//     again. With the provider off the Authorization header is not an input.
//  2. Provider on, a bearer credential AND a key: 400. No precedence rule.
//  3. Provider on and a bearer credential: the bearer path (6).
//  4. Otherwise the key path. No API_KEYS configured: the caller is the
//     "default" tenant with DEFAULT_ROLE, whatever it sent. Configured: a
//     missing, non-ASCII or unknown key is 401 "missing or invalid API key";
//     a known key maps to API_KEY_TENANTS[key] (else "default") and
//     API_KEY_ROLES[key] (else DEFAULT_ROLE). A key may also be configured
//     by its SHA-256 (API_KEY_DIGESTS, API_KEY_DIGEST_TENANTS,
//     API_KEY_DIGEST_ROLES; plan 5.4 stage B): such an entry counts as a
//     configured key, is matched the same way, and takes its tenant and
//     role from the two digest maps only.
//  5. Key path, always: if the principal's tenant is a registered service
//     account that is disabled, 401 "service account is disabled". Cached
//     per subject for SERVICE_ACCOUNT_DISABLED_CACHE_TTL_SECONDS.
//  6. Bearer path: verify (identity cache, then the BV-BRC verifier). Not
//     verifiable: 401 "invalid or expired bearer credential". Could not
//     decide: 503 "identity provider unavailable". The tenant is
//     "issuer:subject". The role is admin when that string is in
//     ADMIN_SUBJECTS, else admin when the users row stores exactly "admin"
//     AND the read succeeded (cached for ADMIN_ROLE_CACHE_TTL_SECONDS), else
//     "user" — never DEFAULT_ROLE. The last-seen write is debounced per
//     subject and skipped while the ACL store's writes are not enabled.
//
// # Store failures
//
//   - Stored admin role (bearer): fails CLOSED to "user", request continues
//     (security.py _stored_role_is_admin).
//   - Disabled check with a VERIFIED API KEY and the ACL database unreachable:
//     fails OPEN, as Python does and as the plan requires (5.4): the key has
//     verified, the flag is a soft revoke.
//   - Disabled check everywhere else fails CLOSED with 503: on the keyless
//     path (no credential was verified, so Python's reason for failing open
//     does not hold), when the database answered something this reader
//     refuses to interpret (aclstore SchemaError, DecodeError,
//     IntegrityError — Python would have read the row), and when the
//     request's own context ended during the read (such a verdict is never
//     cached either: a caller must not be able to seed "not disabled" by
//     abandoning a request).
//
// # What is never logged
//
// No key, no token, no signature, no subject. Refusals are not logged at
// all; store and key-server outages are logged once per outage.
package authn

import (
	"context"
	"net/http"

	"github.com/ragstack/ragstack/internal/settings"
)

// DefaultTenant is tenancy.DEFAULT_TENANT; PublicTenant tenancy.PUBLIC_TENANT.
const (
	DefaultTenant = "default"
	PublicTenant  = "public"
)

// Roles (api/security.py).
const (
	RoleAdmin      = "admin"
	RoleUser       = "user"
	roleResearcher = "researcher" // deprecated alias for user
)

// Credential says how a principal authenticated.
type Credential string

const (
	// CredentialNone is the keyless dev/test arrangement: nothing was verified.
	CredentialNone Credential = ""
	// CredentialAPIKey is a configured X-API-Key.
	CredentialAPIKey Credential = "api_key"
	// CredentialBearer is a verified bearer token.
	CredentialBearer Credential = "bearer"
)

// Kinds of principal, in the users table's vocabulary (user_store.py).
const (
	KindHuman   = "human"
	KindService = "service"
)

// Principal is the authenticated caller. Tenant, Role, Token, TokenID,
// TokenExp, Issuer and Subject are the Python dataclass (security.py
// Principal); Credential and KeyFingerprint are additions.
type Principal struct {
	// Tenant is the data tenant and the authorization subject: the key's
	// tenant, or "issuer:subject" for a bearer identity.
	Tenant string
	// Role is "admin" or "user", already normalized.
	Role string
	// Issuer and Subject are set on the bearer path only ("" otherwise).
	Issuer  string
	Subject string
	// Token is the verified bearer credential, so a later step can act as
	// the user. Hidden: every formatter prints settings.Redacted. Empty
	// unless Credential is CredentialBearer.
	Token settings.Hidden[string]
	// TokenID and TokenExp (unix seconds) are the verified token's; "" and 0
	// for a key or keyless principal.
	TokenID  string
	TokenExp int64
	// Credential is how the caller authenticated.
	Credential Credential
	// KeyFingerprint names the API key without revealing it ("sha256:" + 16
	// hex, the ctl ledger's form); "" unless Credential is CredentialAPIKey.
	KeyFingerprint string
}

// Kind is the kind of caller as far as authentication can tell: a bearer
// identity is a person (KindHuman), an API key a deployment credential
// (KindService) whether or not its tenant is registered as a service
// account, and a keyless caller is neither (""). Python's Principal has no
// such field; nothing in its authorization reads one.
func (p Principal) Kind() string {
	switch p.Credential {
	case CredentialBearer:
		return KindHuman
	case CredentialAPIKey:
		return KindService
	}
	return ""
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

// Refusal texts. All but NotAvailable and StoreUnavailable are
// api/security.py's exact details; StoreUnavailable is api/access.py's.
const (
	MissingKey          = "missing or invalid API key"
	BothCredentials     = "present exactly one credential: X-API-Key or Authorization, not both"
	AccountDisabled     = "service account is disabled"
	InvalidBearer       = "invalid or expired bearer credential"
	ProviderUnavailable = "identity provider unavailable"
	StoreUnavailable    = "authorization store unavailable; refusing to serve (fail closed)"
	NotAvailable        = "authentication is not available in this build of the Go API; this route is served by the Python API"
)

func refuse(status int, detail string) error { return &Error{Status: status, Detail: detail} }
