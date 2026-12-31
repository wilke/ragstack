// Package sqliteread is the one way the Go tenant API opens a SQLite file
// that the Python API owns and Go only reads: the collection registry
// (tenantapi/registry) and the ACL database (tenantapi/aclstore).
//
// The rules it enforces, measured in step P6 (plan 4.4 point 2, "Corrected
// by step P6"):
//
//   - The DSN is mode=ro plus query_only(1) plus busy_timeout(10000). Never
//     mode=rw, never immutable=1, never a journal_mode change.
//   - One open per read: Read opens the file the path names NOW, runs one
//     read transaction and closes. No connection is held between reads, so a
//     restore that renames another database over the path is followed on the
//     next read and Go never keeps an old inode, -wal or -shm open.
//   - The -wal and -shm are never examined to decide whether or how to open
//     (Python creates and deletes them on every connection, so a pre-check
//     races); the open itself is the test, and its failure is explained. The
//     registry's change token (tenantapi/registry, token.go) does stat the
//     -wal and read its header, for another purpose: to decide whether a
//     read is NEEDED, where a wrong "changed" costs one read and "unchanged"
//     is only trusted under its settle rule. It keeps read-only descriptors
//     of the -wal and the -shm for that, and never closes one itself:
//     SQLite holds POSIX locks on the database file and the -shm, and
//     closing any descriptor of a file drops this process's locks on it.
//     Every SQLite connection and every such descriptor goes through the
//     descriptor gate of gate.go, which is the only code that closes one.
//   - The path may be, or pass through, a symbolic link. It is resolved anew
//     by every open (and by every token sample), never once at start: the
//     gate identifies a database by its canonical name and its inode at the
//     moment of the open (gate.go, "What a database IS").
//   - Never DDL, never a write, never create the database file.
//
// The table shape check (a real table carrying every column read) is offered
// as TableShapes; each caller states its own required columns and builds its
// own refusal, because the remediation differs per database.
package sqliteread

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

// DSN is the reader's DSN, exactly
// "file:<path>?mode=ro&_pragma=busy_timeout(10000)&_pragma=query_only(1)".
//
// mode=ro: the connection is opened SQLITE_OPEN_READONLY. This is what keeps
// the database file and its -wal byte-identical. A read-write connection
// (mode=rw, even with query_only) checkpoints the WAL into the database and
// deletes the -wal when it is the last connection to close, and query_only
// does not refuse `PRAGMA wal_checkpoint` or a `journal_mode=` change. A
// read-only connection can do none of that. Measured with this driver
// (registry TestSQLiteReaderNeverChangesFiles, aclstore
// TestSQLiteReadsLeaveFilesIdentical): mode=ro reads rows that exist only in
// the -wal of a crashed writer (it rebuilds the wal-index in the -shm, which
// needs no write to the database), and open + reads + close leave the
// database and the -wal byte-identical.
//
// What a mode=ro connection may create, with the database file's mode: the
// -shm, and an EMPTY -wal when none exists (SQLite opens the WAL of a WAL-mode
// database on first read even read-only). It never writes the database,
// never writes, truncates or deletes an existing -wal, and never changes the
// journal mode. The one case it cannot serve: the directory is not writable
// and there is no -shm to use; Read turns that into an error that says what
// to fix (Go never falls back to mode=rw or immutable=1).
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
// writes neither wait for Go nor see SQLITE_BUSY from it; each read is one
// short read transaction on a connection that is closed straight after, so
// nothing holds back a checkpoint; a half-written transaction is invisible
// until its commit frame is in the WAL.
func DSN(abs string) string {
	esc := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(abs)
	return "file:" + esc + "?mode=ro&_pragma=busy_timeout(10000)&_pragma=query_only(1)"
}

