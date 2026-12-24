package aclstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/ragstack/ragstack/internal/tenantapi/sqliteread"
)

// Column lists: exactly what Python selects, in Python's order. There is no
// SELECT *; extra columns a newer Python adds are ignored.
var (
	// acl_store.py:211 _SHARE_COLUMNS.
	shareColumns = []string{
		"id", "collection_id", "grantee_type", "grantee_id", "permission",
		"grant_option", "granted_by", "granted_at", "revoked_by", "revoked_at",
	}
	// user_store.py:843 _COLUMNS.
	userColumns = []string{
		"subject", "issuer", "email", "display_name",
		"provisional", "first_seen_at", "last_seen_at",
		"kind", "created_by", "purpose",
		"disabled", "disabled_by", "disabled_at", "enabled_by", "enabled_at",
		"role", "role_set_by", "role_set_at",
	}
	// group_store.py:215 _GROUP_COLUMNS and :222 _MEMBER_COLUMNS. Only
	// id/built_in/deleted_at and group_id/subject/removed_at are read (in the
	// grants subquery), but a table lacking any of them is not one Python
	// wrote, so the whole contract shape is required.
	groupColumns  = []string{"id", "name", "owner_subject", "built_in", "created_at", "deleted_by", "deleted_at"}
	memberColumns = []string{"id", "group_id", "subject", "added_by", "added_at", "removed_by", "removed_at"}

	requiredShape = map[string][]string{
		"shares": shareColumns, "users": userColumns,
		"groups": groupColumns, "group_members": memberColumns,
	}
	shapeTables = []string{"group_members", "groups", "shares", "users"}
)

// The SQL, verbatim from the Python methods named.
var (
	shareSelect = "SELECT " + strings.Join(shareColumns, ", ") + " FROM shares"
	shareOrder  = " ORDER BY granted_at, id" // acl_store.py:217 _SHARE_ORDER

	// acl_store.py:756-759 (_owner_of_sync), plus the row's grantee_type.
	ownerOfSQL = "SELECT grantee_type, grantee_id FROM shares " +
		"WHERE collection_id = ? AND permission = 'owner' AND revoked_at = ''"

	// group_store.py:766-777 (_group_grants_for_subject_sync).
	grantsSQL = shareSelect +
		" WHERE revoked_at = '' AND (" +
		"(grantee_type = 'user' AND grantee_id = ?) " +
		"OR (grantee_type = 'group' AND grantee_id = 'public') " +
		"OR (grantee_type = 'group' AND grantee_id IN (" +
		"  SELECT gm.group_id FROM group_members gm " +
		"  JOIN groups g ON g.id = gm.group_id " +
		"  WHERE gm.subject = ? AND gm.removed_at = '' " +
		"  AND g.deleted_at = '' AND g.built_in = 0)))" +
		shareOrder

	// user_store.py:916 _SELECT + 1120 (_get_sync).
	userSQL = "SELECT " + strings.Join(userColumns, ", ") + " FROM users WHERE subject = ?"
)

// ownersOfSQL is acl_store.py:767-773 (_owners_of_sync) for n ids, plus the
// row's grantee_type.
func ownersOfSQL(n int) string {
	return "SELECT collection_id, grantee_type, grantee_id FROM shares " +
		"WHERE collection_id IN (?" + strings.Repeat(", ?", n-1) + ") AND permission = 'owner' " +
		"AND revoked_at = ''"
}

// sharesForSQL is acl_store.py:780-786 (_shares_for_sync).
func sharesForSQL(includeRevoked bool) string {
	where := " WHERE collection_id = ?"
	if !includeRevoked {
		where += " AND revoked_at = ''"
	}
	return shareSelect + where + shareOrder
}

// ownersOfBatch bounds the bound parameters per statement (SQLite's limit is
// 32766; Python sends one statement, which a registry this size never
// approaches). Batches run in the same read transaction, so the answer is
// the same snapshot as one statement's.
const ownersOfBatch = 500

const aclWhat = "ACL database"

