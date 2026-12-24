package sqliteread

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// The identity of a database (gate.go, "What a database IS"): the third
// review's findings 1 and 2 as unit tests of the gate. The reproductions
// with a second process are in tenantapi/registry (identity_test.go).

// observe counts the raw closes and those made with a connection counted.
func observe(t *testing.T) (closes, unsafe *int) {
	t.Helper()
	closes, unsafe = new(int), new(int)
	prev := ObserveRawCloses(func(ev RawClose) {
		*closes++
		if ev.Conns != 0 {
			*unsafe++
		}
	})
	t.Cleanup(func() { ObserveRawCloses(prev) })
	return closes, unsafe
}

func used(t *testing.T, path, dsn string) *DB {
	t.Helper()
	db, err := OpenDB(path, dsn)
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow("SELECT count(*) FROM t").Scan(&n); err != nil {
		db.Close()
		t.Fatal(err)
	}
	return db
}

// TestEverySpellingIsOneFamily: a hard link, a relative path, "./", a
// symbolic link to the file and a symbolic link to its directory all reach
// one database, and the gate treats them as one: a connection opened
// through any spelling holds a descriptor opened through any other.
func TestEverySpellingIsOneFamily(t *testing.T) {
	path := walDB(t)
	dir := filepath.Dir(path)
	base := t.TempDir()
	hard := filepath.Join(dir, "hard.sqlite")
	if err := os.Link(path, hard); err != nil {
		t.Skipf("SKIPPED: no hard links here: %v", err)
	}
	fileLink := filepath.Join(base, "file-link.sqlite")
	dirLink := filepath.Join(base, "dir-link")
	if err := os.Symlink(path, fileLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, dirLink); err != nil {
		t.Fatal(err)
	}
	wd, _ := os.Getwd()
	rel, err := filepath.Rel(wd, path)
	if err != nil {
		t.Fatal(err)
	}
	spellings := map[string]string{
		"absolute":       path,
		"relative":       rel,
		"dot":            filepath.Dir(path) + "/./" + filepath.Base(path),
		"hard link":      hard,
		"link to file":   fileLink,
		"link to dir":    filepath.Join(dirLink, filepath.Base(path)),
		"link, relative": filepath.Join(dirLink, ".", filepath.Base(path)),
	}
	fam := FamilyOf(path)
	if fam.Ino() == 0 || fam.Key() != path {
		// t.TempDir() may itself be reached through a link.
		if canon, _ := filepath.EvalSymlinks(path); fam.Key() != canon {
			t.Fatalf("family of %s: key %q ino %d", path, fam.Key(), fam.Ino())
		}
	}
	for name, sp := range spellings {
		g, err := Resolve(sp)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !g.Same(fam) || g.Ino() != fam.Ino() || g.Dev() != fam.Dev() {
			t.Errorf("%s (%s): family %q/%d, want %q/%d", name, sp, g.Key(), g.Ino(), fam.Key(), fam.Ino())
		}
		if name != "hard link" && g.Key() != fam.Key() {
			t.Errorf("%s: canonical name %q, want %q", name, g.Key(), fam.Key())
		}
	}
	closes, unsafe := observe(t)
	for cname, csp := range spellings {
		for rname, rsp := range spellings {
			db := used(t, csp, "file:"+csp+"?mode=rw")
			rf := FamilyOf(rsp)
			// SQLite names the -shm after the first connection's name.
			r, err := rf.OpenRaw(FamilyOf(csp).Key() + "-shm")
			if err != nil {
				t.Fatalf("connection by %s, descriptor by %s: %v", cname, rname, err)
			}
			before := *closes
			Retire(r)
			if *closes != before {
				t.Errorf("connection by %s: a descriptor opened by %s was closed under it", cname, rname)
			}
			if st := rf.Stats(); st.Conns != 1 || st.Retired != 1 {
				t.Errorf("connection by %s, descriptor by %s: %+v", cname, rname, st)
			}
			db.Close()
			if *closes != before+1 {
				t.Errorf("connection by %s closed: the descriptor opened by %s still waits", cname, rname)
			}
		}
	}
	if *unsafe != 0 {
		t.Errorf("%d closes with a connection open", *unsafe)
	}
	if st := fam.Stats(); st.Conns != 0 || st.Open != 0 {
		t.Errorf("left over: %+v", st)
	}
}

