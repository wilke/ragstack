package jobstore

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

	"github.com/ragstack/ragstack/internal/tenantapi/sqliteread"
	"golang.org/x/sys/unix"
	sqlite "modernc.org/sqlite"
)

// The SQLite open below is COPIED from go/internal/tenantapi/registry/sqlite.go
// (step P6: sqliteDSN, checkSQLiteFile, the one retry, openErr), which does
// not export it; the rationale, and the measurements behind it, are in that
// file's comments and in plan 4.4 point 2 ("Corrected by step P6"). Replace
// this copy with the shared helper once one is extracted. The rules:
//
//   - mode=ro + query_only(1) + busy_timeout(10000). mode=ro is what keeps
//     the database and its -wal byte-identical (a read-write connection,
//     even query_only, checkpoints and deletes the -wal on its last close).
//     It may create a -shm and an empty -wal; never writes the database,
//     never touches an existing -wal, never changes the journal mode, never
//     creates the database (a missing file is an open error).
//   - One open per read, closed straight after: no held connection, so a
//     restore that renames another file into place is followed on the next
//     read, and nothing holds back Python's checkpoints.
//   - The -wal and -shm are never stat'ed beforehand (Python creates and
//     deletes them on every connection; the open is the test).
//   - Never DDL, never immutable=1, never a fallback to mode=rw.

func sqliteDSN(abs string) string {
	esc := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(abs)
	return "file:" + esc + "?mode=ro&_pragma=busy_timeout(10000)&_pragma=query_only(1)"
}

// checkSQLiteFile: the database is a regular file, readable, and (unless
// allowOthers) owned by this process's uid: SQLite creates the -shm with this
// process's uid, so a Go API under another account would leave sidecars the
// Python API cannot write (plan 4.4 point 5).
func checkSQLiteFile(path string, allowOthers bool) error {
	st, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("job store %s does not exist; the Python API creates it on boot "+
				"and the Go API never does", path)
		}
		return err
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("job store %s is not a regular file", path)
	}
	if sys, ok := st.Sys().(*syscall.Stat_t); ok && !allowOthers && int(sys.Uid) != os.Geteuid() {
		return fmt.Errorf("job store %s is owned by uid %d but this process runs as uid %d; the "+
			"Go API must run as the account of the tenant's Python API (plan 4.4 point 5)",
			path, sys.Uid, os.Geteuid())
	}
	if err := unix.Access(path, unix.R_OK); err != nil {
		return fmt.Errorf("job store %s is not readable by this process: %v", path, err)
	}
	return nil
}

type sqliteSource struct {
	path string // absolute
	log  *slog.Logger

	modeMu   sync.Mutex
	lastMode string
}

func openSQLite(path string, allowOthers bool, log *slog.Logger) (*sqliteSource, error) {
	if path == "" {
		return nil, errors.New("job store: JOB_STORE_PATH is empty")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := checkSQLiteFile(abs, allowOthers); err != nil {
		return nil, err
	}
	return &sqliteSource{path: abs, log: log}, nil
}

func (s *sqliteSource) describe() string { return "sqlite:" + s.path }

const retryDelay = 50 * time.Millisecond

// view runs fn in one read transaction on a connection opened for it.
// Errors other than a *DecodeError or *LimitError come back as an
// *UnavailableError; a cancelled context as ctx.Err(). The read runs
// detached from ctx (sqliteread.Detached; the reader's statements use the
// detached context, whatever context they are passed): a cancelled request
// returns at once, its read ends within its bound, and what fn wrote is read
// only after a nil error.
func (s *sqliteSource) view(ctx context.Context, fn func(reader) error) error {
	if err := sqliteread.Detached(ctx, func(dctx context.Context) error { return s.viewDetached(dctx, fn) }); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	return nil
}

func (s *sqliteSource) viewDetached(ctx context.Context, fn func(reader) error) error {
	opening, err := s.viewOnce(ctx, fn)
	if err != nil && opening && ctx.Err() == nil {
		// One bounded retry of a transient open error (Python creating or
		// deleting the -wal/-shm at the same instant, a recovery lock).
		t := time.NewTimer(retryDelay)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
		opening, err = s.viewOnce(ctx, fn)
	}
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var de *DecodeError
	var le *LimitError
	if errors.As(err, &de) || errors.As(err, &le) {
		return err
	}
	if opening {
		err = s.openErr(err)
	}
	return unavailable(s.describe(), err)
}

func (s *sqliteSource) viewOnce(ctx context.Context, fn func(reader) error) (opening bool, err error) {
	db, err := sqliteread.OpenDB(s.path, sqliteDSN(s.path))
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
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return true, err
	}
	defer tx.Rollback() // a read transaction: nothing to commit
	var mode string
	if err := tx.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return true, err
	}
	s.noteMode(mode)
	if err := s.checkShape(ctx, tx); err != nil {
		return false, err
	}
	return false, fn(sqlReader{tx: tx, ctx: ctx})
}

