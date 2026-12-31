package aclstore

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	_ "modernc.org/sqlite"
)

// exerciseAll runs every lookup once and returns the first error.
func exerciseAll(ctx context.Context, s Reader) []error {
	var errs []error
	_, _, err := s.OwnerOf(ctx, "c-alpha")
	errs = append(errs, err)
	_, err = s.OwnersOf(ctx, []string{"c-alpha", "c-beta"})
	errs = append(errs, err)
	_, err = s.SharesFor(ctx, "c-alpha", false)
	errs = append(errs, err)
	_, err = s.SharesFor(ctx, "c-alpha", true)
	errs = append(errs, err)
	_, err = s.GrantsForSubject(ctx, "bvbrc:bob")
	errs = append(errs, err)
	_, _, err = s.User(ctx, "svc-off")
	errs = append(errs, err)
	_, err = s.ServiceAccountDisabled(ctx, "svc-off")
	errs = append(errs, err)
	_, err = s.StoredRoleIsAdmin(ctx, "bvbrc:carol")
	errs = append(errs, err)
	return errs
}

// assertAllFailClosed: every lookup errors with ErrUnavailable and returns
// zero values.
func assertAllFailClosed(t *testing.T, s Reader, why string) {
	t.Helper()
	ctx := context.Background()
	o, f, err := s.OwnerOf(ctx, "c-alpha")
	mustUnavailable(t, why+": owner_of", err)
	if o != "" || f {
		t.Errorf("%s: owner_of returned %q/%v with its error", why, o, f)
	}
	m, err := s.OwnersOf(ctx, []string{"c-alpha"})
	mustUnavailable(t, why+": owners_of", err)
	if m != nil {
		t.Errorf("%s: owners_of returned %v with its error", why, m)
	}
	sh, err := s.SharesFor(ctx, "c-alpha", true)
	mustUnavailable(t, why+": shares_for", err)
	if sh != nil {
		t.Errorf("%s: shares_for returned rows with its error", why)
	}
	g, err := s.GrantsForSubject(ctx, "bvbrc:bob")
	mustUnavailable(t, why+": grants_for_subject", err)
	if g != nil {
		t.Errorf("%s: grants_for_subject returned rows with its error", why)
	}
	u, f, err := s.User(ctx, "svc-off")
	mustUnavailable(t, why+": get", err)
	if f || u != (User{}) {
		t.Errorf("%s: get returned a user with its error", why)
	}
	d, err := s.ServiceAccountDisabled(ctx, "svc-off")
	mustUnavailable(t, why+": service_account_disabled", err)
	if !d {
		// Fail closed even for a caller that drops the error.
		t.Errorf("%s: disabled=false with an error", why)
	}
	a, err := s.StoredRoleIsAdmin(ctx, "bvbrc:carol")
	mustUnavailable(t, why+": stored_role_is_admin", err)
	if a {
		t.Errorf("%s: admin=true with an error", why)
	}
}

