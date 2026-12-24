package authz

import (
	"fmt"
	"strings"

	"github.com/ragstack/ragstack/internal/tenantapi/authn"
)

// RoleAdmin is the one role that bypasses ownership (authz.py:77). The
// comparison is exact, as in Python: "Admin", "service" or "" are not admin.
const RoleAdmin = "admin"

// Principal is the authenticated caller as authorization reads it. It is an
// interface so that this package does not depend on the shape of
// authn.Principal: FromAuthn adapts it.
//
// A value must come from the authentication middleware (the request
// context), never from a request body, query string or header.
type Principal interface {
	// Subject is the ACL subject: the string compared with shares.grantee_id
	// and with the owner. In Python it is Principal.tenant ("issuer:sub" for
	// a bearer identity, the mapped tenant for an API key; authz.py:9-12).
	Subject() string
	// Tenant is the data tenant stamped on the caller's chunks. In Python
	// it is the same string as Subject; this package refuses a principal
	// for which the two differ.
	Tenant() string
	// Role is the normalised RBAC role ("admin" | "user").
	Role() string
	// Kind is "human", "service" or "" (unknown). It never changes a
	// decision: Python's authorization does not read it (a disabled service
	// account is refused by authentication). It is logged with the admin
	// bypass.
	Kind() string
	// Groups are group ids asserted by the credential, if any. They are
	// NEVER consulted: group membership is read from the ACL database
	// (aclstore.GrantsForSubject), so a token cannot assert its way into a
	// group.
	Groups() []string
}

type authnPrincipal struct{ p authn.Principal }

// FromAuthn adapts authn.Principal.
//
// The ACL subject AND the data tenant are p.Tenant, as in Python
// (access.py:109: resolve_access(principal.tenant, principal.role, ...);
// scope.py:75 and tenancy.py:39 read principal.tenant too). authn.Principal
// also has a Subject field: the BARE subject of a bearer identity ("alice"
// where Tenant is "bvbrc:alice"), "" for an API key. It names the caller's
// workspace home when the API acts as the user; it is not an ACL subject,
// no authorization code in Python reads it, and it is not read here. So a
// bearer principal, whose Subject and Tenant always differ, is authorized
// exactly as its Tenant.
//
// Kind is authn.Principal.Kind(): "human" for a bearer identity, "service"
// for an API key, "" for a keyless caller. It is logged and decides nothing.
func FromAuthn(p authn.Principal) Principal { return authnPrincipal{p} }

func (a authnPrincipal) Subject() string  { return a.p.Tenant }
func (a authnPrincipal) Tenant() string   { return a.p.Tenant }
func (a authnPrincipal) Role() string     { return a.p.Role }
func (a authnPrincipal) Kind() string     { return a.p.Kind() }
func (a authnPrincipal) Groups() []string { return nil }

// who is a validated principal.
type who struct {
	subject string
	role    string
	kind    string
}

func (w who) admin() bool { return w.role == RoleAdmin }

// identify validates p and never panics: a nil Principal, a nil pointer
// behind the interface (whose methods would dereference it) and a subject
// that is empty or whitespace-only are all "no authenticated caller"
// (ErrUnauthenticated, 401). A principal whose subject and tenant differ is
// a programming error of the adapter that built it (ErrInvalid, 500).
func identify(p Principal) (w who, err error) {
	if p == nil {
		return who{}, errUnauthenticated("no principal")
	}
	defer func() {
		if r := recover(); r != nil {
			w, err = who{}, errUnauthenticated(fmt.Sprintf("the principal is unusable: %v", r))
		}
	}()
	s := p.Subject()
	if strings.TrimSpace(s) == "" {
		return who{}, errUnauthenticated("the principal's subject is empty")
	}
	if p.Tenant() != s {
		return who{}, errPrincipal("the principal's subject and tenant differ")
	}
	return who{subject: s, role: p.Role(), kind: p.Kind()}, nil
}
