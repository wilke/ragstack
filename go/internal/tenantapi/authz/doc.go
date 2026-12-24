// Package authz is the Go tenant API's one authorization seam (plan 4.1,
// 4.3.11, step P10). It ports, statement by statement:
//
//	python/ragstack/authz.py                  resolve_access (63), resolve_read_many (134)
//	python/ragstack/api/access.py             enforce_access (115), filter_readable (169)
//	python/ragstack/api/default_collection.py visible_entries (108), pick_default (126),
//	                                          resolve_default_entry (141)
//	python/ragstack/api/routers/query.py      _check_allowlist (912), _resolve_entry (943),
//	                                          the multi-collection loop (1058-1066)
//	python/ragstack/tenancy.py                allowed_collection_ids (53)
//	python/ragstack/api/collections.py        CollectionRegistry.permitted (244)
//
// # The decision
//
// A Decision is what the Authorizer learned about one principal and one
// collection id. Its fields are unexported: the only values that allow
// anything are made here, from the registry and the ACL database, and the
// zero Decision allows nothing. package tenancy turns an allowing Decision
// into the tenant scope the stores accept; nothing else can.
//
// A collection that is absent from the registry, one outside the caller's
// TENANT_COLLECTIONS allowlist and one the caller may not read produce
// decisions that are indistinguishable through this package's API and
// produce the same error (status and detail) from Enforce.
//
// # Ownership
//
// A collection belongs to the subject of its single active owner row when,
// and only when, that row is granted to a user (grantee_type "user",
// compared exactly; aclstore.OwnerRow). This one rule is applied in decide,
// which every entry point goes through: the single decision, the batch, the
// listing, the default collection, the admin path, and (through
// Decision.Owner) the tenant scope. An owner row granted to a group or to
// any other type makes nobody the owner and never widens a scope.
//
// # Fail closed
//
// Every ACL lookup error and every registry error (a stale snapshot, a
// serving view that cannot be built) is an *Error with status 503 that
// matches ErrUnavailable. No error is ever read as "no grants", "no owner"
// or "no such collection". Nothing is cached: every call reads the ACL
// database and takes the registry's current snapshot.
//
// The zero Config is refused by New: Config.Auth has no usable zero value,
// so read and write are open only when a Config says AuthOpen, which
// ConfigFromSettings derives from the settings by Python's rule
// (access.auth_configured).
//
// A DEFAULT_COLLECTION_ID that names no registered collection is refused by
// New when the registry can be read then, as Python refuses to start
// (deps.py:1371-1377). The registry reloads while the process runs; when
// the configured default stops naming a collection, Visible and ResolveRead
// for an omitted collection (or the pointer name) answer 503 until it does
// again. Another collection is never served in its place. Decisions for an
// explicit id are not affected.
//
// A missing principal, or one whose subject is empty or whitespace-only, is
// "no authenticated caller": 401 with authentication's own detail
// (ErrUnauthenticated), from every entry point, without an ACL read and
// without a panic (a nil pointer behind the interface included).
//
// An administrator is not exempt from an ACL outage: the admin decision
// reads the owner row (the admin's scope is widened by the collection's
// owner), and its failure is the same 503 everyone gets. Python's admin
// read keeps working there; Go's does not, on purpose (the named exception
// "outage-admin" in failclosed_test.go).
//
// # Where Go is stricter than Python
//
// Each of these is a named exception of the parity matrix (matrix_test.go)
// or, when it needs a failing store, of failclosed_test.go:
//
//   - The registry and the allowlist are part of EVERY decision. Python's
//     resolve_access / enforce_access / resolve_read_many look at ACL rows
//     only and rely on each handler to resolve the registry and apply the
//     allowlist first.
//   - A non-admin decision always performs the same two ACL reads
//     (OwnerRowOf, GrantsForSubject), also for a missing or out-of-allowlist
//     id and for the owner; an admin decision performs OwnerRowOf. Python
//     skips reads on several paths, so an ACL outage is a 503 in Go on paths
//     where Python still answers (404 for a missing id, 200 for the owner,
//     200 for an administrator, 200 with auth unconfigured, 200 with a
//     narrower scope when the widening lookup fails).
//   - Ownership requires a user-type owner row on every path (see
//     Ownership).
//   - A configured default collection that is not registered is a 503 on the
//     default path while the process runs, not a fallback to the first
//     visible entry.
//   - A principal whose subject is empty or whitespace-only is refused
//     (401); one whose subject and tenant differ is refused (500). Python
//     has one string for both and no rule for a blank one.
//
// # Python behaviours not carried over
//
// These follow from the two named exception classes of the parity matrix
// (registry-first, allowlist-always). They are Go's rules, stated here so
// that the handler step does not rediscover them:
//
//   - A confined owner cannot act on a collection it owns outside its
//     allowlist. TENANT_COLLECTIONS applies to every action (read, write,
//     owner), so for a confined caller a collection outside its list is an
//     unknown collection, whoever owns it.
//   - Owner actions on an unregistered id are refused. A decision needs a
//     registry entry; ACL rows under an id the registry does not hold
//     decide nothing.
//   - Two Python routes ask about a principal other than the caller: the
//     transfer route checks what the OLD owner can still read after the
//     transfer, and the create route rewords its 409 depending on whether
//     the caller could read the existing collection's owner. Both need a
//     sanctioned way to ask "what may principal X do with collection C"
//     for an X that did not authenticate this request. THIS API DOES NOT
//     EXIST YET: every entry point here takes the authenticated Principal,
//     and tenancy refuses a decision made for anyone else. It must be
//     designed in the handler step (who may ask, about whom, and what the
//     answer may reveal); until then those two checks cannot be ported and
//     must not be approximated with a hand-built Principal.
package authz