// SQLite reads USER_STORE_PATH through sqliteread: mode=ro + query_only, one
// open and one read transaction per lookup, no held connection, the shape
// checked inside every transaction.
type SQLite struct {
	file *sqliteread.File
}

func openSQLite(path string, allowOthers bool, log *slog.Logger) (*SQLite, error) {
	if path == "" {
		return nil, &UnavailableError{Source: "sqlite", Op: "open", Err: errors.New("USER_STORE_PATH is empty")}
	}
	f, err := sqliteread.Open(aclWhat, path, allowOthers, log)
	if err != nil {
		return nil, &UnavailableError{Source: "sqlite:" + path, Op: "open", Err: err}
	}
	return &SQLite{file: f}, nil
}

func (s *SQLite) Describe() string { return "sqlite:" + s.file.Path() }

func (s *SQLite) Close() error { return s.file.Close() }

func (s *SQLite) UpsertSeen(context.Context, string, string, string, string) error {
	return ErrWritesNotEnabled
}

// read runs fn in one read transaction after the shape check. Every error
// leaving it matches ErrUnavailable. The read runs detached from ctx
// (sqliteread.Detached): a cancelled request returns at once, its read ends
// within its bound, and what fn wrote is read only after a nil error.
func (s *SQLite) read(ctx context.Context, op string, fn func(context.Context, *sql.Tx) error) error {
	err := sqliteread.Detached(ctx, func(ctx context.Context) error {
		return s.file.Read(ctx, func(ctx context.Context, tx *sql.Tx) error {
			if err := s.checkShape(ctx, tx); err != nil {
				return err
			}
			return fn(ctx, tx)
		})
	})
	if err == nil || errors.Is(err, ErrUnavailable) {
		return err
	}
	return &UnavailableError{Source: s.Describe(), Op: op, Err: err}
}

func (s *SQLite) probe(ctx context.Context) error {
	return s.read(ctx, "startup probe", func(context.Context, *sql.Tx) error { return nil })
}

func (s *SQLite) checkShape(ctx context.Context, tx *sql.Tx) error {
	shapes, err := sqliteread.TableShapes(ctx, tx, shapeTables...)
	if err != nil {
		return err
	}
	se := &SchemaError{Where: s.file.Path(), NotTable: map[string]string{}, Missing: map[string][]string{}}
	bad := false
	for _, t := range shapeTables {
		sh := shapes[t]
		switch {
		case sh.Type == "":
			se.Absent = append(se.Absent, t)
			bad = true
		case sh.Type != "table":
			se.NotTable[t] = sh.Type
			bad = true
		default:
			var missing []string
			for _, c := range requiredShape[t] {
				if !sh.Columns[c] {
					missing = append(missing, c)
				}
			}
			if len(missing) > 0 {
				sort.Strings(missing)
				se.Missing[t] = missing
				bad = true
			}
		}
	}
	if bad {
		return se
	}
	return nil
}

func (s *SQLite) OwnerOf(ctx context.Context, collectionID string) (string, bool, error) {
	row, found, err := s.OwnerRowOf(ctx, collectionID)
	return row.GranteeID, found, err
}

func (s *SQLite) OwnerRowOf(ctx context.Context, collectionID string) (OwnerRow, bool, error) {
	var owners []OwnerRow
	err := s.read(ctx, "owner_of", func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, ownerOfSQL, collectionID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var tv, gv any
			if err := rows.Scan(&tv, &gv); err != nil {
				return err
			}
			typ, err := s.text(tv, "shares", collectionID, "grantee_type")
			if err != nil {
				return err
			}
			g, err := s.text(gv, "shares", collectionID, "grantee_id")
			if err != nil {
				return err
			}
			owners = append(owners, OwnerRow{GranteeType: typ, GranteeID: g})
		}
		return rows.Err()
	})
	if err != nil {
		return OwnerRow{}, false, err
	}
	switch len(owners) {
	case 0:
		return OwnerRow{}, false, nil
	case 1:
		return owners[0], true, nil
	}
	return OwnerRow{}, false, twoOwners(s.Describe(), collectionID, len(owners))
}

