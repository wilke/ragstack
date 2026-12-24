package registry

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// pgSource reads the postgres backend (PostgresCollectionStore,
// collection_store.py:1914-2152) through pgx (plan 2.3, Q1). Each tenant has
// its own database and unqualified table names, so the table is
// `collections` in the connection's current schema. Every session is opened
// with default_transaction_read_only=on: the server itself refuses any write
// from this pool. The pool is small (4) and runs plain SELECTs.
type pgSource struct {
	pool  *pgxpool.Pool
	where string
	log   *slog.Logger
	warn  sync.Once
}

// normalizeDSN is collection_store.py _normalize_dsn: strip SQLAlchemy-style
// driver suffixes.
func normalizeDSN(dsn string) string {
	for _, m := range []string{"+asyncpg", "+psycopg2", "+psycopg"} {
		dsn = strings.ReplaceAll(dsn, m, "")
	}
	return dsn
}

func openPostgres(ctx context.Context, dsn string, log *slog.Logger) (*pgSource, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, fmt.Errorf("COLLECTION_STORE_DSN and POSTGRES_DSN are both empty")
	}
	cfg, err := pgxpool.ParseConfig(normalizeDSN(dsn))
	if err != nil {
		// pgx's parse errors can quote the DSN, password included: say only what failed.
		return nil, fmt.Errorf("collection registry: the postgres DSN does not parse")
	}
	cfg.MaxConns = 4
	cfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	cfg.ConnConfig.RuntimeParams["application_name"] = "ragstack-go-registry"
	where := fmt.Sprintf("postgres://%s:%d/%s", cfg.ConnConfig.Host, cfg.ConnConfig.Port,
		cfg.ConnConfig.Database)
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("collection registry %s: %w", where, err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("collection registry %s: %w", where, err)
	}
	return &pgSource{pool: pool, where: where, log: log}, nil
}

func (s *pgSource) Describe() string { return s.where }

// Token is always "": the plan's max(updated_at), count(*) misses every
// lifecycle write (set_state, append_version, archive_pending, the access
// flush and the vector_datatype backfill leave updated_at alone), so the
// Store re-reads the table on each check and swaps only when it changed.
func (s *pgSource) Token(context.Context) (string, error) { return "", nil }

func (s *pgSource) Load(ctx context.Context) ([]Entry, error) {
	have := map[string]bool{}
	rows, err := s.pool.Query(ctx, "SELECT column_name FROM information_schema.columns "+
		"WHERE table_schema = current_schema() AND table_name = 'collections'")
	if err != nil {
		return nil, fmt.Errorf("collection registry %s: %w", s.where, err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("collection registry %s: %w", s.where, err)
	}
	for _, n := range names {
		have[n] = true
	}
	if err := checkColumns(s.where, have); err != nil {
		return nil, err
	}
	return scanEntries(ctx, s.where, func(ctx context.Context) (rowIter, error) {
		r, err := s.pool.Query(ctx, selectSQL)
		if err != nil {
			return nil, err
		}
		return pgRows{r}, nil
	}, s.log, &s.warn)
}

type pgRows struct{ pgx.Rows }

func (r pgRows) Close() { r.Rows.Close() }

func (s *pgSource) Close() error {
	s.pool.Close()
	return nil
}
