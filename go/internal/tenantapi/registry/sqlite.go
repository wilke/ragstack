package registry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
	_ "modernc.org/sqlite" // the driver ctl already uses (plan 2.3)
)

// sqliteDSN is the read pool's DSN (plan 4.4 point 2), exactly
// "file:<path>?mode=rw&_pragma=busy_timeout(10000)&_pragma=query_only(1)".
//
// query_only(1): SQLite refuses every statement that would write the
// database (INSERT/UPDATE/DELETE, DDL, writing PRAGMAs), so a bug in this
// package cannot modify the file. The driver applies it to every pooled
// connection.
//
// busy_timeout(10000): a read that meets a lock (WAL recovery, a checkpoint
// resetting the -shm) waits up to 10 s instead of failing.
//
// mode=rw: open read-write but never CREATE, so a missing registry is an
// error, never a fresh empty database owned by the Go process. This is NOT
// mode=ro: a read-only connection cannot recover a WAL left by a crashed
// writer, nor create the -shm a WAL reader needs (plan 4.4). No
// journal_mode is set (Go accepts the WAL mode Python set, and logs it), and
// immutable=1 is never used on a live file.
//
// Why it is safe beside the Python writer: in WAL mode a reader works from
// the last committed snapshot and never takes the write lock, so Python's
// writes neither wait for Go nor see SQLITE_BUSY from it; every Go read is
// one statement, so no read transaction stays open to hold back a
// checkpoint; a half-written transaction is invisible until its commit
// frame is in the WAL.
func sqliteDSN(abs string) string {
	esc := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(abs)
	return "file:" + esc + "?mode=rw&_pragma=busy_timeout(10000)&_pragma=query_only(1)"
}

type sqliteSource struct {
	path        string // absolute
	allowOthers bool
	log         *slog.Logger

	mu   sync.Mutex
	db   *sql.DB
	pin  *sql.Conn // one long-lived connection: PRAGMA data_version is per connection
	dev  uint64
	ino  uint64
	warn sync.Once
}

func fileID(path string) (dev, ino uint64, err error) {
	st, err := os.Stat(path)
	if err != nil {
		return 0, 0, err
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, fmt.Errorf("%s: no inode information", path)
	}
	return uint64(sys.Dev), uint64(sys.Ino), nil
}

// checkSQLiteFiles enforces plan 4.4 point 5 before any open: the database
// and its -wal/-shm (when present) must be readable and writable by this
// process and, unless allowOthers, owned by its effective uid; the directory
// must be writable, because SQLite creates the -wal/-shm there (with the
// database file's mode). A Go API under another account than the tenant's
// Python API would otherwise fail here, or leave a -shm the other cannot
// write.
func checkSQLiteFiles(path string, allowOthers bool) error {
	euid := os.Geteuid()
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		st, err := os.Stat(p)
		if err != nil {
			if p != path && errors.Is(err, os.ErrNotExist) {
				continue
			}
			return err
		}
		if !st.Mode().IsRegular() {
			return fmt.Errorf("%s is not a regular file", p)
		}
		if sys, ok := st.Sys().(*syscall.Stat_t); ok && !allowOthers && int(sys.Uid) != euid {
			return fmt.Errorf("%s is owned by uid %d but this process runs as uid %d; the Go "+
				"API must run as the account of the tenant's Python API (plan 4.4 point 5)",
				p, sys.Uid, euid)
		}
		if err := unix.Access(p, unix.R_OK|unix.W_OK); err != nil {
			return fmt.Errorf("%s is not readable and writable by this process: %v", p, err)
		}
	}
	dir := filepath.Dir(path)
	if err := unix.Access(dir, unix.W_OK|unix.X_OK); err != nil {
		return fmt.Errorf("directory %s is not writable by this process (SQLite creates the "+
			"-wal and -shm files there): %v", dir, err)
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
	s := &sqliteSource{path: abs, allowOthers: allowOthers, log: log}
	if err := s.reopen(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// reopen (re)opens the pool on whatever file is at the path now. Called at
// open and whenever the path names a different inode (a restore replaced
// the file: Python opens per operation and follows it, so Go must too).
func (s *sqliteSource) reopen(ctx context.Context) error {
	if _, err := os.Stat(s.path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("collection registry %s does not exist; the Python API creates "+
				"it on boot and the Go API never does", s.path)
		}
		return err
	}
	if err := checkSQLiteFiles(s.path, s.allowOthers); err != nil {
		return err
	}
	dev, ino, err := fileID(s.path)
	if err != nil {
		return err
	}
	db, err := sql.Open("sqlite", sqliteDSN(s.path))
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(2)
	pin, err := db.Conn(ctx)
	if err != nil {
		db.Close()
		return fmt.Errorf("collection registry %s: %w", s.path, err)
	}
	var mode string
	if err := pin.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		pin.Close()
		db.Close()
		return fmt.Errorf("collection registry %s: %w", s.path, err)
	}
	if mode != "wal" {
		s.log.Warn("collection registry: journal mode is not WAL; reads may wait on the "+
			"Python writer (Go never changes the mode)", "path", s.path, "journal_mode", mode)
	} else {
		s.log.Info("collection registry opened read-only", "path", s.path, "journal_mode", mode)
	}
	s.closeLocked()
	s.db, s.pin, s.dev, s.ino = db, pin, dev, ino
	return nil
}

func (s *sqliteSource) closeLocked() {
	if s.pin != nil {
		s.pin.Close()
		s.pin = nil
	}
	if s.db != nil {
		s.db.Close()
		s.db = nil
	}
}

func (s *sqliteSource) Describe() string { return "sqlite:" + s.path }

// Token is "<dev>:<inode>:<data_version>". data_version moves whenever
// another connection commits; the inode moves when the file is replaced.
func (s *sqliteSource) Token(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	dev, ino, err := fileID(s.path)
	if err != nil {
		return "", err
	}
	if dev != s.dev || ino != s.ino || s.pin == nil {
		if err := s.reopen(ctx); err != nil {
			return "", err
		}
	}
	var v int64
	if err := s.pin.QueryRowContext(ctx, "PRAGMA data_version").Scan(&v); err != nil {
		return "", err
	}
	return strconv.FormatUint(dev, 10) + ":" + strconv.FormatUint(ino, 10) + ":" +
		strconv.FormatInt(v, 10), nil
}

func (s *sqliteSource) Load(ctx context.Context) ([]Entry, error) {
	s.mu.Lock()
	db := s.db
	s.mu.Unlock()
	if db == nil {
		return nil, errors.New("registry closed")
	}
	have := map[string]bool{}
	rows, err := db.QueryContext(ctx, "SELECT name FROM pragma_table_info('collections')")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return nil, err
		}
		have[name] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := checkColumns(s.path, have); err != nil {
		return nil, err
	}
	return scanEntries(ctx, s.path, func(ctx context.Context) (rowIter, error) {
		r, err := db.QueryContext(ctx, selectSQL)
		if err != nil {
			return nil, err
		}
		return sqlRows{r}, nil
	}, s.log, &s.warn)
}

func (s *sqliteSource) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closeLocked()
	return nil
}

// rowIter is the part of *sql.Rows / pgx.Rows the scanner needs.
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