func (s *SQLite) OwnersOf(ctx context.Context, collectionIDs []string) (map[string]string, error) {
	return ownerIDs(s.OwnerRowsOf(ctx, collectionIDs))
}

func (s *SQLite) OwnerRowsOf(ctx context.Context, collectionIDs []string) (map[string]OwnerRow, error) {
	out := map[string]OwnerRow{}
	ids := dedupe(collectionIDs)
	if len(ids) == 0 {
		return out, nil // Python returns before connecting
	}
	count := map[string]int{}
	err := s.read(ctx, "owners_of", func(ctx context.Context, tx *sql.Tx) error {
		for start := 0; start < len(ids); start += ownersOfBatch {
			batch := ids[start:min(start+ownersOfBatch, len(ids))]
			args := make([]any, len(batch))
			for i, id := range batch {
				args[i] = id
			}
			if err := func() error {
				rows, err := tx.QueryContext(ctx, ownersOfSQL(len(batch)), args...)
				if err != nil {
					return err
				}
				defer rows.Close()
				for rows.Next() {
					var cv, tv, gv any
					if err := rows.Scan(&cv, &tv, &gv); err != nil {
						return err
					}
					cid, err := s.text(cv, "shares", "", "collection_id")
					if err != nil {
						return err
					}
					typ, err := s.text(tv, "shares", cid, "grantee_type")
					if err != nil {
						return err
					}
					g, err := s.text(gv, "shares", cid, "grantee_id")
					if err != nil {
						return err
					}
					out[cid] = OwnerRow{GranteeType: typ, GranteeID: g}
					count[cid]++
				}
				return rows.Err()
			}(); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, id := range sortedKeys(count) {
		if count[id] > 1 {
			return nil, twoOwners(s.Describe(), id, count[id])
		}
	}
	return out, nil
}

func (s *SQLite) SharesFor(ctx context.Context, collectionID string, includeRevoked bool) ([]Share, error) {
	return s.shares(ctx, "shares_for", sharesForSQL(includeRevoked), collectionID)
}

func (s *SQLite) GrantsForSubject(ctx context.Context, subject string) ([]Share, error) {
	return s.shares(ctx, "grants_for_subject", grantsSQL, subject, subject)
}

func (s *SQLite) shares(ctx context.Context, op, q string, args ...any) ([]Share, error) {
	out := []Share{}
	err := s.read(ctx, op, func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			vals := make([]any, len(shareColumns))
			ptrs := make([]any, len(vals))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				return err
			}
			sh, err := s.decodeShare(vals)
			if err != nil {
				return err
			}
			out = append(out, sh)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *SQLite) User(ctx context.Context, subject string) (User, bool, error) {
	var u User
	found := false
	err := s.read(ctx, "get user", func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, userSQL, subject)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if found {
				// subject is the PRIMARY KEY; two rows mean a damaged file.
				return &IntegrityError{Where: s.Describe(), Detail: fmt.Sprintf("two users rows "+
					"for subject %q", subject)}
			}
			vals := make([]any, len(userColumns))
			ptrs := make([]any, len(vals))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				return err
			}
			if u, err = s.decodeUser(vals); err != nil {
				return err
			}
			found = true
		}
		return rows.Err()
	})
	if err != nil {
		return User{}, false, err
	}
	return u, found, nil
}

func (s *SQLite) ServiceAccountDisabled(ctx context.Context, subject string) (bool, error) {
	u, found, err := s.User(ctx, subject)
	if err != nil {
		// true with the error: a caller that drops err must not read an
		// unreadable store as "not disabled" (Python's non-strict variant,
		// security.py:310-320, fails open; Go does not offer that).
		return true, err
	}
	return serviceDisabled(u, found), nil
}

func (s *SQLite) StoredRoleIsAdmin(ctx context.Context, subject string) (bool, error) {
	u, found, err := s.User(ctx, subject)
	if err != nil {
		return false, err
	}
	return storedAdmin(u, found), nil
}

