package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	sqlite "modernc.org/sqlite"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/registry"
	"github.com/ragstack/ragstack/internal/tenantapi/sqliteread"
)

// canonicalGlob matches a stamp in FormatStamp's (Python's isoformat) shape.
const canonicalGlob = "[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9]*+00:00"

// TouchSQL is the one statement the Go API runs against the collection
// registry. Parameters: the stamp, the id, the stamp again.
//
// It can only ever set `last_accessed_at`, on an existing row, to a later
// value, while the row is not dormant, restoring or lost. Every condition is
// in the WHERE clause of the single UPDATE, evaluated under the write lock,
// so a touch or a state change Python committed at any earlier moment is
// honoured and nothing is decided from a value Go read before:
//
//   - `id = ?`: an existing row only; an UPDATE never creates one.
//   - state: NULL, the empty string and unknown values count as active, as Python reads
//     them (collection_store.py:1629, 431-434).
//   - monotonic: a stored stamp in Python's format that is >= the new one is
//     kept (byte order is time order for that format, see FormatStamp). A
//     stored value in any other shape (empty, NULL, hand-edited) is replaced,
//     which is what Python's unconditional statement does.
//
// Python's statement, for comparison (collection_store.py _touch_sync):
// `UPDATE collections SET last_accessed_at = ? WHERE id IN (?, ...)`.
const TouchSQL = "UPDATE collections SET last_accessed_at = ? WHERE id = ?" +
	" AND COALESCE(state, '') NOT IN ('dormant', 'restoring', 'lost')" +
	" AND NOT (COALESCE(last_accessed_at, '') GLOB '" + canonicalGlob + "'" +
	" AND last_accessed_at >= ?)"

// BusyTimeout is how long the writer waits for the write lock (plan 4.4
// point 4: 10 s for Go; Python waits 5 s).
const BusyTimeout = 10 * time.Second

// WriteDSN is the writer's DSN, exactly
// "file:<path>?mode=rw&_txlock=immediate&_pragma=busy_timeout(10000)".
//
// mode=rw: read-write, and NEVER create (plain "file:<path>" would create an
// empty database where none exists). _txlock=immediate: the transaction
// starts with BEGIN IMMEDIATE, taking the write lock up front (no
// read-then-upgrade deadlock with Python's writers). busy_timeout: wait for
// Python's writer instead of failing at once. Nothing else: no journal_mode,
// no synchronous, no query_only.
func WriteDSN(abs string) string {
	esc := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(abs)
	return "file:" + esc + "?mode=rw&_txlock=immediate&_pragma=busy_timeout(10000)"
}

// SkipError is a flush that wrote nothing. Reason is one of: "file" (the
// database is missing, not a regular file, foreign-owned, unreadable or not
// writable), "open", "journal_mode" (not WAL), "busy" (the write lock was
// not obtained within the busy timeout), "shape" (not the table Python
// creates, or a trigger on it), "write" (the statement or the commit
// failed; rolled back), "empty-id".
type SkipError struct {
	Reason string
	Path   string
	Err    error
}

func (e *SkipError) Error() string {
	return fmt.Sprintf("collection registry %s: last-access flush skipped (%s): %v", e.Path, e.Reason, e.Err)
}

func (e *SkipError) Unwrap() error { return e.Err }

// SQLiteWriter writes touches into the SQLite collection registry. It holds
// NO connection: every WriteTouches opens the file the path names now, runs
// one transaction and closes (package doc, steps 1-7).
type SQLiteWriter struct {
	path        string // absolute
	allowOthers bool
	log         *slog.Logger

	// beforeCommit, in tests, runs inside the open write transaction after
	// the updates and before COMMIT.
	beforeCommit func()
}

const registryWhat = "collection registry"