// TestSwappedLinkIsAnotherFamily: a directory link re-pointed while the
// process runs. Whatever is opened after the swap, connection or raw
// descriptor, is identified by what the path reaches THEN.
func TestSwappedLinkIsAnotherFamily(t *testing.T) {
	v1, v2 := walDB(t), walDB(t)
	base := t.TempDir()
	cur := filepath.Join(base, "cur")
	point := func(target string) {
		t.Helper()
		os.Remove(cur + ".new")
		if err := os.Symlink(filepath.Dir(target), cur+".new"); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(cur+".new", cur); err != nil {
			t.Fatal(err)
		}
	}
	point(v1)
	path := filepath.Join(cur, filepath.Base(v1))
	closes, unsafe := observe(t)

	before := FamilyOf(path)
	old := used(t, path, "file:"+path+"?mode=rw") // a connection on v1
	point(v2)
	after := FamilyOf(path)
	if after.Same(before) || !after.Same(FamilyOf(v2)) || !before.Same(FamilyOf(v1)) {
		t.Fatalf("before %q, after %q", before.Key(), after.Key())
	}
	db := used(t, path, "file:"+path+"?mode=rw") // a connection on v2, same path string
	if a, b := before.Stats().Conns, after.Stats().Conns; a != 1 || b != 1 {
		t.Fatalf("connections: v1 %d, v2 %d, want 1 and 1", a, b)
	}
	r2, err := after.OpenRaw(after.Key() + "-shm")
	if err != nil {
		t.Fatal(err)
	}
	// A family resolved BEFORE the swap cannot be used for a file reached
	// after it: the open is refused and nothing is closed in place.
	if _, err := FamilyAt(filepath.Join(cur, filepath.Base(v1)), before.Dev(), before.Ino()).OpenRaw(
		filepath.Join(cur, filepath.Base(v1)) + "-shm"); !errors.Is(err, ErrMoved) {
		t.Fatalf("a descriptor through the stale identity: %v, want ErrMoved", err)
	}
	Retire(r2)
	if *closes != 0 {
		t.Fatalf("%d descriptors closed with both connections open", *closes)
	}
	old.Close() // v1's connection: v2's descriptor still waits
	if st := after.Stats(); st.Retired != 1 || *closes != 0 {
		t.Fatalf("after v1's connection closed: closes=%d %+v", *closes, st)
	}
	db.Close()
	if st := after.Stats(); st.Open != 0 || st.Conns != 0 || *closes != 1 {
		t.Fatalf("after v2's connection closed: closes=%d %+v", *closes, st)
	}
	if *unsafe != 0 {
		t.Errorf("%d closes with a connection open", *unsafe)
	}

	// Without openat2 the same stale open does reach v2's -shm; the
	// descriptor is then an orphan and waits for EVERY connection.
	noOpenat2.Store(true)
	defer noOpenat2.Store(false)
	other := used(t, v1, "file:"+v1+"?mode=rw") // unrelated to v2 by name and inode
	stale := FamilyAt(filepath.Join(cur, filepath.Base(v1)), before.Dev(), before.Ino())
	db2 := used(t, path, "file:"+path+"?mode=rw")
	if _, err := stale.OpenRaw(filepath.Join(cur, filepath.Base(v1)) + "-shm"); !errors.Is(err, ErrMoved) {
		t.Fatalf("without openat2: %v, want ErrMoved", err)
	}
	db2.Close()
	if *closes != 1 {
		t.Fatalf("an orphan was closed while a connection was open (closes=%d)", *closes)
	}
	other.Close()
	if *closes != 2 || *unsafe != 0 {
		t.Fatalf("the orphan after the last connection of the process: closes=%d unsafe=%d", *closes, *unsafe)
	}
}