// ---------------------------------------------------------------------------
// Decoding. modernc returns TEXT as string, INTEGER as int64, REAL as
// float64, BLOB as []byte and NULL as nil.

func (s *SQLite) decodeErr(table, key, col, reason string) error {
	return &DecodeError{Where: s.Describe(), Table: table, Key: key, Column: col, Reason: reason}
}

// text: a str field of a pydantic record. NULL fails validation there
// (Python raises); an INTEGER or REAL is not a str either. A BLOB, which
// pydantic would decode as UTF-8, is refused (stricter).
func (s *SQLite) text(v any, table, key, col string) (string, error) {
	switch x := v.(type) {
	case string:
		// Python's sqlite3 raises on TEXT that is not valid UTF-8, and its
		// callers fail closed; returning the bytes would be more permissive.
		if !utf8.ValidString(x) {
			return "", s.decodeErr(table, key, col, "TEXT that is not valid UTF-8 (Python cannot decode it)")
		}
		return x, nil
	case nil:
		return "", s.decodeErr(table, key, col, "NULL where the Python record requires a string")
	default:
		return "", s.decodeErr(table, key, col, fmt.Sprintf("%T where the Python record requires "+
			"a string", v))
	}
}

// flag: an INTEGER 0/1 column read through bool(). Python's bool() accepts
// anything (bool(None) is False, bool('0') is True); Go accepts only an
// INTEGER and refuses the rest rather than guess.
func (s *SQLite) flag(v any, table, key, col string) (bool, error) {
	if x, ok := v.(int64); ok {
		return x != 0, nil
	}
	if v == nil {
		return false, s.decodeErr(table, key, col, "NULL in an INTEGER 0/1 column")
	}
	return false, s.decodeErr(table, key, col, fmt.Sprintf("%T in an INTEGER 0/1 column", v))
}

func (s *SQLite) decodeShare(v []any) (Share, error) {
	key, _ := v[0].(string)
	var sh Share
	var err error
	strs := []*string{&sh.ID, &sh.CollectionID, &sh.GranteeType, &sh.GranteeID, &sh.Permission,
		nil, &sh.GrantedBy, &sh.GrantedAt, &sh.RevokedBy, &sh.RevokedAt}
	for i, p := range strs {
		if p == nil {
			continue
		}
		if *p, err = s.text(v[i], "shares", key, shareColumns[i]); err != nil {
			return Share{}, err
		}
	}
	if sh.GrantOption, err = s.flag(v[5], "shares", key, "grant_option"); err != nil {
		return Share{}, err
	}
	return sh, nil
}

func (s *SQLite) decodeUser(v []any) (User, error) {
	key, _ := v[0].(string)
	var u User
	var err error
	var kind string
	var disabled bool
	strs := map[int]*string{
		0: &u.Subject, 1: &u.Issuer, 2: &u.Email, 3: &u.DisplayName,
		5: &u.FirstSeenAt, 6: &u.LastSeenAt, 7: &kind, 8: &u.CreatedBy, 9: &u.Purpose,
		11: &u.DisabledBy, 12: &u.DisabledAt, 13: &u.EnabledBy, 14: &u.EnabledAt,
		15: &u.Role, 16: &u.RoleSetBy, 17: &u.RoleSetAt,
	}
	for i := 0; i < len(userColumns); i++ {
		p, ok := strs[i]
		if !ok {
			continue
		}
		if *p, err = s.text(v[i], "users", key, userColumns[i]); err != nil {
			return User{}, err
		}
	}
	if u.Provisional, err = s.flag(v[4], "users", key, "provisional"); err != nil {
		return User{}, err
	}
	if disabled, err = s.flag(v[10], "users", key, "disabled"); err != nil {
		return User{}, err
	}
	// `kind or KIND_HUMAN` (user_store.py:960).
	if kind == "" {
		kind = KindHuman
	}
	u.Kind = kind
	// The legacy quirk (user_store.py:965).
	u.Disabled = legacyDisabled(disabled, u.DisabledAt, u.EnabledAt)
	return u, nil
}
