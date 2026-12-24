package registry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	sqlite "modernc.org/sqlite" // the driver ctl already uses (plan 2.3)
)

// sqliteDSN is the reader's DSN, exactly
// "file:<path>?mode=ro&_pragma=busy_timeout(10000)&_pragma=query_only(1)".
//
// mode=ro: the connection is opened SQLITE_OPEN_READONLY. This is what keeps
// the database file and its -wal byte-identical. A read-write connection
// (mode=rw, even with query_only) checkpoints the WAL into the database and
// deletes the -wal when it is the last connection to close, and query_only
// does not refuse `PRAGMA wal_checkpoint` or a `journal_mode=` change. A
// read-only connection can do none of that. Measured with this driver
// (TestSQLiteReaderNeverChangesFiles): mode=ro reads rows that exist only in
// the -wal of a crashed writer (it rebuilds the wal-index in the -shm, which
// needs no write to the database), and Open + refreshes + Close leave the
// database and the -wal byte-identical.
//
// What a mode=ro connection may create, with the database file's mode: the
// -shm, and an EMPTY -wal when none exists (SQLite opens the WAL of a WAL-mode
// database on first read even read-only). It never writes the database,
// never writes, truncates or deletes an existing -wal, and never changes the
// journal mode. The one case it cannot serve: the directory is not writable
// and there is no -shm to use; openErr turns that into a startup error that
// says what to fix (Go never falls back to mode=rw or immutable=1).
//
// immutable=1 is never used: on a live file it serves stale rows (it skips
// the WAL entirely).
//
// query_only(1): belt and braces; SQLite refuses DML, DDL and writing
// PRAGMAs on the connection.
//
// busy_timeout(10000): a read that meets a lock (another process running WAL
// recovery, a checkpoint resetting the wal-index) waits up to 10 s.
//
// Why it is safe beside the Python writer: in WAL mode a reader works from
// the last committed snapshot and never takes the write lock, so Python's
// writes neither wait for Go nor see SQLITE_BUSY from it; each refresh is one
// short read transaction on a connection that is closed straight after, so
// nothing holds back a checkpoint; a half-written transaction is invisible
// until its commit frame is in the WAL.
func sqliteDSN(abs string) string {
	esc := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(abs)
	return "file:" + esc + "?mode=ro&_pragma=busy_timeout(10000)&_pragma=query_only(1)"
}

// sqliteSource holds NO connection between refreshes: every Load opens the
// file the path names now, reads it in one transaction and closes it. So a
// restore that renames another database over the path is followed on the
// next refresh (Python opens per operation too), and Go never keeps the old
// inode, its -wal or its -shm open. A read-only close never checkpoints, so
// opening per refresh does not change the files either.
//
// A restore must remove (or replace together) the old -wal and -shm. SQLite
// cannot tell which database a -wal belongs to: a stale -wal left beside a
// renamed-in database is replayed over it, by Python (which then checkpoints
// it INTO the new file) and by Go alike. Go cannot detect that; it only
// guarantees it holds none of those files open
// (TestSQLiteFollowsRenamedFile).
type sqliteSource struct {
	path        string // absolute
	allowOthers bool
	log         *slog.Logger

	mu       sync.Mutex // serialises loads; guards lastMode, closed
	lastMode string
	closed   bool
	warn     sync.Once
}

// checkSQLiteFile checks what cannot race with the Python writer: the
// database file itself and its directory. The -wal and -shm are NOT checked:
// Python creates and deletes them on every connection, so a stat followed by
// a use races with it; the open itself is the test (openErr explains its
// failures). The database must be a regular file readable by this process
// and, unless allowOthers, owned by its effective uid: SQLite creates the
// -shm (and an empty -wal) with the database's mode but this process's uid,
// so a Go API under another account would leave sidecars the Python API
// cannot write (plan 4.4 point 5).
func checkSQLiteFile(path string, allowOthers bool) error {
	st, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("collection registry %s does not exist; the Python API creates "+
				"it on boot and the Go API never does", path)
		}
		return err
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("collection registry %s is not a regular file", path)
	}
	if sys, ok := st.Sys().(*syscall.Stat_t); ok && !allowOthers && int(sys.Uid) != os.Geteuid() {
		return fmt.Errorf("collection registry %s is owned by uid %d but this process runs as "+
			"uid %d; the Go API must run as the account of the tenant's Python API (plan 4.4 "+
			"point 5)", path, sys.Uid, os.Geteuid())
	}
	if err := unix.Access(path, unix.R_OK); err != nil {
		return fmt.Errorf("collection registry %s is not readable by this process: %v", path, err)
	}
	return nil
}