// TestReplacedDatabaseKeepsTheOldFamilyCounted: the database file is
// replaced by rename while a connection is open (a restore). The path now
// reaches a new inode; the connection still has the old file and the old
// -shm. A descriptor opened beside the name afterwards must not be closed
// under that connection (it holds the name), and a descriptor of the OLD
// -shm, opened before, retires under the old family.
func TestReplacedDatabaseKeepsTheOldFamilyCounted(t *testing.T) {
	path, src := walDB(t), walDB(t)
	closes, unsafe := observe(t)
	db := used(t, path, "file:"+path+"?mode=rw")
	oldFam := FamilyOf(path)
	oldRaw, err := oldFam.OpenRaw(path + "-shm")
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(src) // not a family file of an open connection
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".new", b, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
	newFam := FamilyOf(path)
	if newFam.Ino() == oldFam.Ino() || newFam.Key() != oldFam.Key() || !newFam.Same(oldFam) {
		t.Fatalf("old %q/%d new %q/%d", oldFam.Key(), oldFam.Ino(), newFam.Key(), newFam.Ino())
	}
	newRaw, err := newFam.OpenRaw(path + "-shm") // the -shm the old connection has open
	if err != nil {
		t.Fatal(err)
	}
	Retire(oldRaw)
	Retire(newRaw)
	if *closes != 0 {
		t.Fatalf("%d descriptors closed under the connection on the replaced file", *closes)
	}
	db.Close()
	if *closes != 2 || *unsafe != 0 {
		t.Fatalf("after the close: %d closes, %d unsafe", *closes, *unsafe)
	}
}

// TestCountFollowsTheDriverConnection: (*sql.DB).Close returns while a
// connection that is checked out is still open (database/sql closes it when
// it is given back; the same holds for one being discarded after a context
// was cancelled). The gate counts the DRIVER connection, until the driver's
// own Close of it has returned.
func TestCountFollowsTheDriverConnection(t *testing.T) {
	path := walDB(t)
	fam := FamilyOf(path)
	closes, unsafe := observe(t)
	db, err := OpenDB(path, DSN(path))
	if err != nil {
		t.Fatal(err)
	}
	if st := fam.Stats(); st.Conns != 0 {
		t.Fatalf("a *sql.DB without a connection is counted: %+v", st)
	}
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := tx.QueryRow("SELECT count(*) FROM t").Scan(&n); err != nil {
		t.Fatal(err)
	}
	r, err := fam.OpenRaw(path + "-shm")
	if err != nil {
		t.Fatal(err)
	}
	Retire(r)
	if err := db.Close(); err != nil { // returns; the connection is still out
		t.Fatal(err)
	}
	if st := fam.Stats(); st.Conns != 1 || *closes != 0 {
		t.Fatalf("after (*sql.DB).Close with a connection checked out: closes=%d %+v "+
			"(the read lock of the open transaction is still held)", *closes, st)
	}
	tx.Rollback()
	conn.Close()
	if st := fam.Stats(); st.Conns != 0 || st.Open != 0 || *closes != 1 || *unsafe != 0 {
		t.Fatalf("after the connection was given back: closes=%d unsafe=%d %+v", *closes, *unsafe, st)
	}

	// A cancelled read: whatever database/sql does with the connection, the
	// count is 0 only once the driver has closed it.
	f, err := Open("test database", path, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		cctx, cancel := context.WithCancel(ctx)
		_ = f.Read(cctx, func(ctx context.Context, tx *sql.Tx) error {
			cancel()
			rows, err := tx.QueryContext(ctx, "SELECT v FROM t")
			if err == nil {
				rows.Close()
			}
			return ctx.Err()
		})
		if st := fam.Stats(); st.Conns == 0 {
			if n := len(openOn(t, path, "", "-shm")); n != 0 {
				t.Fatalf("cancelled read %d: the gate counts 0 connections and the driver has %d descriptors open", i, n)
			}
		}
	}
}

// openOn lists this process's descriptors of path+suffix.
func openOn(t *testing.T, path string, suffixes ...string) []string {
	t.Helper()
	canon, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	es, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skipf("SKIPPED: /proc/self/fd: %v", err)
	}
	var out []string
	for _, e := range es {
		l, _ := os.Readlink("/proc/self/fd/" + e.Name())
		for _, s := range suffixes {
			if l == canon+s {
				out = append(out, l)
			}
		}
	}
	return out
}

