package sqliteread

import (
	"bufio"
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
// process: it prints "locked" or "free" for byte 0 of that file and exits.
func TestMain(m *testing.M) {
	if path := os.Getenv("GATE_LOCK_PROBE"); path != "" {
		fd, err := unix.Open(path, unix.O_RDWR, 0)
		if err != nil {
			fmt.Println("error:", err)
			os.Exit(2)
		}
		lk := unix.Flock_t{Type: unix.F_WRLCK, Whence: 0, Start: 0, Len: 1}
		if err := unix.FcntlFlock(uintptr(fd), unix.F_GETLK, &lk); err != nil {
			fmt.Println("error:", err)
			os.Exit(2)
		}
		if lk.Type == unix.F_UNLCK {
			fmt.Println("free")
		} else {
			fmt.Println("locked")
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func lockState(t *testing.T, path string) string {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "GATE_LOCK_PROBE="+path)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("lock probe: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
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

// procLocks returns the POSIX locks this process holds, by inode number
// (/proc/locks: "N: POSIX ADVISORY WRITE pid maj:min:inode start end").
func procLocks(t *testing.T) map[uint64]int {
	t.Helper()
	f, err := os.Open("/proc/locks")
	if err != nil {
		t.Skipf("SKIPPED: /proc/locks: %v", err)
	}
	defer f.Close()
	out := map[uint64]int{}
	pid := strconv.Itoa(os.Getpid())
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fl := strings.Fields(sc.Text())
		if len(fl) < 8 || fl[1] != "POSIX" || fl[4] != pid {
			continue
		}
		parts := strings.Split(fl[5], ":")
		ino, err := strconv.ParseUint(parts[len(parts)-1], 10, 64)
		if err != nil {
			t.Fatalf("/proc/locks: %q", sc.Text())
		}
		out[ino]++
	}
	return out
}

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
// kernel's own table: the database file and the -shm, in a write transaction
// and in a read-only one; never the -wal. (The gate covers the -wal all the
// same: one rule for the whole family.)
func TestDriverLocksTheDatabaseAndTheShmNeverTheWal(t *testing.T) {
	path := walDB(t)
	ctx := context.Background()
	for _, c := range []struct{ name, dsn, begin, stmt string }{
		{"write transaction", "file:" + path + "?mode=rw&_txlock=immediate", "", "UPDATE t SET v = '1' WHERE id = 'a'"},
		{"read-only transaction", DSN(path), "", "SELECT count(*) FROM t"},
	} {
		t.Run(c.name, func(t *testing.T) {
			before := procLocks(t)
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
			held := procLocks(t)
			for ino := range before {
				delete(held, ino)
			}
			dbIno, shmIno, walIno := inode(t, path), inode(t, path+"-shm"), inode(t, path+"-wal")
			t.Logf("%s: POSIX locks of this process: database=%d -shm=%d -wal=%d",
				c.name, held[dbIno], held[shmIno], held[walIno])
			if held[shmIno] == 0 {
				t.Error("no POSIX lock on the -shm: the driver changed how it locks; review the gate")
			}
			if held[walIno] != 0 {
				t.Error("the driver holds a POSIX lock on the -wal")
			}
			for ino := range held {
				if ino != dbIno && ino != shmIno && ino != walIno {
					t.Errorf("a POSIX lock on inode %d, which is none of the family's files", ino)
				}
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
	fam.Retire(r)
	fam.Retire(r) // a second call is a no-op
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
	fam.Retire(r)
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
		fam.Retire(r)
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
		fam.Retire(r)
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