// CheckFile checks what cannot race with the Python writer: the database
// file itself. The -wal and -shm are NOT checked: Python creates and deletes
// them on every connection, so a stat followed by a use races with it; the
// open itself is the test (Read explains its failures). The database must be
// a regular file readable by this process and, unless allowOthers, owned by
// its effective uid: SQLite creates the -shm (and an empty -wal) with the
// database's mode but this process's uid, so a Go API under another account
// would leave sidecars the Python API cannot write (plan 4.4 point 5).
//
// what names the file in messages ("collection registry", "ACL database").
func CheckFile(what, path string, allowOthers bool) error {
	st, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%s %s does not exist; the Python API creates "+
				"it on boot and the Go API never does", what, path)
		}
		return err
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("%s %s is not a regular file", what, path)
	}
	if sys, ok := st.Sys().(*syscall.Stat_t); ok && !allowOthers && int(sys.Uid) != os.Geteuid() {
		return fmt.Errorf("%s %s is owned by uid %d but this process runs as "+
			"uid %d; the Go API must run as the account of the tenant's Python API (plan 4.4 "+
			"point 5)", what, path, sys.Uid, os.Geteuid())
	}
	if err := unix.Access(path, unix.R_OK); err != nil {
		return fmt.Errorf("%s %s is not readable by this process: %v", what, path, err)
	}
	return nil
}

// RetryDelay is the pause before the one retry of a failed open.
const RetryDelay = 50 * time.Millisecond

// ReadTimeout bounds a read that runs detached from its caller (Detached),
// as the registry's refreshTimeout bounds a refresh: SQLite's busy timeout
// is 10 s and an open is retried once.
const ReadTimeout = 30 * time.Second

