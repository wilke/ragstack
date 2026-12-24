package registry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/ragstack/ragstack/internal/tenantapi/sqliteread"
)

// sqliteDSN is the reader's DSN (sqliteread.DSN: mode=ro, query_only,
// busy_timeout; see there for why each option is what it is).
func sqliteDSN(abs string) string { return sqliteread.DSN(abs) }

// sqliteSource reads through a sqliteread.File, which holds NO connection
// between refreshes: every Load opens the file the path names now, reads it
// in one transaction and closes it. So a restore that renames another
// database over the path is followed on the next refresh (Python opens per
// operation too), and Go never keeps the old inode, its -wal or its -shm
// open. A read-only close never checkpoints, so opening per refresh does not
// change the files either.
//
// A restore must remove (or replace together) the old -wal and -shm. SQLite
// cannot tell which database a -wal belongs to: a stale -wal left beside a
// renamed-in database is replayed over it, by Python (which then checkpoints
// it INTO the new file) and by Go alike. Go cannot detect that; it only
// guarantees it holds none of those files open
// (TestSQLiteFollowsRenamedFile).
type sqliteSource struct {
	file *sqliteread.File
	log  *slog.Logger

	mu   sync.Mutex // serialises loads
	warn sync.Once
}

const registryWhat = "collection registry"

func openSQLite(_ context.Context, path string, allowOthers bool, log *slog.Logger) (*sqliteSource, error) {
	if path == "" {
		return nil, errors.New("COLLECTION_STORE_PATH is empty")
	}
	f, err := sqliteread.Open(registryWhat, path, allowOthers, log)
	if err != nil {
		return nil, err
	}
	return &sqliteSource{file: f, log: log}, nil
}

func (s *sqliteSource) Describe() string { return "sqlite:" + s.file.Path() }

// Token is "": there is no cheap change token without a long-lived
// connection (PRAGMA data_version is per connection, and the file's
// size/mtime miss same-size WAL rewrites), so the Store reads the whole
// registry on each check and publishes only when it changed. The registry
// is small and the read is one SELECT.
func (s *sqliteSource) Token(context.Context) (string, error) { return "", nil }

func (s *sqliteSource) Load(ctx context.Context) ([]Entry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var entries []Entry
	err := s.file.Read(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		entries, err = s.readTx(ctx, tx)
		return err
	})
	if errors.Is(err, sqliteread.ErrClosed) {
		return nil, errors.New("registry closed")
	}
	return entries, err
}

// CheckSQLiteShape is the reader's shape check, for any transaction on the
// registry file: `collections` must be a real table (not a view) carrying
// every column this package reads. where names the file in the error (a
// *SchemaError). The lifecycle writer (step P11) runs it before its one
// UPDATE, so Go never writes a table whose shape it does not know.
func CheckSQLiteShape(ctx context.Context, tx *sql.Tx, where string) error {
	shapes, err := sqliteread.TableShapes(ctx, tx, "collections")
	if err != nil {
		return err
	}
	sh := shapes["collections"]
	if sh.Type != "" && sh.Type != "table" {
		return &SchemaError{Where: where, NotTable: sh.Type}
	}
	return checkColumns(where, sh.Columns)
}

// readTx runs inside one read transaction: the shape check (a real table,
// not a view, with every column read), then the one SELECT.
func (s *sqliteSource) readTx(ctx context.Context, tx *sql.Tx) ([]Entry, error) {
	path := s.file.Path()
	if err := CheckSQLiteShape(ctx, tx, path); err != nil {
		return nil, err
	}
	return scanEntries(ctx, path, func(ctx context.Context) (rowIter, error) {
		r, err := tx.QueryContext(ctx, selectSQL)
		if err != nil {
			return nil, err
		}
		return sqlRows{r}, nil
	}, s.log, &s.warn)
}

func (s *sqliteSource) Close() error { return s.file.Close() }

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