// TestSQLiteReadsLeaveFilesIdentical: on the wal-pending image (rows only in
// the -wal of a crashed Python writer), Open + every lookup, several times +
// Close leave the database and the -wal byte-identical, and the WAL-only
// rows are seen. On a checkpointed file the database stays identical too.
func TestSQLiteReadsLeaveFilesIdentical(t *testing.T) {
	ctx := context.Background()
	for label, dir := range fixtureDirs(t) {
		t.Run(label, func(t *testing.T) {
			tmp := copyFixture(t, dir, "acl_wal_pending.db", "acl_wal_pending.db-wal")
			path := filepath.Join(tmp, "acl_wal_pending.db")
			db, wal := hashFile(t, path), hashFile(t, path+"-wal")
			if wal == "" {
				t.Fatal("fixture has no -wal")
			}
			s := openSQLiteStore(t, path)
			for i := 0; i < 5; i++ {
				for _, err := range exerciseAll(ctx, s) {
					if err != nil {
						t.Fatal(err)
					}
				}
			}
			if dis, err := s.ServiceAccountDisabled(ctx, "svc-late"); err != nil || !dis {
				t.Errorf("WAL-only disabled service account not seen: %v %v", dis, err)
			}
			if o, _, _ := s.OwnerOf(ctx, "c-two"); o != "bvbrc:bob" {
				t.Errorf("WAL-only owner row not seen: %q", o)
			}
			s.Close()
			if hashFile(t, path) != db {
				t.Error("the database file changed")
			}
			if hashFile(t, path+"-wal") != wal {
				t.Error("the -wal changed or was removed")
			}
			ents, _ := os.ReadDir(tmp)
			for _, e := range ents {
				switch e.Name() {
				case "acl_wal_pending.db", "acl_wal_pending.db-wal", "acl_wal_pending.db-shm":
				default:
					t.Errorf("the reader created %s", e.Name())
				}
			}

			tmp = copyFixture(t, dir, "acl_main.db")
			path = filepath.Join(tmp, "acl_main.db")
			db = hashFile(t, path)
			s = openSQLiteStore(t, path)
			for _, err := range exerciseAll(ctx, s) {
				if err != nil {
					t.Fatal(err)
				}
			}
			s.Close()
			if hashFile(t, path) != db {
				t.Error("acl_main.db changed")
			}
			if w := hashFile(t, path+"-wal"); w != "" && w != hashOfEmpty {
				t.Error("a non-empty -wal appeared beside a checkpointed database")
			}
		})
	}
}

const hashOfEmpty = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

func TestMissingFileIsNotCreated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "acl.db")
	_, err := Open(context.Background(), Config{Backend: "sqlite", SQLitePath: path, Logger: quietLog()})
	mustUnavailable(t, "open absent", err)
	if !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("message: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Error("Open created the database file")
	}
	_, err = Open(context.Background(), Config{Backend: "sqlite", Logger: quietLog()})
	mustUnavailable(t, "empty path", err)
}

// TestFileVanishesOrIsReplaced: the shape is checked on every read, so a
// file removed or renamed over after Open is never answered from as if it
// were empty.
func TestFileVanishesOrIsReplaced(t *testing.T) {
	tmp := copyFixture(t, committedFixtures, "acl_main.db")
	path := filepath.Join(tmp, "acl_main.db")
	s := openSQLiteStore(t, path)
	if g, err := s.GrantsForSubject(context.Background(), "bvbrc:bob"); err != nil || len(g) == 0 {
		t.Fatalf("baseline: %v %v", g, err)
	}
	// Replaced by a SQLite file that is not an ACL database.
	other := filepath.Join(tmp, "other.db")
	mkDB(t, other, "CREATE TABLE something_else (x INTEGER)")
	if err := os.Rename(other, path); err != nil {
		t.Fatal(err)
	}
	os.Remove(path + "-wal")
	os.Remove(path + "-shm")
	assertAllFailClosed(t, s, "replaced by a non-ACL file")
	os.Remove(path)
	assertAllFailClosed(t, s, "removed")
	// Garbage bytes.
	if err := os.WriteFile(path, []byte(strings.Repeat("not a database ", 512)), 0o644); err != nil {
		t.Fatal(err)
	}
	assertAllFailClosed(t, s, "not a database")
	if _, err := Open(context.Background(), Config{Backend: "sqlite", SQLitePath: path, Logger: quietLog()}); err == nil {
		t.Error("Open accepted a corrupt file")
	}
	s.Close()
	tmp2 := copyFixture(t, committedFixtures, "acl_main.db")
	s2 := openSQLiteStore(t, filepath.Join(tmp2, "acl_main.db"))
	s2.Close()
	assertAllFailClosed(t, s2, "closed")
}