// Detached runs fn on a context that the caller's cancellation does not
// reach, the registry's pattern (registry.Store.flight):
// context.WithoutCancel(ctx) bounded by ReadTimeout, and by ctx's deadline
// when it has one. A read on a context cancelled mid-statement is
// interrupted and its connection discarded by database/sql without waiting
// for the driver's close, which can leave the connection's files (and their
// POSIX locks) open after the *sql.DB is closed. When ctx ends first,
// Detached returns ctx.Err() at once and fn finishes in the background
// within its bound: the caller may read what fn writes only when Detached
// returned nil.
func Detached(ctx context.Context, fn func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ReadTimeout)
	if dl, ok := ctx.Deadline(); ok {
		var cancel2 context.CancelFunc
		dctx, cancel2 = context.WithDeadline(dctx, dl)
		c1 := cancel
		cancel = func() { cancel2(); c1() }
	}
	done := make(chan error, 1)
	go func() {
		defer cancel()
		done <- fn(dctx)
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// File is one read-only SQLite file. It holds NO connection: every Read opens,
// reads in one transaction and closes. Read is safe for concurrent use; each
// call has its own connection.
type File struct {
	what        string
	path        string // absolute
	allowOthers bool
	log         *slog.Logger

	mu       sync.Mutex // guards lastMode, closed
	lastMode string
	closed   bool
}

// Open resolves path, checks the file (CheckFile) and returns a File. It
// opens no connection.
func Open(what, path string, allowOthers bool, log *slog.Logger) (*File, error) {
	if log == nil {
		log = slog.Default()
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := CheckFile(what, abs, allowOthers); err != nil {
		return nil, err
	}
	return &File{what: what, path: abs, allowOthers: allowOthers, log: log}, nil
}

// Path is the absolute path.
func (f *File) Path() string { return f.path }

// ErrClosed is returned by Read after Close.
var ErrClosed = errors.New("sqlite reader closed")

// Read re-checks the file, opens it read-only, begins one read transaction,
// logs the journal mode when it changes, and calls fn with the transaction.
// The open phase (everything before fn) is retried once after RetryDelay: a
// transient failure there is Python creating or deleting the -wal/-shm at
// the same instant, or a recovery lock. An error from fn is returned as is
// and never retried. The transaction is always rolled back (it is a read).
func (f *File) Read(ctx context.Context, fn func(ctx context.Context, tx *sql.Tx) error) error {
	f.mu.Lock()
	closed := f.closed
	f.mu.Unlock()
	if closed {
		return ErrClosed
	}
	if err := CheckFile(f.what, f.path, f.allowOthers); err != nil {
		return err
	}
	opening, err := f.readOnce(ctx, fn)
	if err != nil && opening && ctx.Err() == nil {
		t := time.NewTimer(RetryDelay)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
		opening, err = f.readOnce(ctx, fn)
	}
	if err != nil && opening {
		return f.openErr(err)
	}
	return err
}

func (f *File) readOnce(ctx context.Context, fn func(context.Context, *sql.Tx) error) (opening bool, err error) {
	db, err := OpenDB(f.path, DSN(f.path))
	if err != nil {
		return true, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		return true, err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return true, err
	}
	defer tx.Rollback() // a read transaction: nothing to commit
	var mode string
	if err := tx.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return true, err
	}
	f.noteMode(mode)
	return false, fn(ctx, tx)
}

func (f *File) noteMode(mode string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if mode == f.lastMode {
		return
	}
	if mode != "wal" {
		f.log.Warn(f.what+": journal mode is not WAL; reads may wait on the "+
			"Python writer (Go never changes the mode)", "path", f.path, "journal_mode", mode)
	} else {
		f.log.Info(f.what+" read-only", "path", f.path, "journal_mode", mode)
	}
	f.lastMode = mode
}

// openErr explains an open failure. The case mode=ro cannot serve is a
// directory this process cannot write with no -shm in it (SQLite must create
// one to read a WAL database): SQLITE_CANTOPEN or SQLITE_READONLY_DIRECTORY.
func (f *File) openErr(err error) error {
	// The -shm is beside the file the path reaches, not beside a link to it.
	target, _ := Canonical(f.path)
	dir := filepath.Dir(target)
	var se *sqlite.Error
	code := 0
	if errors.As(err, &se) {
		code = se.Code()
	}
	const cantOpen, readonlyDirectory = 14, 1544
	if (code&0xff == cantOpen || code == readonlyDirectory) && unix.Access(dir, unix.W_OK|unix.X_OK) != nil {
		return fmt.Errorf("%s %s: cannot open read-only: directory %s is not "+
			"writable by this process and SQLite must create %s-shm there to read a WAL "+
			"database. Run the Go API as the account that owns the file (plan 4.4 point 5) "+
			"or make the directory writable by it; the Go API never falls back to a read-write "+
			"or immutable open (%v)", f.what, f.path, dir, filepath.Base(target), err)
	}
	return fmt.Errorf("%s %s: %w", f.what, f.path, err)
}

// Close makes every later Read fail with ErrClosed. There is no connection
// to release.
func (f *File) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

// Shape is what sqlite_master and pragma_table_info say about one name.
type Shape struct {
	// Type is the sqlite_master type of the object ("table", "view", ...),
	// "" when there is no such object.
	Type string
	// Columns is the set of column names (empty when Type is "").
	Columns map[string]bool
}

// TableShapes reads the shape of every named object inside tx, in one query.
// Names are matched exactly (sqlite_master.name = ?), so an object created
// under another spelling of the name counts as absent: the caller refuses
// rather than guesses. Every requested name is a key of the result.
func TableShapes(ctx context.Context, tx *sql.Tx, names ...string) (map[string]Shape, error) {
	out := make(map[string]Shape, len(names))
	if len(names) == 0 {
		return out, nil
	}
	for _, n := range names {
		out[n] = Shape{Columns: map[string]bool{}}
	}
	args := make([]any, len(names))
	for i, n := range names {
		args[i] = n
	}
	q := "SELECT m.name, m.type, p.name FROM sqlite_master m " +
		"LEFT JOIN pragma_table_info(m.name) p WHERE m.name IN (?" +
		strings.Repeat(", ?", len(names)-1) + ")"
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name, kind string
		var col sql.NullString
		if err := rows.Scan(&name, &kind, &col); err != nil {
			return nil, err
		}
		sh := out[name]
		sh.Type = kind
		if col.Valid {
			sh.Columns[col.String] = true
		}
		out[name] = sh
	}
	return out, rows.Err()
}
