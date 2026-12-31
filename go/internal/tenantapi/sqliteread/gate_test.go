package sqliteread

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// TestEverySQLiteOpenGoesThroughTheGate: the descriptor rule holds only if
// every SQLite connection of the tenant API process is counted. sql.Open and
// sql.OpenDB may appear in exactly one non-test file: gate.go.
func TestEverySQLiteOpenGoesThroughTheGate(t *testing.T) {
	roots := []string{"..", filepath.Join("..", "..", "..", "cmd", "ragstack-api")}
	files := 0
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			files++
			if filepath.Base(path) == "gate.go" && filepath.Base(filepath.Dir(path)) == "sqliteread" {
				return nil
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for n, line := range strings.Split(string(src), "\n") {
				code, _, _ := strings.Cut(line, "//")
				if strings.Contains(code, "sql.Open(") || strings.Contains(code, "sql.OpenDB(") {
					t.Errorf("%s:%d opens SQLite without the descriptor gate; use sqliteread.OpenDB", path, n+1)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if files < 50 {
		t.Fatalf("only %d files scanned: the tree moved, fix the roots", files)
	}
}

// --- a second process that asks the kernel who holds a lock ----------------

// TestMain: with GATE_LOCK_PROBE=<path> the test binary is the second
// process of lockProbe and exits.
func TestMain(m *testing.M) {
	if path := os.Getenv("GATE_LOCK_PROBE"); path != "" {
		os.Exit(runLockProbe(path, os.Getenv("GATE_LOCK_PROBE_RANGES")))
	}
	os.Exit(m.Run())
}

// runLockProbe prints, for each "start:len" range (len 0: to the end of any
// file), "free" or "read:<pid>"/"write:<pid>" of a conflicting POSIX lock
// that ANOTHER process holds there. F_GETLK asked from a different process
// is the kernel's own answer; /proc/locks, read while other processes take
// and drop locks, can miss a lock that is held.
func runLockProbe(path, ranges string) int {
	fd, err := unix.Open(path, unix.O_RDONLY, 0)
	if err != nil {
		fmt.Println("error:", err)
		return 2
	}
	defer unix.Close(fd)
	var out []string
	for _, r := range strings.Split(ranges, ",") {
		a, b, _ := strings.Cut(r, ":")
		start, err1 := strconv.ParseInt(a, 10, 64)
		n, err2 := strconv.ParseInt(b, 10, 64)
		if err1 != nil || err2 != nil {
			fmt.Println("error: range", r)
			return 2
		}
		lk := unix.Flock_t{Type: unix.F_WRLCK, Whence: 0, Start: start, Len: n}
		if err := unix.FcntlFlock(uintptr(fd), unix.F_GETLK, &lk); err != nil {
			fmt.Println("error:", err)
			return 2
		}
		switch lk.Type {
		case unix.F_UNLCK:
			out = append(out, "free")
		case unix.F_RDLCK:
			out = append(out, fmt.Sprintf("read:%d", lk.Pid))
		default:
			out = append(out, fmt.Sprintf("write:%d", lk.Pid))
		}
	}
	fmt.Println(strings.Join(out, " "))
	return 0
}

// lockProbe asks a second process (this test binary) which of the ranges
// ("start:len") of path another process holds a lock on: one answer per
// range (see runLockProbe).
func lockProbe(t *testing.T, path string, ranges ...string) []string {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "GATE_LOCK_PROBE="+path, "GATE_LOCK_PROBE_RANGES="+strings.Join(ranges, ","))
	out, err := cmd.CombinedOutput()
	got := strings.Fields(string(out))
	if err != nil || len(got) != len(ranges) {
		t.Fatalf("lock probe: %v\n%s", err, out)
	}
	return got
}

// lockState is "free" or "locked" for byte 0 of path.
func lockState(t *testing.T, path string) string {
	t.Helper()
	if got := lockProbe(t, path, "0:1")[0]; got != "free" {
		return "locked"
	}
	return "free"
}

func setLock(t *testing.T, fd int) {
	t.Helper()
	lk := unix.Flock_t{Type: unix.F_WRLCK, Whence: 0, Start: 0, Len: 1}
	if err := unix.FcntlFlock(uintptr(fd), unix.F_SETLK, &lk); err != nil {
		t.Fatal(err)
	}
}

// TestCloseOfReplacedInodeKeepsLocksOnTheNewOne measures the two facts the
// rule rests on, with plain fcntl locks and a second process as the witness:
//
//	(a) closing ANOTHER descriptor of the same file drops the process's lock
//	    on it (the hazard);
//	(b) closing a descriptor of the inode a path USED to name does not touch
//	    a lock on the inode it names now (locks are per inode).
func TestCloseOfReplacedInodeKeepsLocksOnTheNewOne(t *testing.T) {
	open := func(path string, flags int) int {
		fd, err := unix.Open(path, flags, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		return fd
	}
	t.Run("same inode: the lock is dropped", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "x-shm")
		holder := open(path, unix.O_RDWR|unix.O_CREAT)
		defer unix.Close(holder)
		setLock(t, holder)
		if got := lockState(t, path); got != "locked" {
			t.Fatalf("setup: %s", got)
		}
		other := open(path, unix.O_RDONLY)
		if got := lockState(t, path); got != "locked" {
			t.Fatalf("opening a second descriptor changed the lock: %s", got)
		}
		unix.Close(other)
		if got := lockState(t, path); got != "free" {
			t.Fatalf("closing a second descriptor of the same file left the lock %s: this "+
				"kernel does not behave as POSIX says, and the gate would be unnecessary", got)
		}
	})
	t.Run("replaced inode: the lock stays", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "x-shm")
		old := open(path, unix.O_RDWR|unix.O_CREAT) // the inode the path names first
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		holder := open(path, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL) // a new inode, same path
		defer unix.Close(holder)
		var a, b unix.Stat_t
		unix.Fstat(old, &a)
		unix.Fstat(holder, &b)
		if a.Ino == b.Ino {
			t.Skip("the file system reused the inode number at once")
		}
		setLock(t, holder)
		unix.Close(old)
		if got := lockState(t, path); got != "locked" {
			t.Fatalf("closing a descriptor of the replaced (unlinked) inode dropped the lock on the new one: %s", got)
		}
	})
}

