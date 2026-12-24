package sqliteread

import (
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

// The descriptor gate (plan 4.4, "The descriptor rule").
//
// POSIX record locks (fcntl F_SETLK) belong to the PROCESS, per file: when a
// process closes ANY descriptor of a file, the kernel drops EVERY lock that
// process holds on that file, whichever descriptor took it. SQLite (this
// driver too, even with mode=ro) keeps such locks on the database file and
// on the -shm for as long as a connection is open: the read marks that pin a
// reader's snapshot, the write lock of a BEGIN IMMEDIATE. So a close(2) of a
// descriptor this process opened for its own purposes, on a file one of its
// SQLite connections has open, silently takes those locks away: another
// process can then start a write transaction INSIDE ours, or checkpoint over
// the frames our reader is reading.
//
// The rule, for every database this process opens:
//
//	A raw descriptor of a file of the database's family (the database, its
//	-wal, -shm and -journal) is closed only while NO SQLite connection of
//	this process is open on that database and no read on the descriptor is
//	in flight.
//
// It is enforced here, in one place, and not by ordering in the callers:
//
//   - Every SQLite connection of the tenant API is opened with OpenDB, which
//     counts it in the database's Family from before sql.Open until after
//     (*DB).Close has returned (TestEverySQLiteOpenGoesThroughTheGate keeps
//     it that way). The registry reader, the ACL reader, the job store
//     reader and the lifecycle touch writer are the four callers.
//   - A raw descriptor exists only as a *Raw, made by Family.OpenRaw. There
//     is no Close on it. Family.Retire hands it back; the family closes it
//     at once when its connection count is zero, and otherwise keeps it in a
//     list that is closed by the release of the last connection. Nothing
//     ever waits for a connection to close.
//   - The one close(2) is in Family.drainLocked, under the family's mutex
//     (no connection can be opened meanwhile) and under the exclusive side
//     of the lock every Raw.ReadAt holds shared (no pread overlaps a close,
//     and none can hit a recycled descriptor number). Descriptors are plain
//     ints, not *os.File: an os.File postpones the real close until reads in
//     flight have ended, i.e. to a moment nothing here controls.
//   - The list is bounded: OpenRaw refuses with ErrTooManyRetired while
//     MaxRetired descriptors wait, so a caller that cannot have a new
//     descriptor must do without (the change token then reports "in flux"
//     and the registry is read on every call until a connection-free moment
//     has drained the list).
//
// Locks are per inode, so closing a descriptor of an inode a path no longer
// names cannot drop a lock on the inode it names now
// (TestCloseOfReplacedInodeKeepsLocksOnTheNewOne). The rule is applied to
// those descriptors all the same: a connection of this process may still
// have that old inode open, and one rule without cases is the one that
// holds.
//
// Opening a descriptor is always harmless: it drops nothing.
//
// A Family is keyed by the database path with its directory's symbolic links
// resolved, taken once when the family is first asked for. Two spellings of
// one database that differ in more than that (a symbolic link replaced while
// the process runs) would be two families; the tenant API takes every path
// of one database from the same setting.

// MaxRetired is how many retired descriptors a family keeps waiting for a
// connection-free moment before OpenRaw refuses to make more.
const MaxRetired = 16

// ErrTooManyRetired is returned by OpenRaw while MaxRetired descriptors wait
// to be closed.
var ErrTooManyRetired = errors.New("too many descriptors wait for a moment without SQLite connections")

// ErrRetired is returned by ReadAt on a descriptor that has been closed.
var ErrRetired = errors.New("descriptor retired")

// ErrNotRegular is returned by OpenRaw for anything but a regular file.
var ErrNotRegular = errors.New("not a regular file")

// Family is the gate of one database: its file, -wal, -shm and -journal.
type Family struct {
	key string

	mu      sync.Mutex   // the fields below; held across the closes
	conns   int          // SQLite connections (OpenDB ... Close) of this process
	retired []*Raw       // waiting for conns == 0
	raws    map[int]*Raw // raw descriptors not yet closed, by number
	defers  uint64       // retirements that had to wait for a connection

	io sync.RWMutex // shared: a pread; exclusive: the closes
}

var families sync.Map // key -> *Family

// FamilyOf returns the process-wide Family of the database at path.
func FamilyOf(path string) *Family {
	key := familyKey(path)
	if f, ok := families.Load(key); ok {
		return f.(*Family)
	}
	f, _ := families.LoadOrStore(key, &Family{key: key})
	return f.(*Family)
}

func familyKey(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = filepath.Clean(path)
	}
	if dir, err := filepath.EvalSymlinks(filepath.Dir(abs)); err == nil {
		return filepath.Join(dir, filepath.Base(abs))
	}
	return abs
}

