package aclstore

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/ragstack/ragstack/internal/settings"
)

// Backends (user_store.py:72-75).
const (
	BackendMemory   = "memory"
	BackendSQLite   = "sqlite"
	BackendPostgres = "postgres"
)

// Reader is the read side the phase-1 request path needs. See the package
// doc for the fail-closed contract: on a non-nil error every other result is
// the zero value and MUST NOT be used.
type Reader interface {
	// OwnerOf is owner_of: the grantee_id of the single active owner row of
	// collectionID; found is false when there is none (Python's None). An
	// owner row whose grantee_id is "" is found with owner "" (Python returns
	// '' there, not None).
	OwnerOf(ctx context.Context, collectionID string) (owner string, found bool, err error)
	// OwnersOf is owners_of: an entry for every id that has an active owner
	// row. An id with none is ABSENT from the map (Python maps it to None).
	// Duplicated ids collapse, as in dict.fromkeys. No ids: no read.
	OwnersOf(ctx context.Context, collectionIDs []string) (map[string]string, error)
	// OwnerRowOf is OwnerOf with the row's grantee type: what a caller that
	// DECIDES ownership reads. OwnerOf and OwnersOf return the grantee id
	// whatever its type (Python's owner_of); they are for display and parity.
	OwnerRowOf(ctx context.Context, collectionID string) (row OwnerRow, found bool, err error)
	// OwnerRowsOf is OwnersOf with each row's grantee type.
	OwnerRowsOf(ctx context.Context, collectionIDs []string) (map[string]OwnerRow, error)
	// SharesFor is shares_for: the rows of collectionID, active only unless
	// includeRevoked, ordered by (granted_at, id).
	SharesFor(ctx context.Context, collectionID string, includeRevoked bool) ([]Share, error)
	// GrantsForSubject is the GroupStore's grants_for_subject: active rows
	// granted to the user subject directly, to the built-in public group,
	// or to a real (not built-in), not deleted group the subject is an active
	// member of; ordered by (granted_at, id). Membership is flat: a member
	// row naming a group id expands nothing.
	GrantsForSubject(ctx context.Context, subject string) ([]Share, error)
	// User is get(subject): found is false when there is no row.
	User(ctx context.Context, subject string) (u User, found bool, err error)
	// ServiceAccountDisabled is `rec is not None and rec.is_service and not
	// rec.enabled` (security.py:301, :525). An unregistered subject and a
	// human row are false. The error policy is the caller's (package doc).
	ServiceAccountDisabled(ctx context.Context, subject string) (bool, error)
	// StoredRoleIsAdmin is `rec is not None and rec.is_admin`
	// (security.py:607).
	StoredRoleIsAdmin(ctx context.Context, subject string) (bool, error)
}

// Writer holds the writes a later, reviewed step may enable. Every
// implementation in this package returns ErrWritesNotEnabled.
type Writer interface {
	// UpsertSeen is user_store.upsert_seen (1007): the bearer path's
	// last-seen write. Not implemented: ErrWritesNotEnabled.
	UpsertSeen(ctx context.Context, subject, issuer, email, displayName string) error
}

// Store is a Reader plus the (disabled) Writer.
type Store interface {
	Reader
	Writer
	Describe() string
	Close() error
}

// Config selects the backend. ConfigFromSettings fills it the way
// make_group_store reads the settings.
type Config struct {
	Backend    string // USER_STORE_BACKEND: memory (default) | sqlite | postgres
	SQLitePath string // USER_STORE_PATH
	// RequireDurable is REQUIRE_DURABLE_BACKENDS: refuse the memory backend.
	RequireDurable bool
	// AllowForeignOwner skips the SQLite uid check (the access check stays).
	// For tests and break-glass only; the plan's rule is one account.
	AllowForeignOwner bool
	Logger            *slog.Logger
}

// ConfigFromSettings maps the tenant settings onto a Config.
func ConfigFromSettings(st *settings.Settings) Config {
	return Config{
		Backend:        st.UserStoreBackend,
		SQLitePath:     st.UserStorePath,
		RequireDurable: st.RequireDurableBackends,
	}
}

// Open builds the configured store and, for SQLite, reads the shape once so
// a wrong file is a startup failure (Python probes at boot too,
// api/deps.py:2853-2855). It never creates, migrates or writes the file.
func Open(ctx context.Context, cfg Config) (Store, error) {
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	backend := strings.ToLower(cfg.Backend)
	if backend == "" {
		backend = BackendMemory
	}
	switch backend {
	case BackendSQLite:
		s, err := openSQLite(cfg.SQLitePath, cfg.AllowForeignOwner, log)
		if err != nil {
			return nil, err
		}
		if err := s.probe(ctx); err != nil {
			s.Close()
			return nil, err
		}
		return s, nil
	case BackendPostgres:
		return nil, errors.New("ACL store: USER_STORE_BACKEND=postgres is not supported in this " +
			"build of the Go API; run the tenant on the Python API, or use the sqlite ACL store")
	case BackendMemory:
		if cfg.RequireDurable {
			// api/deps.py:2228: Python refuses it under the same setting.
			return nil, errors.New("ACL store: REQUIRE_DURABLE_BACKENDS is set but " +
				"USER_STORE_BACKEND=memory; the memory store is process-local and holds no " +
				"grants another process could read")
		}
		log.Warn("ACL store: USER_STORE_BACKEND=memory is process-local; the Go API sees an " +
			"empty ACL store (no owners, no shares, no users)")
		return NewMemory(MemoryData{}), nil
	default:
		// validate_user_store_settings (user_store.py:1430) refuses it at boot.
		return nil, fmt.Errorf("ACL store: USER_STORE_BACKEND=%q is not one of [memory postgres "+
			"sqlite]", cfg.Backend)
	}
}

// ---------------------------------------------------------------------------
// Shared semantics: both backends decide through these, so they cannot drift.

// userPredicates are the two security.py predicates over a get() result.
func serviceDisabled(u User, found bool) bool { return found && u.IsService() && !u.Enabled() }
func storedAdmin(u User, found bool) bool     { return found && u.IsAdmin() }

// legacyDisabled is _row_to_record's `bool(disabled) or (bool(disabled_at)
// and not enabled_at)` (user_store.py:965).
func legacyDisabled(flag bool, disabledAt, enabledAt string) bool {
	return flag || (disabledAt != "" && enabledAt == "")
}

// sortShares is the (granted_at, id) order of _SHARE_ORDER and of the
// in-memory sort key. Go compares strings bytewise, which for valid UTF-8 is
// code-point order (Python's str order) and is SQLite's BINARY collation.
func sortShares(rows []Share) {
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].GrantedAt != rows[j].GrantedAt {
			return rows[i].GrantedAt < rows[j].GrantedAt
		}
		return rows[i].ID < rows[j].ID
	})
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ownerIDs drops the grantee type: OwnersOf from OwnerRowsOf.
func ownerIDs(rows map[string]OwnerRow, err error) (map[string]string, error) {
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(rows))
	for id, r := range rows {
		out[id] = r.GranteeID
	}
	return out, nil
}

func dedupe(ids []string) []string {
	seen := make(map[string]bool, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}
