package sqliteread

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDSN(t *testing.T) {
	got := DSN("/a b/c?d#e%f.db")
	want := "file:/a b/c%3fd%23e%25f.db?mode=ro&_pragma=busy_timeout(10000)&_pragma=query_only(1)"
	if got != want {
		t.Errorf("dsn %q", got)
	}
}

func TestReadAndShapes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.db")
	rw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"PRAGMA journal_mode=WAL", "CREATE TABLE a (x, y)", "CREATE VIEW v AS SELECT x FROM a",
		"INSERT INTO a VALUES (1, 2)"} {
		if _, err := rw.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	rw.Close()
	f, err := Open("test db", path, false, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	err = f.Read(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		sh, err := TableShapes(ctx, tx, "a", "v", "missing", "A")
		if err != nil {
			return err
		}
		if sh["a"].Type != "table" || !sh["a"].Columns["x"] || !sh["a"].Columns["y"] || len(sh["a"].Columns) != 2 {
			t.Errorf("a: %+v", sh["a"])
		}
		if sh["v"].Type != "view" {
			t.Errorf("v: %+v", sh["v"])
		}
		if sh["missing"].Type != "" || sh["A"].Type != "" {
			t.Errorf("absent / other spelling: %+v %+v", sh["missing"], sh["A"])
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO a VALUES (3, 4)"); err == nil {
			t.Error("a write succeeded on the read transaction")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sentinel := errors.New("from fn")
	if err := f.Read(context.Background(), func(context.Context, *sql.Tx) error { return sentinel }); !errors.Is(err, sentinel) {
		t.Errorf("fn error not returned as is: %v", err)
	}
	f.Close()
	if err := f.Read(context.Background(), func(context.Context, *sql.Tx) error { return nil }); !errors.Is(err, ErrClosed) {
		t.Errorf("after Close: %v", err)
	}
	absent := filepath.Join(t.TempDir(), "none.db")
	if _, err := Open("test db", absent, false, nil); err == nil ||
		!strings.Contains(err.Error(), "test db") || !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("absent: %v", err)
	}
	if _, err := os.Stat(absent); err == nil {
		t.Error("Open created the file")
	}
}