// Key is the path the family is keyed by.
func (f *Family) Key() string { return f.key }

// connect counts one SQLite connection in. The returned function counts it
// out, once, and closes what was retired meanwhile if it was the last.
func (f *Family) connect() (release func()) {
	f.mu.Lock()
	f.conns++
	f.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			f.mu.Lock()
			f.conns--
			f.drainLocked()
			f.mu.Unlock()
		})
	}
}

// DB is a *sql.DB counted in its database's Family from OpenDB to the return
// of Close.
type DB struct {
	*sql.DB
	release func()
}

// OpenDB is sql.Open("sqlite", dsn) for the database at path. It is the only
// way the tenant API opens SQLite. Close the DB after everything obtained
// from it (connections, transactions, statements, rows).
func OpenDB(path, dsn string) (*DB, error) {
	release := FamilyOf(path).connect()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		release()
		return nil, err
	}
	return &DB{DB: db, release: release}, nil
}

// Close closes the database (database/sql closes every driver connection
// before it returns) and only then counts it out of the family.
func (d *DB) Close() error {
	err := d.DB.Close()
	d.release()
	return err
}

// Raw is a read-only descriptor of one inode of a family. It has no Close:
// see Family.Retire.
type Raw struct {
	fam      *Family
	fd       int
	dev, ino uint64
	closed   bool // under fam.io
	retired  bool // under fam.mu
}

// Dev and Ino identify the inode the descriptor is of.
func (r *Raw) Dev() uint64 { return r.dev }
func (r *Raw) Ino() uint64 { return r.ino }

// OpenRaw opens path (a file of this family) read-only, without following a
// final symbolic link and without blocking. Errors are bare errnos
// (unix.ENOENT, ...), ErrNotRegular or ErrTooManyRetired.
func (f *Family) OpenRaw(path string) (*Raw, error) {
	// f.mu across the open: the bound is exact, and the descriptor is in
	// f.raws from the instant it exists. The open cannot block (a regular
	// file, O_NONBLOCK), so this delays a connection by microseconds.
	f.mu.Lock()
	defer f.mu.Unlock()
	f.drainLocked()
	if len(f.retired) >= MaxRetired {
		return nil, ErrTooManyRetired
	}
	const flags = unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK
	fd, err := unix.Open(path, flags, 0)
	for errors.Is(err, unix.EINTR) {
		fd, err = unix.Open(path, flags, 0)
	}
	if err != nil {
		return nil, err
	}
	r := &Raw{fam: f, fd: fd}
	if f.raws == nil {
		f.raws = make(map[int]*Raw)
	}
	f.raws[fd] = r
	var st unix.Stat_t
	err = unix.Fstat(fd, &st)
	for errors.Is(err, unix.EINTR) {
		err = unix.Fstat(fd, &st)
	}
	if err == nil && st.Mode&unix.S_IFMT != unix.S_IFREG {
		err = ErrNotRegular
	}
	if err != nil {
		f.retireLocked(r) // never closed here
		return nil, err
	}
	r.dev, r.ino = uint64(st.Dev), st.Ino
	return r, nil
}

