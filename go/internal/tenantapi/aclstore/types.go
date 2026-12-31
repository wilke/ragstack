package aclstore

import (
	"errors"
	"fmt"
	"strings"
)

// Vocabulary (acl_store.py:66-77, user_store.py:80-111). Compared exactly:
// Python compares these with ==, and SQLite with its default BINARY
// collation, so every comparison is case-sensitive and byte-exact.
const (
	GranteeUser  = "user"
	GranteeGroup = "group"

	PermRead  = "read"
	PermWrite = "write"
	PermOwner = "owner"

	// PublicGroup is the built-in world-readable group; its membership is
	// constant-true and never materialized in group_members.
	PublicGroup = "public"

	KindHuman   = "human"
	KindService = "service"

	RoleAdmin = "admin"
)

// Share is one shares row (acl_store.py:107 ShareRecord). RevokedAt == ""
// means active.
type Share struct {
	ID           string `json:"id"`
	CollectionID string `json:"collection_id"`
	GranteeType  string `json:"grantee_type"`
	GranteeID    string `json:"grantee_id"`
	Permission   string `json:"permission"`
	GrantOption  bool   `json:"grant_option"`
	GrantedBy    string `json:"granted_by"`
	GrantedAt    string `json:"granted_at"`
	RevokedBy    string `json:"revoked_by"`
	RevokedAt    string `json:"revoked_at"`
}

// Active is ShareRecord.active: revoked_at == ”.
func (s Share) Active() bool { return s.RevokedAt == "" }

// OwnerRow is the grantee of a collection's single active owner row, with
// the grantee type the row stores. The writer creates owner rows for user
// grantees only; a reader that decides ownership must require IsUser and
// treat any other type as "no owner".
type OwnerRow struct {
	GranteeType string
	GranteeID   string
}

// IsUser reports that the row names a user subject (grantee_type == "user",
// compared exactly).
func (o OwnerRow) IsUser() bool { return o.GranteeType == GranteeUser }

// User is one users row as user_store._row_to_record (951-971) returns it:
// Kind is already "human" when the column read ” (the `kind or KIND_HUMAN`
// fallback), and Disabled already carries the legacy quirk
// (`bool(disabled) or (bool(disabled_at) and not enabled_at)`, 965).
type User struct {
	Subject     string `json:"subject"`
	Issuer      string `json:"issuer"`
	Email       string `json:"email"`
	DisplayName string `json:"display_name"`
	Provisional bool   `json:"provisional"`
	FirstSeenAt string `json:"first_seen_at"`
	LastSeenAt  string `json:"last_seen_at"`
	Kind        string `json:"kind"`
	CreatedBy   string `json:"created_by"`
	Purpose     string `json:"purpose"`
	Disabled    bool   `json:"disabled"`
	DisabledBy  string `json:"disabled_by"`
	DisabledAt  string `json:"disabled_at"`
	EnabledBy   string `json:"enabled_by"`
	EnabledAt   string `json:"enabled_at"`
	Role        string `json:"role"`
	RoleSetBy   string `json:"role_set_by"`
	RoleSetAt   string `json:"role_set_at"`
}

// IsAdmin is UserRecord.is_admin (user_store.py:203): only the exact stored
// value "admin" elevates; "", "user", "Admin" or anything else does not.
func (u User) IsAdmin() bool { return u.Role == RoleAdmin }

// Enabled is UserRecord.enabled (213): not disabled.
func (u User) Enabled() bool { return !u.Disabled }

// IsService is UserRecord.is_service (227): kind == 'service' exactly.
func (u User) IsService() bool { return u.Kind == KindService }

// ErrUnavailable is matched (errors.Is) by EVERY error a lookup returns: the
// ACL database could not answer, and the caller must not treat the result
// as "no grants", "no owner", "no user" or "not disabled".
var ErrUnavailable = errors.New("ACL database unavailable")

// ErrWritesNotEnabled is returned by every write method (UpsertSeen) of this
// read-only build. It does NOT match ErrUnavailable: it says nothing about
// the database's health.
var ErrWritesNotEnabled = errors.New("aclstore: writes are not enabled in this build " +
	"(read-only ACL store; upsert_seen is a later, reviewed step)")

// UnavailableError wraps an open, read or query failure.
type UnavailableError struct {
	Source string
	Op     string
	Err    error
}

func (e *UnavailableError) Error() string {
	return fmt.Sprintf("ACL database %s: %s: %v", e.Source, e.Op, e.Err)
}
func (e *UnavailableError) Unwrap() []error { return []error{ErrUnavailable, e.Err} }

// SchemaError is an ACL database this reader refuses to read: a table is
// absent or not a real table, or lacks a column that is read.
type SchemaError struct {
	Where    string
	Absent   []string            // tables with no sqlite_master entry
	NotTable map[string]string   // table -> sqlite_master type ("view", ...)
	Missing  map[string][]string // table -> missing columns (sorted)
}

func (e *SchemaError) Error() string {
	var parts []string
	if len(e.Absent) > 0 {
		parts = append(parts, "no "+strings.Join(e.Absent, ", ")+" table(s)")
	}
	for _, t := range sortedKeys(e.NotTable) {
		parts = append(parts, fmt.Sprintf("`%s` is a %s, not a table", t, e.NotTable[t]))
	}
	for _, t := range sortedKeys(e.Missing) {
		parts = append(parts, fmt.Sprintf("%s lacks %s", t, strings.Join(e.Missing[t], ", ")))
	}
	return fmt.Sprintf("ACL database %s: %s. Every table and column read here exists since "+
		"ragstack v1.1.0 and the Python API creates or migrates them on boot (user_store, "+
		"acl_store, group_store); the Go API never runs DDL. Start the tenant's current Python "+
		"API once against this file (or point USER_STORE_PATH at the right file), then retry",
		e.Where, strings.Join(parts, "; "))
}
func (e *SchemaError) Unwrap() error { return ErrUnavailable }

// DecodeError is a row value Python's record models would reject, or that
// Go cannot type exactly (a NULL, TEXT in an INTEGER column, a BLOB).
type DecodeError struct {
	Where  string
	Table  string
	Key    string // the row's id / subject when it could be read
	Column string
	Reason string
}

func (e *DecodeError) Error() string {
	return fmt.Sprintf("ACL database %s: %s row %q: column %s: %s; refusing to answer from "+
		"an undecodable row", e.Where, e.Table, e.Key, e.Column, e.Reason)
}
func (e *DecodeError) Unwrap() error { return ErrUnavailable }

// IntegrityError is a state the Python store's invariants forbid, such as two
// active owner rows for one collection (the shares_active_owner partial
// unique index). Python would answer with an arbitrary one of them; Go
// refuses.
type IntegrityError struct {
	Where  string
	Detail string
}

func (e *IntegrityError) Error() string {
	return fmt.Sprintf("ACL database %s: %s", e.Where, e.Detail)
}
func (e *IntegrityError) Unwrap() error { return ErrUnavailable }
