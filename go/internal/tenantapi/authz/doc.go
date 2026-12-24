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
// # Fail closed
//
// Every ACL lookup error and every registry error (a stale snapshot, a
// serving view that cannot be built) is an *Error with status 503 that
// matches ErrUnavailable. No error is ever read as "no grants", "no owner"
// or "no such collection". Nothing is cached: every call reads the ACL
// database and takes the registry's current snapshot.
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
//   - A non-admin decision always performs the same two ACL reads (OwnerOf,
//     GrantsForSubject), also for a missing or out-of-allowlist id and for
//     the owner; an admin decision performs OwnerOf. Python skips reads on
//     several paths, so an ACL outage is a 503 in Go on paths where Python
//     still answers (404 for a missing id, 200 for the owner, 200 with auth
//     unconfigured, 200 with a narrower scope when the widening lookup
//     fails).
//   - A principal whose subject is empty or whitespace-only, or whose
//     subject and tenant differ, is refused (500). Python has one string for
//     both and no rule for a blank one.
package authz