// ReadAt is pread(2). It never overlaps the close of the descriptor: after
// the close it returns ErrRetired.
func (r *Raw) ReadAt(p []byte, off int64) (int, error) {
	r.fam.io.RLock()
	defer r.fam.io.RUnlock()
	if r.closed {
		return 0, ErrRetired
	}
	n, err := unix.Pread(r.fd, p, off)
	for errors.Is(err, unix.EINTR) {
		n, err = unix.Pread(r.fd, p, off)
	}
	if n < 0 {
		n = 0
	}
	return n, err
}

// Retire gives the descriptor up. It is closed now if no SQLite connection
// of this process is open on the family's database, else when the last one
// has closed. Retire never blocks on a connection; nil and a second call are
// no-ops.
func (f *Family) Retire(r *Raw) {
	if r == nil {
		return
	}
	f.mu.Lock()
	f.retireLocked(r)
	f.mu.Unlock()
}

func (f *Family) retireLocked(r *Raw) {
	if !r.retired {
		r.retired = true
		f.retired = append(f.retired, r)
		if f.conns != 0 {
			f.defers++
		}
	}
	f.drainLocked()
}

// Drain closes the retired descriptors if that is allowed now.
func (f *Family) Drain() {
	f.mu.Lock()
	f.drainLocked()
	f.mu.Unlock()
}

// drainLocked closes every retired descriptor if no connection is open.
// f.mu is held: no connection can be counted in until it returns.
func (f *Family) drainLocked() {
	if f.conns != 0 || len(f.retired) == 0 {
		return
	}
	f.io.Lock() // waits for the preads in flight (microseconds); none can start
	for i, r := range f.retired {
		closeRaw(f, r)
		f.retired[i] = nil
	}
	f.retired = f.retired[:0]
	f.io.Unlock()
}

// RawClose describes one close(2) of a raw descriptor, for CloseObserver.
type RawClose struct {
	Family *Family
	FD     int
	// Conns is the number of SQLite connections of this process counted in
	// the family at the close. The rule is that it is 0.
	Conns int
	// RawFDs are the family's open raw descriptors, FD included.
	RawFDs []int
}

var closeObserver atomic.Pointer[func(RawClose)]

// ObserveRawCloses installs fn (nil: none), called before every close(2) of
// a raw descriptor with the family's mutex held, and returns the previous
// one. It exists for the tests that prove the rule.
func ObserveRawCloses(fn func(RawClose)) (previous func(RawClose)) {
	var p *func(RawClose)
	if fn != nil {
		p = &fn
	}
	if old := closeObserver.Swap(p); old != nil {
		return *old
	}
	return nil
}

// closeRaw is the ONLY close(2) of a raw descriptor of a database family in
// the tenant API. Callers hold f.mu and the exclusive side of f.io.
func closeRaw(f *Family, r *Raw) {
	if r.closed {
		return
	}
	if obs := closeObserver.Load(); obs != nil {
		ev := RawClose{Family: f, FD: r.fd, Conns: f.conns}
		for fd := range f.raws {
			ev.RawFDs = append(ev.RawFDs, fd)
		}
		(*obs)(ev)
	}
	r.closed = true
	_ = unix.Close(r.fd)
	delete(f.raws, r.fd)
}

// GateStats is a family's state now.
type GateStats struct {
	Conns   int // SQLite connections open
	Retired int // descriptors waiting to be closed
	Open    int // raw descriptors open, the retired ones included
	// Deferred counts the retirements so far that could not be closed at
	// once because a connection was open.
	Deferred uint64
	// RawFDs are the numbers of the open raw descriptors.
	RawFDs []int
}

// Stats returns the family's state.
func (f *Family) Stats() GateStats {
	f.mu.Lock()
	defer f.mu.Unlock()
	st := GateStats{Conns: f.conns, Retired: len(f.retired), Open: len(f.raws), Deferred: f.defers}
	for fd := range f.raws {
		st.RawFDs = append(st.RawFDs, fd)
	}
	return st
}
