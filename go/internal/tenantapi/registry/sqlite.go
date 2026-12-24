package registry

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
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
// operation too), and no SQLite connection of Go keeps the old inode, its
// -wal or its -shm open. (The change token keeps two read-only descriptors,
// on the -wal and the -shm beside the file the path reaches now: token.go,
// "Which files" and "What is opened".) The path may be or contain a symbolic
// link: every read and every token sample resolves it anew, so a link that
// is re-pointed is followed on the next call like a rename.
// A read-only close never checkpoints, so opening per refresh does not
// change the files either.
//
// A restore must remove (or replace together) the old -wal and -shm. SQLite
// cannot tell which database a -wal belongs to: a stale -wal left beside a
// renamed-in database is replayed over it, by Python (which then checkpoints
// it INTO the new file) and by Go alike. Go cannot detect that; it only
// guarantees it holds none of those files open
// (TestSQLiteFollowsRenamedFile).
type sqliteSource struct {
	file  *sqliteread.File
	probe *walProbe
	log   *slog.Logger

	mu   sync.Mutex // serialises loads
	warn sync.Once
	// rows are the raw column values of the last successful read and the
	// entries decoded from them, by id: a row whose values are unchanged is
	// not decoded again (decoding is half the cost of a refresh). Entries
	// are read-only, so sharing one between snapshots is safe.
	rows map[string]decodedRow
}

type decodedRow struct {
	vals  []any
	entry Entry
}

// sameValues compares two scanned rows value by value.
func sameValues(a, b []any) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		switch x := a[i].(type) {
		case nil:
			if b[i] != nil {
				return false
			}
		case string:
			if y, ok := b[i].(string); !ok || x != y {
				return false
			}
		case int64:
			if y, ok := b[i].(int64); !ok || x != y {
				return false
			}
		case []byte:
			if y, ok := b[i].([]byte); !ok || !bytes.Equal(x, y) {
				return false
			}
		default:
			if !reflect.DeepEqual(a[i], b[i]) {
				return false
			}
		}
	}
	return true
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
	return &sqliteSource{file: f, probe: newWALProbe(f.Path(), log), log: log}, nil
}

func (s *sqliteSource) Describe() string { return "sqlite:" + s.file.Path() }

// Token is the token of token.go: the database file and the -wal (stat),
// the -wal header and the wal-index header. PRAGMA data_version would need
// a held connection, which this reader must not have.
func (s *sqliteSource) Token(context.Context) (string, bool, error) {
	return s.probe.token()
}

func (s *sqliteSource) gateStats(st *Stats) {
	gs := s.probe.family().Stats()
	st.GateFull, st.GateFullSamples = s.probe.full.Load(), s.probe.fullSamples.Load()
	st.GateConns, st.GateRetired, st.GateOpen, st.GateDeferred = gs.Conns, gs.Retired, gs.Open, gs.Deferred
}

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
	entries, seen, err := scanEntries(ctx, path, func(ctx context.Context) (rowIter, error) {
		r, err := tx.QueryContext(ctx, selectSQL)
		if err != nil {
			return nil, err
		}
		return sqlRows{r}, nil
	}, s.log, &s.warn, s.rows)
	if err == nil {
		s.rows = seen
	}
	return entries, err
}

func (s *sqliteSource) Close() error {
	err := s.file.Close()
	// The probe's descriptors go to the descriptor gate, which closes them
	// when no SQLite connection of this process is open on the registry.
	s.probe.close()
	return err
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
// row is dropped (warned once per source, like _live_rows). known holds the
// rows of the previous read (nil = none): a row with the same values reuses
// its entry. seen is the same for this read.
func scanEntries(ctx context.Context, where string, query func(context.Context) (rowIter, error),
	log *slog.Logger, warnOnce *sync.Once, known map[string]decodedRow) ([]Entry, map[string]decodedRow, error) {
	rows, err := query(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	warn := func(msg string) { log.Warn(msg, "registry", where) }
	var out []Entry
	seen := make(map[string]decodedRow, len(known))
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			return nil, nil, err
		}
		id, _ := sqlValue(vals[0]).(string)
		if id == ReservedID {
			warnOnce.Do(func() { warnLegacyDefault(log, where) })
			continue
		}
		if prev, ok := known[id]; ok && sameValues(prev.vals, vals) {
			out = append(out, prev.entry)
			seen[id] = prev
			continue
		}
		e, err := entryFromSQL(vals, warn)
		if err != nil {
			return nil, nil, fmt.Errorf("collection registry %s: %w", where, err)
		}
		out = append(out, e)
		seen[id] = decodedRow{vals: vals, entry: e}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return out, seen, nil
}

func warnLegacyDefault(log *slog.Logger, where string) {
	log.Warn("collection registry: ignoring a legacy 'default' row; that id names the "+
		"POINTER a request resolves through when it omits 'collection', not a collection "+
		"(#276); the Python API removes it on its next write", "registry", where)
}