// TestConnectTakesNoLock: what the connector does before it hands a
// connection out (the driver's open with the DSNs the tenant API uses, and
// PRAGMA database_list) takes no POSIX lock and opens no -wal or -shm. That
// is why a connection it has to give back unused cannot have lost anything
// (gate.go, "The window between looking and opening"). It also pins that
// SQLite's own canonical name is the one Canonical computes.
func TestConnectTakesNoLock(t *testing.T) {
	path := walDB(t)
	link := filepath.Join(t.TempDir(), "link.sqlite")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for name, dsn := range map[string]string{
		"reader":       DSN(link),
		"touch writer": "file:" + link + "?mode=rw&_txlock=immediate&_pragma=busy_timeout(10000)",
	} {
		t.Run(name, func(t *testing.T) {
			before := procLocks(t)
			db, err := OpenDB(link, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			conn, err := db.Conn(ctx) // Connect has run; no statement of ours yet
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			held := procLocks(t)
			for ino, n := range before {
				if held[ino] -= n; held[ino] <= 0 {
					delete(held, ino)
				}
			}
			if len(held) != 0 {
				t.Errorf("POSIX locks after Connect, before any statement: %v", held)
			}
			if fds := openOn(t, path, "-wal", "-shm"); len(fds) != 0 {
				t.Errorf("open after Connect, before any statement: %v", fds)
			}
			if fds := openOn(t, path, ""); len(fds) != 1 {
				t.Errorf("descriptors of the database after Connect: %v, want one", fds)
			}
			var file string
			var seq int
			var dbname string
			if err := conn.QueryRowContext(ctx, "PRAGMA database_list").Scan(&seq, &dbname, &file); err != nil {
				t.Fatal(err)
			}
			if canon, _ := Canonical(link); file != canon || file != FamilyOf(path).Key() {
				t.Errorf("SQLite's name %q, Canonical %q", file, canon)
			}
			if st := FamilyOf(link).Stats(); st.Conns != 1 {
				t.Errorf("%+v", st)
			}
		})
	}
}

// TestConnectionOnAnotherFileIsRefused: step 3 of the connector. A
// connection whose SQLite name is not the name the path resolved to is
// never handed out (here made certain: the DSN names another database than
// the path), it is closed again, and nothing stays counted or open.
func TestConnectionOnAnotherFileIsRefused(t *testing.T) {
	path, other := walDB(t), walDB(t)
	db, err := OpenDB(path, DSN(other))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	err = db.QueryRow("SELECT count(*) FROM t").Scan(&n)
	if !errors.Is(err, ErrIdentity) {
		t.Fatalf("a connection on another file than the one counted: %v, want ErrIdentity", err)
	}
	for _, p := range []string{path, other} {
		if st := FamilyOf(p).Stats(); st.Conns != 0 {
			t.Errorf("%s: %+v", p, st)
		}
		if fds := openOn(t, p, "", "-wal", "-shm"); len(fds) != 0 {
			t.Errorf("left open: %v", fds)
		}
	}

	// A database the open itself creates: identified on the second try.
	fresh := filepath.Join(t.TempDir(), "fresh.sqlite")
	cdb, err := OpenDB(fresh, "file:"+fresh)
	if err != nil {
		t.Fatal(err)
	}
	defer cdb.Close()
	if _, err := cdb.Exec("CREATE TABLE t (id TEXT)"); err != nil {
		t.Fatalf("creating a database through the gate: %v", err)
	}
	if st := FamilyOf(fresh).Stats(); st.Conns != 1 || FamilyOf(fresh).Ino() == 0 {
		t.Errorf("%+v", st)
	}

	// A dangling link: no family inode, a clear error, nothing counted.
	dangling := filepath.Join(t.TempDir(), "dangling.sqlite")
	if err := os.Symlink(filepath.Join(t.TempDir(), "nothing.sqlite"), dangling); err != nil {
		t.Fatal(err)
	}
	if f, err := Resolve(dangling); err == nil || f.Ino() != 0 {
		t.Errorf("a dangling link resolved: %+v %v", f, err)
	}
	ddb, _ := OpenDB(dangling, DSN(dangling))
	defer ddb.Close()
	if err := ddb.QueryRow("SELECT 1").Scan(&n); err == nil {
		t.Error("a read-only open of a dangling link succeeded")
	}
	if st := FamilyOf(dangling).Stats(); st.Conns != 0 {
		t.Errorf("%+v", st)
	}
	_ = unix.ENOENT
	_ = strings.TrimSpace
}