// --- what the driver locks --------------------------------------------------

func inode(t *testing.T, path string) uint64 {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		t.Fatal(err)
	}
	return st.Ino
}

func walDB(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "db.sqlite")
	db, err := OpenDB(path, "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"PRAGMA journal_mode=WAL", "CREATE TABLE t (id TEXT PRIMARY KEY, v TEXT)",
		"INSERT INTO t VALUES ('a', '0')"} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestDriverLocksTheDatabaseAndTheShmNeverTheWal answers which files a
// connection of this driver holds process-wide POSIX locks on, from the
// kernel itself (a second process asks with F_GETLK): the -shm (its lock
// bytes 120-127 and the DMS byte 128), in a write transaction and in a
// read-only one; never the -wal. (The gate covers the -wal all the same: one
// rule for the whole family.) The database file is logged.
func TestDriverLocksTheDatabaseAndTheShmNeverTheWal(t *testing.T) {
	path := walDB(t)
	ctx := context.Background()
	me := strconv.Itoa(os.Getpid())
	mine := func(states []string) (n int) {
		for _, s := range states {
			if strings.HasSuffix(s, ":"+me) {
				n++
			}
		}
		return n
	}
	shmBytes := []string{"120:1", "121:1", "122:1", "123:1", "124:1", "125:1", "126:1", "127:1", "128:1"}
	for _, c := range []struct{ name, dsn, begin, stmt string }{
		{"write transaction", "file:" + path + "?mode=rw&_txlock=immediate", "", "UPDATE t SET v = '1' WHERE id = 'a'"},
		{"read-only transaction", DSN(path), "", "SELECT count(*) FROM t"},
	} {
		t.Run(c.name, func(t *testing.T) {
			db, err := OpenDB(path, c.dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			db.SetMaxOpenConns(1)
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			rows, err := tx.QueryContext(ctx, c.stmt)
			if err != nil {
				t.Fatal(err)
			}
			rows.Next()
			rows.Close()
			shm := lockProbe(t, path+"-shm", shmBytes...)
			wal := lockProbe(t, path+"-wal", "0:0")
			dbf := lockProbe(t, path, "0:0")
			t.Logf("%s: -shm bytes 120..128: %v; -wal: %v; database: %v", c.name, shm, wal, dbf)
			if mine(shm) == 0 {
				t.Error("no POSIX lock on the -shm: the driver changed how it locks; review the gate")
			}
			if c.name == "write transaction" && shm[0] != "write:"+me {
				t.Errorf("the write transaction holds no write lock on the -shm's WAL_WRITE byte: %s", shm[0])
			}
			if wal[0] != "free" {
				t.Errorf("a POSIX lock on the -wal: %s", wal[0])
			}
		})
	}
}

// --- the gate itself ---------------------------------------------------------

// TestGateDefersACloseWhileAConnectionIsOpen: a retired descriptor stays
// open (and readable) until the last connection of the family has closed;
// the list is bounded; another database's connections do not count.
func TestGateDefersACloseWhileAConnectionIsOpen(t *testing.T) {
	path := walDB(t)
	other := walDB(t)
	fam := FamilyOf(path)
	if !FamilyOf(filepath.Join(filepath.Dir(path), ".", "db.sqlite")).Same(fam) {
		t.Fatal("two spellings of one path are two families")
	}
	var closes, unsafe int
	prev := ObserveRawCloses(func(ev RawClose) {
		if !ev.Family.Same(fam) {
			return
		}
		closes++
		if ev.Conns != 0 {
			unsafe++
		}
	})
	defer ObserveRawCloses(prev)

	// No connection: closed at once.
	r, err := fam.OpenRaw(path)
	if err != nil {
		t.Fatal(err)
	}
	Retire(r)
	Retire(r) // a second call is a no-op
	if st := fam.Stats(); closes != 1 || st.Open != 0 || st.Retired != 0 {
		t.Fatalf("without a connection: closes=%d %+v", closes, st)
	}
	if _, err := r.ReadAt(make([]byte, 16), 0); !errors.Is(err, ErrRetired) {
		t.Fatalf("a read after the close: %v", err)
	}

	// A connection on ANOTHER database does not hold this family.
	odb, err := OpenDB(other, DSN(other))
	if err != nil {
		t.Fatal(err)
	}
	r, _ = fam.OpenRaw(path)
	Retire(r)
	if closes != 2 {
		t.Fatalf("a connection on another database deferred the close (closes=%d)", closes)
	}
	odb.Close()

	// Two connections on this one: deferred until BOTH are closed.
	db1, err := OpenDB(path, DSN(path))
	if err != nil {
		t.Fatal(err)
	}
	db2, err := OpenDB(path, DSN(path))
	if err != nil {
		t.Fatal(err)
	}
	// A connection counts from the driver's open of it (a *sql.DB that has
	// opened none holds no descriptor) until the driver's close of it.
	var n int
	for _, db := range []*DB{db1, db2} {
		if err := db.QueryRow("SELECT count(*) FROM t").Scan(&n); err != nil {
			t.Fatal(err)
		}
	}
	var raws []*Raw
	for i := 0; i < MaxRetired; i++ {
		r, err := fam.OpenRaw(path + "-shm")
		if err != nil {
			t.Fatalf("descriptor %d: %v", i, err)
		}
		raws = append(raws, r)
		Retire(r)
	}
	if st := fam.Stats(); closes != 2 || st.Retired != MaxRetired || st.Open != MaxRetired || st.Deferred != MaxRetired {
		t.Fatalf("with connections open: closes=%d %+v", closes, st)
	}
	if _, err := raws[0].ReadAt(make([]byte, 16), 0); err != nil {
		t.Fatalf("a retired, not yet closed descriptor must still read: %v", err)
	}
	if _, err := fam.OpenRaw(path + "-shm"); !errors.Is(err, ErrTooManyRetired) {
		t.Fatalf("descriptor %d: %v, want ErrTooManyRetired", MaxRetired+1, err)
	}
	db1.Close()
	db1.Close() // closing twice counts out once
	if st := fam.Stats(); closes != 2 || st.Conns != 1 {
		t.Fatalf("after one of two connections closed: closes=%d %+v", closes, st)
	}
	db2.Close()
	if st := fam.Stats(); closes != 2+MaxRetired || st.Open != 0 || st.Retired != 0 || st.Conns != 0 {
		t.Fatalf("after the last connection closed: closes=%d %+v", closes, st)
	}
	if unsafe != 0 {
		t.Fatalf("%d closes with a connection open", unsafe)
	}
	if r, err := fam.OpenRaw(path); err != nil {
		t.Fatalf("after the drain: %v", err)
	} else {
		Retire(r)
	}

	// Not a regular file, and a missing one.
	if _, err := fam.OpenRaw(filepath.Dir(path)); !errors.Is(err, ErrNotRegular) {
		t.Fatalf("a directory: %v", err)
	}
	if _, err := fam.OpenRaw(path + "-none"); !errors.Is(err, unix.ENOENT) {
		t.Fatalf("a missing file: %v", err)
	}
	if st := fam.Stats(); st.Open != 0 {
		t.Fatalf("descriptors left open: %+v", st)
	}
	_ = sql.ErrNoRows
}