func (s *sqliteSource) noteMode(mode string) {
	s.modeMu.Lock()
	defer s.modeMu.Unlock()
	if mode == s.lastMode {
		return
	}
	if mode != "wal" {
		s.log.Warn("job store: journal mode is not WAL; reads may wait on the Python writer "+
			"(Go never changes the mode)", "path", s.path, "journal_mode", mode)
	} else {
		s.log.Info("job store read-only", "path", s.path, "journal_mode", mode)
	}
	s.lastMode = mode
}

// checkShape: jobs and job_items are real tables (not views) carrying every
// column read. Run on every read: the file may have been replaced.
func (s *sqliteSource) checkShape(ctx context.Context, tx *sql.Tx) error {
	for _, t := range []struct {
		name string
		cols []string
	}{{"jobs", jobColumns}, {"job_items", itemColumns}} {
		var kind string
		err := tx.QueryRowContext(ctx, "SELECT type FROM sqlite_master WHERE name = ?", t.name).Scan(&kind)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if kind != "" && kind != "table" {
			return &SchemaError{Where: s.path, Table: t.name, NotTable: kind}
		}
		have := map[string]bool{}
		rows, err := tx.QueryContext(ctx, "SELECT name FROM pragma_table_info(?)", t.name)
		if err != nil {
			return err
		}
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				rows.Close()
				return err
			}
			have[name] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if err := checkColumns(s.path, t.name, t.cols, have); err != nil {
			return err
		}
	}
	return nil
}

// openErr explains an open failure; the case mode=ro cannot serve is a
// directory this process cannot write with no -shm in it.
func (s *sqliteSource) openErr(err error) error {
	// The -shm is beside the file the path reaches, not beside a link to it.
	target, _ := sqliteread.Canonical(s.path)
	dir := filepath.Dir(target)
	var se *sqlite.Error
	code := 0
	if errors.As(err, &se) {
		code = se.Code()
	}
	const cantOpen, readonlyDirectory = 14, 1544
	if (code&0xff == cantOpen || code == readonlyDirectory) && unix.Access(dir, unix.W_OK|unix.X_OK) != nil {
		return fmt.Errorf("cannot open read-only: directory %s is not writable by this process "+
			"and SQLite must create %s-shm there to read a WAL database. Run the Go API as the "+
			"account that owns the job store (plan 4.4 point 5) or make the directory writable "+
			"by it; the Go API never falls back to a read-write or immutable open (%v)",
			dir, filepath.Base(target), err)
	}
	return err
}

// The statements are Python's (jobstore.py _get_sync 558-567,
// _list_jobs_sync 591-601, _item_counts_sync 650-656), column for column.
var (
	selectCols   = strings.Join(jobColumns, ", ")
	getJobSQL    = "SELECT " + selectCols + " FROM jobs WHERE job_id = ?"
	listJobsSQL  = "SELECT " + selectCols + " FROM jobs ORDER BY rowid DESC LIMIT ?"
	itemCountSQL = "SELECT status, COUNT(*) FROM job_items WHERE job_id = ? GROUP BY status"
)

// sqlReader runs its statements on ctx, the read's own (detached) context,
// not on the one a caller passes (see view).
type sqlReader struct {
	tx  *sql.Tx
	ctx context.Context
}

func scanRow(sc interface{ Scan(...any) error }) (row, error) {
	vals := make(row, len(jobColumns))
	ptrs := make([]any, len(vals))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if err := sc.Scan(ptrs...); err != nil {
		return nil, err
	}
	return vals, nil
}

func (r sqlReader) job(_ context.Context, id string) (row, error) {
	raw, err := scanRow(r.tx.QueryRowContext(r.ctx, getJobSQL, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return raw, err
}

func (r sqlReader) jobs(_ context.Context, limit int) ([]row, error) {
	rows, err := r.tx.QueryContext(r.ctx, listJobsSQL, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []row
	for rows.Next() {
		raw, err := scanRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, raw)
	}
	return out, rows.Err()
}

func (r sqlReader) counts(_ context.Context, id string) (ItemCounts, error) {
	var c ItemCounts
	rows, err := r.tx.QueryContext(r.ctx, itemCountSQL, id)
	if err != nil {
		return c, err
	}
	defer rows.Close()
	for rows.Next() {
		var status sql.NullString // NOT NULL in every DDL; a NULL counts in Other[""]
		var n int
		if err := rows.Scan(&status, &n); err != nil {
			return c, err
		}
		c.add(status.String, n)
	}
	return c, rows.Err()
}