// mkDB creates a SQLite database with a READ-WRITE connection, in a test
// temp directory only.
func mkDB(t *testing.T, path string, stmts ...string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

// TestWrongShapeRefused: absent tables, a view in place of a table, and a
// missing column are startup refusals naming what is wrong.
func TestWrongShapeRefused(t *testing.T) {
	cases := []struct {
		name  string
		stmts []string
		want  []string
	}{
		{"not an ACL db", nil, []string{"no group_members, groups, shares, users table"}},
		{"role column dropped", []string{"ALTER TABLE users DROP COLUMN role"}, []string{"users lacks role"}},
		{"grant_option dropped", []string{"ALTER TABLE shares DROP COLUMN grant_option"}, []string{"shares lacks grant_option"}},
		{"groups table renamed", []string{"ALTER TABLE groups RENAME TO groups_old"}, []string{"no groups table"}},
		{"shares is a view", []string{"ALTER TABLE shares RENAME TO shares_t",
			"CREATE VIEW shares AS SELECT * FROM shares_t"}, []string{"`shares` is a view, not a table"}},
		{"members lack removed_at", []string{"ALTER TABLE group_members DROP COLUMN removed_at"},
			[]string{"group_members lacks removed_at"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var path string
			if c.stmts == nil {
				path = filepath.Join(t.TempDir(), "x.db")
				mkDB(t, path, "CREATE TABLE something_else (x INTEGER)")
			} else {
				tmp := copyFixture(t, committedFixtures, "acl_main.db")
				path = filepath.Join(tmp, "acl_main.db")
				// Drop the partial indexes first where they name a column dropped.
				mkDB(t, path, append([]string{"DROP INDEX IF EXISTS group_members_active",
					"DROP INDEX IF EXISTS shares_active", "DROP INDEX IF EXISTS shares_active_owner",
					"DROP INDEX IF EXISTS shares_active_owned_by"}, c.stmts...)...)
			}
			_, err := Open(context.Background(), Config{Backend: "sqlite", SQLitePath: path, Logger: quietLog()})
			mustUnavailable(t, "open", err)
			var se *SchemaError
			if !errors.As(err, &se) {
				t.Fatalf("want a SchemaError, got %T %v", err, err)
			}
			for _, w := range c.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("message lacks %q: %v", w, err)
				}
			}
		})
	}
}

// permissiveDDL builds the four tables with the contract's column names and
// NO constraints, so a test can store values Python's DDL would refuse.
var permissiveDDL = []string{
	"CREATE TABLE shares (id, collection_id, grantee_type, grantee_id, permission, grant_option, " +
		"granted_by, granted_at, revoked_by, revoked_at)",
	"CREATE TABLE groups (id, name, owner_subject, built_in, created_at, deleted_by, deleted_at)",
	"CREATE TABLE group_members (id, group_id, subject, added_by, added_at, removed_by, removed_at)",
	"CREATE TABLE users (subject, issuer, email, display_name, provisional, first_seen_at, " +
		"last_seen_at, kind, created_by, purpose, disabled, disabled_by, disabled_at, enabled_by, " +
		"enabled_at, role, role_set_by, role_set_at)",
}

const goodShare = "('s1', 'c-alpha', 'user', 'bvbrc:bob', 'read', 0, 'x', '2026', '', '')"
const goodUserVals = "'svc-off', '', '', '', 0, '', '', 'service', '', '', 1, '', '', '', '', '', '', ''"