func openSQLite(ctx context.Context, path string, allowOthers bool, log *slog.Logger) (*sqliteSource, error) {
	if path == "" {
		return nil, errors.New("COLLECTION_STORE_PATH is empty")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := checkSQLiteFile(abs, allowOthers); err != nil {
		return nil, err
	}
	return &sqliteSource{path: abs, allowOthers: allowOthers, log: log}, nil
}

func (s *sqliteSource) Describe() string { return "sqlite:" + s.path }

// Token is "": there is no cheap change token without a long-lived
// connection (PRAGMA data_version is per connection, and the file's
// size/mtime miss same-size WAL rewrites), so the Store reads the whole
// registry on each check and publishes only when it changed. The registry
// is small and the read is one SELECT.
func (s *sqliteSource) Token(context.Context) (string, error) { return "", nil }

// retryDelay is the pause before the one retry of a failed open.
const retryDelay = 50 * time.Millisecond

func (s *sqliteSource) Load(ctx context.Context) ([]Entry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, errors.New("registry closed")
	}
	if err := checkSQLiteFile(s.path, s.allowOthers); err != nil {
		return nil, err
	}
	entries, opening, err := s.loadOnce(ctx)
	if err != nil && opening && ctx.Err() == nil {
		// One bounded retry of a transient open error (Python creating or
		// deleting the -wal/-shm at the same instant, a recovery lock).
		t := time.NewTimer(retryDelay)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
		entries, opening, err = s.loadOnce(ctx)
	}
	if err != nil && opening {
		return nil, s.openErr(err)
	}
	return entries, err
}

// loadOnce opens, reads in one read transaction, and closes. opening reports
// that the failure happened before the first statement succeeded (the
// retryable phase).
func (s *sqliteSource) loadOnce(ctx context.Context) (entries []Entry, opening bool, err error) {
	db, err := sql.Open("sqlite", sqliteDSN(s.path))
	if err != nil {
		return nil, true, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, true, err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, true, err
	}
	defer tx.Rollback() // a read transaction: nothing to commit
	var mode string
	if err := tx.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return nil, true, err
	}
	if mode != s.lastMode {
		if mode != "wal" {
			s.log.Warn("collection registry: journal mode is not WAL; reads may wait on the "+
				"Python writer (Go never changes the mode)", "path", s.path, "journal_mode", mode)
		} else {
			s.log.Info("collection registry read-only", "path", s.path, "journal_mode", mode)
		}
		s.lastMode = mode
	}
	// The shape check: a real table (not a view) with every column read.
	var kind string
	err = tx.QueryRowContext(ctx, "SELECT type FROM sqlite_master WHERE name = 'collections'").Scan(&kind)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, false, err
	}
	if kind != "" && kind != "table" {
		return nil, false, &SchemaError{Where: s.path, NotTable: kind}
	}
	have := map[string]bool{}
	rows, err := tx.QueryContext(ctx, "SELECT name FROM pragma_table_info('collections')")
	if err != nil {
		return nil, false, err
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return nil, false, err
		}
		have[name] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if err := checkColumns(s.path, have); err != nil {
		return nil, false, err
	}
	entries, err = scanEntries(ctx, s.path, func(ctx context.Context) (rowIter, error) {
		r, err := tx.QueryContext(ctx, selectSQL)
		if err != nil {
			return nil, err
		}
		return sqlRows{r}, nil
	}, s.log, &s.warn)
	return entries, false, err
}

// openErr explains an open failure. The case mode=ro cannot serve is a
// directory this process cannot write with no -shm in it (SQLite must create
// one to read a WAL database): SQLITE_CANTOPEN or SQLITE_READONLY_DIRECTORY.
func (s *sqliteSource) openErr(err error) error {
	dir := filepath.Dir(s.path)
	var se *sqlite.Error
	code := 0
	if errors.As(err, &se) {
		code = se.Code()
	}
	const cantOpen, readonlyDirectory = 14, 1544
	if (code&0xff == cantOpen || code == readonlyDirectory) && unix.Access(dir, unix.W_OK|unix.X_OK) != nil {
		return fmt.Errorf("collection registry %s: cannot open read-only: directory %s is not "+
			"writable by this process and SQLite must create %s-shm there to read a WAL "+
			"database. Run the Go API as the account that owns the registry (plan 4.4 point 5) "+
			"or make the directory writable by it; the Go API never falls back to a read-write "+
			"or immutable open (%v)", s.path, dir, filepath.Base(s.path), err)
	}
	return fmt.Errorf("collection registry %s: %w", s.path, err)
}

func (s *sqliteSource) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}

// rowIter is the part of *sql.Rows the scanner needs (an interface so a
// later backend can supply its own rows).
type rowIter interface {
	Next() bool
	Values() ([]any, error)
	Err() error
	Close()
}

type sqlRows struct{ *sql.Rows }

func (r sqlRows) Values() ([]any, error) {
	vals := make([]any, len(sqlColumns))
	ptrs := make([]any, len(vals))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if err := r.Scan(ptrs...); err != nil {
		return nil, err
	}
	return vals, nil
}

func (r sqlRows) Close() { r.Rows.Close() }

// scanEntries runs the one SELECT and decodes every row; a legacy `default`
// row is dropped (warned once per source, like _live_rows).
func scanEntries(ctx context.Context, where string, query func(context.Context) (rowIter, error),
	log *slog.Logger, warnOnce *sync.Once) ([]Entry, error) {
	rows, err := query(ctx)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	warn := func(msg string) { log.Warn(msg, "registry", where) }
	var out []Entry
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			return nil, err
		}
		if id, _ := sqlValue(vals[0]).(string); id == ReservedID {
			warnOnce.Do(func() { warnLegacyDefault(log, where) })
			continue
		}
		e, err := entryFromSQL(vals, warn)
		if err != nil {
			return nil, fmt.Errorf("collection registry %s: %w", where, err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func warnLegacyDefault(log *slog.Logger, where string) {
	log.Warn("collection registry: ignoring a legacy 'default' row; that id names the "+
		"POINTER a request resolves through when it omits 'collection', not a collection "+
		"(#276); the Python API removes it on its next write", "registry", where)
}
