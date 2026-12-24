// Package aclstore reads the tenant's ACL database: the shares, groups,
// group_members and users tables that the Python API owns (one database, one
// store object: python/ragstack/group_store.py extends acl_store.py extends
// user_store.py; api/deps.py:2831-2857 installs it as the user, ACL and group
// store at once). It is the read side of plan step P7.
//
// # Lookups and their Python sources
//
// Every lookup answers exactly what the Python method of the deployed store
// (SqliteGroupStore / InMemoryGroupStore) answers, and the SQLite backend
// runs the same SQL text:
//
//	OwnerOf           acl_store.py:754  (_owner_of_sync)
//	OwnersOf          acl_store.py:763  (_owners_of_sync)
//	OwnerRowOf        the same row as OwnerOf, with its grantee_type column
//	OwnerRowsOf       the same rows as OwnersOf, with their grantee_type
//	                  (the same statements, selecting one more column; no
//	                  Python method returns the type. A caller that DECIDES
//	                  ownership reads these and requires OwnerRow.IsUser)
//	SharesFor         acl_store.py:779  (_shares_for_sync)
//	GrantsForSubject  group_store.py:764 (_group_grants_for_subject_sync, the
//	                  #245 override that expands real-group shares; NOT the
//	                  acl_store.py:789 base version)
//	User              user_store.py:1118 (_get_sync) + _row_to_record (951)
//	ServiceAccountDisabled  api/security.py:301 and :525 (_strict, 513)
//	                  (rec is not None and rec.is_service and not rec.enabled)
//	StoredRoleIsAdmin api/security.py:607 (rec is not None and rec.is_admin)
//
// # Fail-closed contract
//
// This package feeds authorization. EVERY non-nil error returned by a
// lookup means "the ACL database could not answer", and the caller MUST turn
// it into a 503 (or into the caller's documented failure policy), NEVER into
// an empty answer. In particular:
//
//   - A lookup never returns "no grants", "no owner", "no such user" or
//     "not disabled" together with an error; on error every other result is
//     the zero value and MUST be ignored.
//   - A missing file, a file this process may not read, an open failure, a
//     table that is absent, is a view, or lacks a column that is read
//     (SchemaError), a query failure, a NULL or wrongly typed value in any
//     column read (DecodeError), and two active owner rows for one
//     collection (IntegrityError) are all errors. errors.Is(err,
//     ErrUnavailable) is true for every one of them.
//   - The shape is checked inside the same read transaction as the query, on
//     every read, so a database renamed into place by a restore is checked
//     before it is believed.
//   - There is no cache, so there is no stale answer: every call reads the
//     file the path names now. A closed store answers ErrUnavailable.
//   - Decoding is never more permissive than Python: where Python's pydantic
//     models would raise on a value, Go raises; where Python would coerce a
//     value Go cannot type exactly (bool() of a NULL or of TEXT in an INTEGER
//     column), Go raises too. Stricter means a 503 where Python answers,
//     never an answer where Python would refuse.
//
// What the CALLER decides is the policy on an error, and Python's is not
// uniform (port it in P9/P10, not here): resolve_access maps a store error
// to AuthzUnavailable/503 (authz.py:90-106); _stored_role_is_admin fails
// closed to "not admin" (security.py:568); _service_account_disabled fails
// OPEN to "not disabled" on the API-key path (security.py:254), by
// design and documented there; scope widening fails soft to "no extra
// tenant" (api/scope.py:69-74).
//
// # Writes
//
// None. The interface carries UpsertSeen (user_store.py:1007, the debounced
// last-seen write of the bearer path) so a later reviewed step can add it;
// every implementation here returns ErrWritesNotEnabled. The SQLite file is
// opened mode=ro + query_only (tenantapi/sqliteread); no DDL is ever run and
// the file is never created.
//
// # Backends
//
// USER_STORE_BACKEND=sqlite reads USER_STORE_PATH. postgres is refused at
// Open with "not supported in this build". memory is Python's process-local
// store, which another process cannot read: refused under
// REQUIRE_DURABLE_BACKENDS (as Python refuses it, api/deps.py:2228), and
// otherwise an empty store. NewMemory builds a populated in-memory store for
// tests, with the semantics of InMemoryGroupStore.
package aclstore