// TestUndecodableRowsFailClosed: a NULL or wrongly typed value in any column
// read, and states the Python invariants forbid, are errors, never an
// answer. Several of these Python itself would answer (bool(None) is
// False; owner_of returns a NULL grantee as None); Go is stricter.
func TestUndecodableRowsFailClosed(t *testing.T) {
	ctx := context.Background()
	type check func(Reader) error
	grants := func(s Reader) error { _, err := s.GrantsForSubject(ctx, "bvbrc:bob"); return err }
	sharesFor := func(s Reader) error { _, err := s.SharesFor(ctx, "c-alpha", true); return err }
	owner := func(s Reader) error { _, _, err := s.OwnerOf(ctx, "c-alpha"); return err }
	owners := func(s Reader) error { _, err := s.OwnersOf(ctx, []string{"c-alpha"}); return err }
	disabled := func(s Reader) error { _, err := s.ServiceAccountDisabled(ctx, "svc-off"); return err }
	admin := func(s Reader) error { _, err := s.StoredRoleIsAdmin(ctx, "svc-off"); return err }
	cases := []struct {
		name   string
		rows   []string
		checks []check
		kind   any
	}{
		{"NULL grant_option", []string{"INSERT INTO shares VALUES ('s1','c-alpha','user','bvbrc:bob','read',NULL,'x','2026','','')"},
			[]check{grants, sharesFor}, &DecodeError{}},
		{"TEXT grant_option", []string{"INSERT INTO shares VALUES ('s1','c-alpha','user','bvbrc:bob','read','yes','x','2026','','')"},
			[]check{grants, sharesFor}, &DecodeError{}},
		{"NULL permission", []string{"INSERT INTO shares VALUES ('s1','c-alpha','user','bvbrc:bob',NULL,0,'x','2026','','')"},
			[]check{grants, sharesFor}, &DecodeError{}},
		{"INTEGER granted_by", []string{"INSERT INTO shares VALUES ('s1','c-alpha','user','bvbrc:bob','read',0,7,'2026','','')"},
			[]check{grants}, &DecodeError{}},
		{"NULL owner grantee", []string{"INSERT INTO shares VALUES ('s1','c-alpha','user',NULL,'owner',0,'x','2026','','')"},
			[]check{owner, owners, sharesFor}, &DecodeError{}},
		{"two active owners", []string{
			"INSERT INTO shares VALUES ('s1','c-alpha','user','bvbrc:bob','owner',0,'x','2026','','')",
			"INSERT INTO shares VALUES ('s2','c-alpha','user','bvbrc:eve','owner',0,'x','2026','','')"},
			[]check{owner, owners}, &IntegrityError{}},
		{"invalid UTF-8 owner grantee", []string{"INSERT INTO shares VALUES ('s1','c-alpha','user',CAST(x'ff41' AS TEXT),'owner',0,'x','2026','','')"},
			[]check{owner, owners}, &DecodeError{}},
		{"invalid UTF-8 user email", []string{"INSERT INTO users VALUES ('svc-off',CAST(x'ff' AS TEXT),'','',0,'','','service','','',0,'','','','','','','')"},
			[]check{disabled}, &DecodeError{}},
		{"NULL disabled", []string{"INSERT INTO users VALUES ('svc-off','','','',0,'','','service','','',NULL,'','','','','','','')"},
			[]check{disabled, admin}, &DecodeError{}},
		{"TEXT disabled", []string{"INSERT INTO users VALUES ('svc-off','','','',0,'','','service','','','no','','','','','','','')"},
			[]check{disabled, admin}, &DecodeError{}},
		{"NULL kind", []string{"INSERT INTO users VALUES ('svc-off','','','',0,'','',NULL,'','',1,'','','','','','','')"},
			[]check{disabled, admin}, &DecodeError{}},
		{"NULL role", []string{"INSERT INTO users VALUES ('svc-off','','','',0,'','','service','','',1,'','','','',NULL,'','')"},
			[]check{admin, disabled}, &DecodeError{}},
		{"BLOB email", []string{"INSERT INTO users VALUES ('svc-off','',X'00','',0,'','','service','','',1,'','','','','','','')"},
			[]check{disabled, admin}, &DecodeError{}},
		{"REAL provisional", []string{"INSERT INTO users VALUES ('svc-off','','','',0.5,'','','service','','',1,'','','','','','','')"},
			[]check{disabled, admin}, &DecodeError{}},
		{"two users rows", []string{"INSERT INTO users VALUES (" + goodUserVals + ")",
			"INSERT INTO users VALUES (" + goodUserVals + ")"}, []check{disabled, admin}, &IntegrityError{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "acl.db")
			mkDB(t, path, append(append([]string{}, permissiveDDL...), c.rows...)...)
			s := openSQLiteStore(t, path)
			for i, chk := range c.checks {
				err := chk(s)
				if err == nil {
					t.Fatalf("check %d answered from an undecodable row", i)
				}
				mustUnavailable(t, c.name, err)
				switch c.kind.(type) {
				case *DecodeError:
					var de *DecodeError
					if !errors.As(err, &de) {
						t.Errorf("check %d: want DecodeError, got %v", i, err)
					}
				case *IntegrityError:
					var ie *IntegrityError
					if !errors.As(err, &ie) {
						t.Errorf("check %d: want IntegrityError, got %v", i, err)
					}
				}
			}
		})
	}
	// The control: the same permissive tables with well-typed rows answer.
	path := filepath.Join(t.TempDir(), "acl.db")
	mkDB(t, path, append(append([]string{}, permissiveDDL...),
		"INSERT INTO shares VALUES "+goodShare, "INSERT INTO users VALUES ("+goodUserVals+")")...)
	s := openSQLiteStore(t, path)
	if g, err := s.GrantsForSubject(ctx, "bvbrc:bob"); err != nil || len(g) != 1 {
		t.Errorf("control grants: %v %v", g, err)
	}
	if d, err := s.ServiceAccountDisabled(ctx, "svc-off"); err != nil || !d {
		t.Errorf("control disabled: %v %v", d, err)
	}
}