// NewSQLiteWriter returns a writer for the registry at path. It opens
// nothing and checks nothing yet: a file that is missing now is a skipped
// flush later, not a startup failure. allowForeignOwner skips the uid check
// (tests and break-glass only).
func NewSQLiteWriter(path string, allowForeignOwner bool, log *slog.Logger) (*SQLiteWriter, error) {
	if path == "" {
		return nil, errors.New("COLLECTION_STORE_PATH is empty")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if log == nil {
		log = slog.Default()
	}
	return &SQLiteWriter{path: abs, allowOthers: allowForeignOwner, log: log}, nil
}

// WriterFromSettings returns the registry writer the settings allow, or nil
// and the reason there is none. There is a writer only when
// GO_REGISTRY_TOUCH_ENABLED=true AND COLLECTION_STORE_BACKEND=sqlite; in every
// other configuration the Go API writes no registry file.
func WriterFromSettings(st *settings.Settings, log *slog.Logger) (Writer, string) {
	if !st.GoRegistryTouchEnabled {
		return nil, "GO_REGISTRY_TOUCH_ENABLED is false: last-access touches are counted, not written"
	}
	backend := strings.ToLower(st.CollectionStoreBackend)
	if backend != registry.BackendSQLite {
		return nil, fmt.Sprintf("COLLECTION_STORE_BACKEND=%q: the Go API writes last_accessed_at only "+
			"to a sqlite registry", st.CollectionStoreBackend)
	}
	w, err := NewSQLiteWriter(st.CollectionStorePath, false, log)
	if err != nil {
		return nil, err.Error()
	}
	return w, ""
}

// Path is the absolute registry path.
func (w *SQLiteWriter) Path() string { return w.path }

func (w *SQLiteWriter) skip(reason string, err error) error {
	return &SkipError{Reason: reason, Path: w.path, Err: err}
}

// WriteTouches runs TouchSQL for every touch in one BEGIN IMMEDIATE
// transaction. Any error is a *SkipError and means nothing was written.
func (w *SQLiteWriter) WriteTouches(ctx context.Context, batch []Touch) (int, error) {
	if len(batch) == 0 {
		return 0, nil
	}
	for _, b := range batch {
		if b.ID == "" {
			return 0, w.skip("empty-id", errors.New("a touch without a collection id"))
		}
	}
	if err := sqliteread.CheckFile(registryWhat, w.path, w.allowOthers); err != nil {
		return 0, w.skip("file", err)
	}
	if err := unix.Access(w.path, unix.W_OK); err != nil {
		return 0, w.skip("file", fmt.Errorf("not writable by this process: %w", err))
	}
	// The directory SQLite uses is the one of the file the path reaches (a
	// symbolic link to the database has its -wal and -shm beside the target).
	target, _ := sqliteread.Canonical(w.path)
	if err := unix.Access(filepath.Dir(target), unix.W_OK|unix.X_OK); err != nil {
		return 0, w.skip("file", fmt.Errorf("directory not writable by this process "+
			"(SQLite keeps the -wal and -shm there): %w", err))
	}
	db, err := sqliteread.OpenDB(w.path, WriteDSN(w.path))
	if err != nil {
		return 0, w.skip("open", err)
	}
	// Closing may checkpoint the WAL into the database (package doc). The
	// connection is counted in the registry's descriptor gate until then
	// (sqliteread.OpenDB): no raw descriptor of the registry, its -wal or its
	// -shm is closed in this process while the write lock is held.
	defer db.Close()
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		return 0, w.skip(busyOr("open", err), err)
	}
	defer conn.Close()
	var mode string
	if err := conn.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return 0, w.skip(busyOr("open", err), err)
	}
	if strings.ToLower(mode) != "wal" {
		return 0, w.skip("journal_mode", fmt.Errorf("journal mode is %q, not the WAL mode the Python "+
			"API sets; the Go API never changes it and does not write a registry in another mode", mode))
	}
	tx, err := conn.BeginTx(ctx, nil) // BEGIN IMMEDIATE (_txlock)
	if err != nil {
		return 0, w.skip(busyOr("write", err), err)
	}
	defer tx.Rollback() // no-op after Commit
	if err := registry.CheckSQLiteShape(ctx, tx, w.path); err != nil {
		var se *registry.SchemaError
		if errors.As(err, &se) {
			return 0, w.skip("shape", err)
		}
		return 0, w.skip("write", err)
	}
	var triggers int
	if err := tx.QueryRowContext(ctx, triggerProbeSQL()).Scan(&triggers); err != nil {
		return 0, w.skip("write", err)
	}
	if triggers != 0 {
		return 0, w.skip("shape", fmt.Errorf("the collections table has %d trigger(s); the Python API "+
			"creates none, and an UPDATE under a trigger could change more than last_accessed_at", triggers))
	}
	stmt, err := tx.PrepareContext(ctx, TouchSQL)
	if err != nil {
		return 0, w.skip("write", err)
	}
	defer stmt.Close()
	rows := 0
	for _, b := range batch {
		stamp := FormatStamp(b.At)
		res, err := stmt.ExecContext(ctx, stamp, b.ID, stamp)
		if err != nil {
			return 0, w.skip(busyOr("write", err), err)
		}
		n, _ := res.RowsAffected()
		rows += int(n)
	}
	if w.beforeCommit != nil {
		w.beforeCommit()
	}
	if err := tx.Commit(); err != nil {
		return 0, w.skip(busyOr("write", err), err)
	}
	return rows, nil
}

// busyOr returns "busy" for SQLITE_BUSY / SQLITE_LOCKED (any extended code),
// else other.
func busyOr(other string, err error) string {
	var se *sqlite.Error
	if errors.As(err, &se) {
		if c := se.Code() & 0xff; c == 5 || c == 6 {
			return "busy"
		}
	}
	return other
}

// triggerProbeSQL counts the triggers on the collections table. NOCASE:
// sqlite_master.tbl_name keeps the spelling of the CREATE TRIGGER statement
// while SQLite resolves table names case-insensitively.
func triggerProbeSQL() string {
	return "SELECT count(*) FROM sqlite_master WHERE type = 'trigger' " +
		"AND tbl_name = 'collections' COLLATE NOCASE"
}