func TestBackends(t *testing.T) {
	ctx := context.Background()
	if _, err := Open(ctx, Config{Backend: "postgres", Logger: quietLog()}); err == nil ||
		!strings.Contains(err.Error(), "not supported in this build") {
		t.Errorf("postgres: want a not-supported startup error, got %v", err)
	}
	if _, err := Open(ctx, Config{Backend: "MEMORY", RequireDurable: true, Logger: quietLog()}); err == nil ||
		!strings.Contains(err.Error(), "REQUIRE_DURABLE_BACKENDS") {
		t.Errorf("memory under require-durable: %v", err)
	}
	if _, err := Open(ctx, Config{Backend: "bogus", Logger: quietLog()}); err == nil {
		t.Error("unknown backend accepted")
	}
	s, err := Open(ctx, Config{Logger: quietLog()}) // "" = memory, Python's default
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range exerciseAll(ctx, s) {
		if e != nil {
			t.Fatal(e)
		}
	}
	if g, _ := s.GrantsForSubject(ctx, "x"); g == nil || len(g) != 0 {
		t.Errorf("empty memory store grants: %#v", g)
	}
}

// TestWritesNotEnabled: UpsertSeen is defined and refuses, on every
// backend, without touching the file; its error is not ErrUnavailable.
func TestWritesNotEnabled(t *testing.T) {
	tmp := copyFixture(t, committedFixtures, "acl_main.db")
	path := filepath.Join(tmp, "acl_main.db")
	before := hashFile(t, path)
	for _, s := range []Store{openSQLiteStore(t, path), NewMemory(MemoryData{})} {
		err := s.UpsertSeen(context.Background(), "bvbrc:alice", "bvbrc", "a@x", "A")
		if !errors.Is(err, ErrWritesNotEnabled) || errors.Is(err, ErrUnavailable) {
			t.Errorf("%s: UpsertSeen = %v", s.Describe(), err)
		}
	}
	if hashFile(t, path) != before {
		t.Error("UpsertSeen changed the file")
	}
}

// TestConcurrentReads: lookups on one store from many goroutines (run with
// -race); each opens its own connection.
func TestConcurrentReads(t *testing.T) {
	tmp := copyFixture(t, committedFixtures, "acl_main.db")
	s := openSQLiteStore(t, filepath.Join(tmp, "acl_main.db"))
	var wg sync.WaitGroup
	errc := make(chan error, 64)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				for _, err := range exerciseAll(context.Background(), s) {
					if err != nil {
						errc <- err
						return
					}
				}
			}
		}()
	}
	wg.Wait()
	close(errc)
	for err := range errc {
		t.Error(err)
	}
}
