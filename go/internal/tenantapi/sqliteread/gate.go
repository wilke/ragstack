package sqliteread

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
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
//   - Every SQLite connection of the tenant API is opened with OpenDB
//     (TestEverySQLiteOpenGoesThroughTheGate keeps it that way), whose
//     connector counts every DRIVER connection in from before the driver
//     opens it until after the driver's own Close of it has returned. The
//     registry reader, the ACL reader, the job store reader and the
//     lifecycle touch writer are the four callers.
//   - A raw descriptor exists only as a *Raw, made by Family.OpenRaw. There
//     is no Close on it. Retire hands it back; it is closed at once when no
//     connection is counted for its database, and otherwise kept in a list
//     that the release of a connection closes. Nothing ever waits for a
//     connection to close.
//   - The one close(2) is in drainLocked, under the gate's mutex (no
//     connection can be counted in meanwhile) and under the exclusive side
//     of the lock every Raw.ReadAt holds shared (no pread overlaps a close,
//     and none can hit a recycled descriptor number). Descriptors are plain
//     ints, not *os.File: an os.File postpones the real close until reads in
//     flight have ended, i.e. to a moment nothing here controls.
//   - The list is bounded: OpenRaw refuses with ErrTooManyRetired while
//     MaxRetired descriptors of the database wait, so a caller that cannot
//     have a new descriptor must do without (the change token then reports "in flux"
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
// What a database IS, for the gate (the third review's findings 1 and 2).
//
// A path is a name, and the file a name reaches changes while the process
// runs: a symbolic link in it is re-pointed (a release layout, a restore by
// link swap), a directory is swapped, the database is replaced by rename.
// So nothing is keyed by the configured path, and no identity is taken once
// and kept. Every connection and every raw descriptor is identified WHEN IT
// IS OPENED, by both things that tie a -wal or -shm to a connection:
//
//   - the CANONICAL NAME: the database path with every symbolic link
//     resolved (final component included), as it resolves at that moment.
//     SQLite canonicalises the name the same way when it opens a connection
//     and from then on opens "<name>-wal" and "<name>-shm" by that string,
//     at its first read and not before. The -wal and -shm of a symbolic link
//     to a database file are therefore beside the link's TARGET.
//   - the INODE (device, inode number) of the database file that name
//     reaches. Two names of one file (a hard link, the same directory under
//     its name before and after a rename, "./x" and "x") are one database:
//     SQLite itself shares one -shm between the connections of one inode.
//
// A Family is such a pair. A connection is counted under both keys of the
// family it was opened in; a raw descriptor carries both keys of the family
// it was opened through and is closed only while NO connection is counted
// under EITHER. The inode key alone would miss a connection that opens its
// -shm (lazily, by name) after the database file was replaced, and the file
// a path named being replaced and put back between two looks; the name key
// alone would miss hard links and a directory renamed under an open
// connection.
//
// The window between looking and opening. The driver opens by path, not by a
// descriptor of ours, so "resolve, then open" can reach another file than
// the one resolved. The connector closes that window without guessing:
//
//  1. it resolves the path (name N, inode D) and counts the connection
//     under both keys BEFORE the driver opens anything;
//  2. the driver opens; the connector asks SQLITE for the name it settled on
//     (PRAGMA database_list: the string its -wal and -shm names derive
//     from) and resolves the path again;
//  3. the connection is handed out only if SQLite's name is N and the path
//     still resolves to (N, D). Otherwise it is closed again, unused, and
//     the whole step is repeated (connectTries times, then ErrIdentity).
//
// So for every connection in use, the name key is exact (it is SQLite's own
// string, counted from before the open), and whatever file that name reached
// at the instant of the open and whatever "<N>-wal"/"<N>-shm" reach later,
// a raw descriptor opened through the same strings is in the same family. A
// connection that is discarded in step 3 has run no statement on the
// database: the driver's open and PRAGMA database_list read no file and
// take no lock (TestConnectTakesNoLock), so there was nothing a close could
// have dropped, and its own descriptors are closed by SQLite, which keeps
// its own per-inode account of them.
//
// A raw descriptor is opened through Family.OpenRaw. That open is ours, so
// it is exact: openat2(RESOLVE_NO_SYMLINKS) reaches the file only if no
// component of the canonical name has become a symbolic link (else ErrMoved
// and nothing is opened), so the descriptor is of the file that the very
// string SQLite uses reached at that instant, and the name key holds for it.
// OpenRaw then checks that the name still reaches the family's database
// inode (ErrMoved otherwise: the caller resolves again; the descriptor is
// retired under its keys, never closed in place). Where the kernel has no
// openat2 (before Linux 5.6) the open is a plain one, the family is resolved
// again after it, and a descriptor whose family did not hold still is an
// ORPHAN: closed only while this process has no SQLite connection at all.
// A link that is swapped therefore
// yields ANOTHER family on the next resolution, whose connections and
// descriptors agree; a database replaced by rename yields a new inode under
// the same name, and descriptors of the old files retire under the keys they
// were opened with, which every connection opened through that name holds.
//
// Not covered, and said so: a -wal or -shm inode reachable under two
// different canonical names whose databases are different inodes (a
// hard-linked sidecar; a directory renamed under an open connection whose
// database file is ALSO replaced before the descriptor is opened). SQLite
// itself does not survive those. Nor is this: a directory of the canonical
// name replaced by a symbolic link and put back, both within the
// microseconds between SQLite's canonicalising the name and its open of the
// file (the connection would then be on a file its name never reaches
// again).
//
// database/sql. (*sql.DB).Close does not wait for a driver connection that
// is being discarded after a context was cancelled: that connection is
// closed by whoever holds it, possibly after Close has returned (the third
// review's note; seen 0 times in 3,000 cancelled reads, and such a
// connection has already rolled back). The count therefore does not follow
// the *sql.DB: each driver connection is wrapped, and it is counted out
// only after the driver's own Close of it has returned, whoever calls it
// and whenever (TestCountFollowsTheDriverConnection). That Close has
// returned does not mean SQLite's files are closed: the driver's unix VFS
// defers the close(2) of a descriptor while the process holds locks on the
// inode (closing it would drop them) and closes it later. Reads abandoned
// mid-statement by a cancelled context were seen to leave descriptors open
// with no connection counted, so the ACL and job store readers run detached
// from the request (Detached; TestCancelledReadsLeaveNoDescriptor).

// MaxRetired is how many retired descriptors of one database wait for a
// connection-free moment before OpenRaw refuses to make more.
const MaxRetired = 16

// ErrTooManyRetired is returned by OpenRaw while MaxRetired descriptors wait
// to be closed.
var ErrTooManyRetired = errors.New("too many descriptors wait for a moment without SQLite connections")

// ErrRetired is returned by ReadAt on a descriptor that has been closed.
var ErrRetired = errors.New("descriptor retired")

// ErrNotRegular is returned by OpenRaw for anything but a regular file.
var ErrNotRegular = errors.New("not a regular file")

// ErrMoved is returned by OpenRaw when the family's name no longer reaches
// the family's database file: resolve again.
var ErrMoved = errors.New("the database path reaches another file than when it was resolved")

// ErrIdentity is returned for a connection whose database could not be
// identified: the path kept resolving to another file while it was opened.
var ErrIdentity = errors.New("the database path changed what it reaches while it was opened")

// famKey is one of the two keys of a Family: a canonical name (path != "")
// or an inode.
type famKey struct {
	path     string
	dev, ino uint64
}

// Family is a database as its path resolved at one moment: the canonical
// name and the inode of the database file (0, 0 when there was none).
// Families with a common key share their accounting (Same).
type Family struct {
	path     string
	dev, ino uint64
}

// gate is the process-wide account. One mutex: connections are counted in
// and out once each, descriptors are opened and retired only when a -wal or
// -shm is replaced.
var gate struct {
	mu      sync.Mutex
	conns   map[famKey]int // SQLite driver connections, per key
	total   int            // SQLite driver connections, all databases
	retired []*Raw         // waiting for their keys to have no connection
	raws    map[int]*Raw   // raw descriptors not yet closed, by number
	defers  map[string]uint64
}

// gateIO: shared for a pread, exclusive for the closes.
var gateIO sync.RWMutex

func statNoIntr(path string, st *unix.Stat_t) error {
	err := unix.Stat(path, st)
	for errors.Is(err, unix.EINTR) {
		err = unix.Stat(path, st)
	}
	return err
}

// Canonical is path, made absolute, with every symbolic link resolved, the
// final component included: the name SQLite derives "-wal" and "-shm" from.
// When the file does not exist the directory is resolved as far as it can
// be and the error is returned with that best name.
func Canonical(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path), err
	}
	canon, err := filepath.EvalSymlinks(abs)
	if err == nil {
		return canon, nil
	}
	if dir, derr := filepath.EvalSymlinks(filepath.Dir(abs)); derr == nil {
		return filepath.Join(dir, filepath.Base(abs)), err
	}
	return abs, err
}

// Resolve identifies the database path reaches NOW. With an error (the file
// does not exist, a link loop, ...) the family has the best name and no
// inode; it is still a family (a connection that creates the file is
// counted under the name).
func Resolve(path string) (*Family, error) {
	var err error
	for try := 0; try < 3; try++ {
		var canon string
		if canon, err = Canonical(path); err != nil {
			return &Family{path: canon}, err
		}
		var st unix.Stat_t
		if err = statNoIntr(canon, &st); err == nil {
			return &Family{path: canon, dev: uint64(st.Dev), ino: st.Ino}, nil
		}
		if !errors.Is(err, unix.ENOENT) {
			return &Family{path: canon}, err
		}
		// Removed between the two looks: resolve again.
	}
	canon, _ := Canonical(path)
	return &Family{path: canon}, err
}

// FamilyOf is Resolve without the error.
func FamilyOf(path string) *Family {
	f, _ := Resolve(path)
	return f
}

// FamilyAt is the family of a canonical name and the inode a stat of it has
// just returned (for a caller that has both; see Resolve).
func FamilyAt(canonical string, dev, ino uint64) *Family {
	return &Family{path: canonical, dev: dev, ino: ino}
}

// Key is the canonical name.
func (f *Family) Key() string { return f.path }

// Dev and Ino are the inode of the database file (0, 0: none).
func (f *Family) Dev() uint64 { return f.dev }
func (f *Family) Ino() uint64 { return f.ino }

// Same reports whether the two share a key, and with it their accounting.
func (f *Family) Same(g *Family) bool {
	if f == nil || g == nil {
		return f == g
	}
	return f.path == g.path || (f.ino != 0 && f.ino == g.ino && f.dev == g.dev)
}

func (f *Family) keys() (name, inode famKey, hasInode bool) {
	return famKey{path: f.path}, famKey{dev: f.dev, ino: f.ino}, f.ino != 0
}

// connsLocked is the number of connections counted under either key.
func (f *Family) connsLocked() int {
	name, inode, has := f.keys()
	n := gate.conns[name]
	if has && gate.conns[inode] > n {
		n = gate.conns[inode]
	}
	return n
}

// connect counts one driver connection in under both keys. The returned
// function counts it out and closes what may be closed then.
func (f *Family) connect() (release func()) {
	name, inode, has := f.keys()
	gate.mu.Lock()
	if gate.conns == nil {
		gate.conns = make(map[famKey]int)
	}
	gate.total++
	gate.conns[name]++
	if has {
		gate.conns[inode]++
	}
	gate.mu.Unlock()
	return func() {
		gate.mu.Lock()
		gate.total--
		for _, k := range []famKey{name, inode} {
			if k == inode && !has {
				continue
			}
			if gate.conns[k]--; gate.conns[k] <= 0 {
				delete(gate.conns, k)
			}
		}
		drainLocked()
		gate.mu.Unlock()
	}
}

// --- connections -------------------------------------------------------------

// DB is a *sql.DB whose every driver connection is counted in the gate.
type DB struct {
	*sql.DB
}

// baseDriver is the registered "sqlite" driver. This sql.Open opens nothing.
var baseDriver = sync.OnceValues(func() (driver.Driver, error) {
	db, err := sql.Open("sqlite", "")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return db.Driver(), nil
})

// OpenDB is sql.Open("sqlite", dsn) for the database at path (the path the
// DSN names). It is the only way the tenant API opens SQLite. Like sql.Open
// it opens no connection yet; every connection the pool opens later goes
// through the gate's connector (see "The window between looking and
// opening" above), which resolves path anew each time.
func OpenDB(path, dsn string) (*DB, error) {
	drv, err := baseDriver()
	if err != nil {
		return nil, err
	}
	return &DB{DB: sql.OpenDB(&connector{path: path, dsn: dsn, drv: drv})}, nil
}

// connectTries bounds the attempts of one Connect. One suffices unless the
// path changes what it reaches during the microseconds of an open; a
// database the open itself creates takes two.
const connectTries = 4

type connector struct {
	path, dsn string
	drv       driver.Driver
}

func (c *connector) Driver() driver.Driver { return c.drv }

// innerConn is what the driver's connection implements and the wrapper
// forwards. A driver whose connection lacks one of them is refused rather
// than silently used through a slower or different database/sql path.
type innerConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
	driver.Pinger
	driver.SessionResetter
	driver.Validator
}

func (c *connector) Connect(context.Context) (driver.Conn, error) {
	var why string
	for try := 0; try < connectTries; try++ {
		before, _ := Resolve(c.path)
		release := before.connect()
		dc, err := c.drv.Open(c.dsn)
		if err != nil {
			release()
			return nil, err
		}
		inner, ok := dc.(innerConn)
		if !ok {
			_ = dc.Close()
			release()
			return nil, fmt.Errorf("sqlite driver connection %T lacks an interface the descriptor gate forwards", dc)
		}
		name, err := mainFile(inner)
		after, rerr := Resolve(c.path)
		if err == nil && rerr == nil && name == before.path && *after == *before {
			return &gatedConn{innerConn: inner, release: release}, nil
		}
		// Not the file that was counted: give it back unused.
		_ = inner.Close()
		release()
		switch {
		case err != nil:
			why = "PRAGMA database_list: " + err.Error()
		case rerr != nil:
			why = rerr.Error()
		default:
			why = "resolved to another file during the open"
		}
	}
	return nil, fmt.Errorf("%w (%s)", ErrIdentity, why)
}

// mainFile is the file name SQLite holds for the main database of a
// connection: the canonical name its -wal and -shm names are made from.
func mainFile(c driver.QueryerContext) (string, error) {
	rows, err := c.QueryContext(context.Background(), "PRAGMA database_list", nil)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	vals := make([]driver.Value, len(rows.Columns()))
	for {
		if err := rows.Next(vals); err != nil {
			if err == io.EOF {
				return "", errors.New("no main database")
			}
			return "", err
		}
		if len(vals) < 3 {
			return "", errors.New("unexpected shape")
		}
		if n, _ := vals[1].(string); n != "main" {
			continue
		}
		switch f := vals[2].(type) {
		case string:
			return f, nil
		case []byte:
			return string(f), nil
		}
		return "", errors.New("no file name")
	}
}

// gatedConn is a driver connection counted in the gate until its Close has
// returned.
type gatedConn struct {
	innerConn
	once    sync.Once
	release func()
}

// Close closes the driver connection (SQLite closes its descriptors) and
// only then counts it out.
func (c *gatedConn) Close() error {
	err := c.innerConn.Close()
	c.once.Do(c.release)
	return err
}

// --- raw descriptors ----------------------------------------------------------

// Raw is a read-only descriptor of one inode of a family. It has no Close:
// see Family.Retire.
type Raw struct {
	fam      *Family
	fd       int
	dev, ino uint64
	orphan   bool // its family is not known: waits for no connection at all
	closed   bool // under gateIO
	retired  bool // under gate.mu
}

// connsLocked is the number of connections that keep the descriptor open.
func (r *Raw) connsLocked() int {
	if r.orphan {
		return gate.total
	}
	return r.fam.connsLocked()
}

// noOpenat2 is set once openat2 has answered ENOSYS (and by tests).
var noOpenat2 atomic.Bool

// openExact opens path read-only without blocking. exact: no symbolic link
// was followed, in any component.
func openExact(path string) (fd int, exact bool, err error) {
	const flags = unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK
	if !noOpenat2.Load() {
		how := unix.OpenHow{Flags: flags, Resolve: unix.RESOLVE_NO_SYMLINKS}
		fd, err = unix.Openat2(unix.AT_FDCWD, path, &how)
		// EAGAIN: a rename raced with the walk; the kernel asks for a retry.
		for try := 0; try < 8 && (errors.Is(err, unix.EINTR) || errors.Is(err, unix.EAGAIN)); try++ {
			fd, err = unix.Openat2(unix.AT_FDCWD, path, &how)
		}
		switch {
		case err == nil:
			return fd, true, nil
		case errors.Is(err, unix.ELOOP):
			return -1, true, ErrMoved // a component is a symbolic link now
		case !errors.Is(err, unix.ENOSYS):
			return -1, true, err
		}
		noOpenat2.Store(true)
	}
	fd, err = unix.Open(path, flags, 0)
	for errors.Is(err, unix.EINTR) {
		fd, err = unix.Open(path, flags, 0)
	}
	return fd, false, err
}

// Dev and Ino identify the inode the descriptor is of.
func (r *Raw) Dev() uint64 { return r.dev }
func (r *Raw) Ino() uint64 { return r.ino }

// OpenRaw opens path (a file of this family: its database, "-wal" or "-shm"
// beside the canonical name) read-only, without following a final symbolic
// link and without blocking. Errors are bare errnos (unix.ENOENT, ...),
// ErrNotRegular, ErrMoved or ErrTooManyRetired.
func (f *Family) OpenRaw(path string) (*Raw, error) {
	// gate.mu across the open: the bound is exact, and the descriptor is in
	// gate.raws from the instant it exists. The open cannot block (a regular
	// file, O_NONBLOCK), so this delays a connection by microseconds.
	gate.mu.Lock()
	defer gate.mu.Unlock()
	drainLocked()
	waiting := 0
	for _, r := range gate.retired {
		if r.fam.Same(f) {
			waiting++
		}
	}
	if waiting >= MaxRetired {
		return nil, ErrTooManyRetired
	}
	fd, exact, err := openExact(path)
	if err != nil {
		return nil, err
	}
	r := &Raw{fam: f, fd: fd}
	if gate.raws == nil {
		gate.raws = make(map[int]*Raw)
	}
	gate.raws[fd] = r
	var st unix.Stat_t
	err = unix.Fstat(fd, &st)
	for errors.Is(err, unix.EINTR) {
		err = unix.Fstat(fd, &st)
	}
	if err == nil && st.Mode&unix.S_IFMT != unix.S_IFREG {
		err = ErrNotRegular
	}
	// Is the family still what its name reaches, after the open as before
	// it? (With an exact open the name key holds either way; without one a
	// descriptor that fails this is of a file of an unknown family.)
	now, rerr := Resolve(f.path)
	if rerr != nil && !(errors.Is(rerr, unix.ENOENT) && f.ino == 0) || *now != *f {
		r.orphan = !exact
		if err == nil {
			err = ErrMoved
		}
	}
	if err != nil {
		retireLocked(r) // never closed here
		return nil, err
	}
	r.dev, r.ino = uint64(st.Dev), st.Ino
	return r, nil
}

// ReadAt is pread(2). It never overlaps the close of the descriptor: after
// the close it returns ErrRetired.
func (r *Raw) ReadAt(p []byte, off int64) (int, error) {
	gateIO.RLock()
	defer gateIO.RUnlock()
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
// of this process is counted under a key of the family it was opened
// through (for an orphan: no connection at all), else when the last one has
// closed. Retire never blocks on a
// connection; nil and a second call are no-ops.
func Retire(r *Raw) {
	if r == nil {
		return
	}
	gate.mu.Lock()
	retireLocked(r)
	gate.mu.Unlock()
}

func retireLocked(r *Raw) {
	if !r.retired {
		r.retired = true
		gate.retired = append(gate.retired, r)
		if r.connsLocked() != 0 {
			if gate.defers == nil {
				gate.defers = make(map[string]uint64)
			}
			gate.defers[r.fam.path]++
		}
	}
	drainLocked()
}

// drainLocked closes every retired descriptor whose family has no
// connection. gate.mu is held: no connection can be counted in until it
// returns.
func drainLocked() {
	any := false
	for _, r := range gate.retired {
		if r.connsLocked() == 0 {
			any = true
			break
		}
	}
	if !any {
		return
	}
	gateIO.Lock() // waits for the preads in flight (microseconds); none can start
	keep := gate.retired[:0]
	for _, r := range gate.retired {
		if r.connsLocked() == 0 {
			closeRaw(r)
		} else {
			keep = append(keep, r)
		}
	}
	for i := len(keep); i < len(gate.retired); i++ {
		gate.retired[i] = nil
	}
	gate.retired = keep
	gateIO.Unlock()
}

// RawClose describes one close(2) of a raw descriptor, for ObserveRawCloses.
type RawClose struct {
	// Family is the family the descriptor was opened through.
	Family *Family
	FD     int
	// Conns is the number of SQLite connections of this process counted
	// under a key of the family at the close. The rule is that it is 0.
	Conns int
	// RawFDs are the open raw descriptors of the family (Same), FD included.
	RawFDs []int
}

var closeObserver atomic.Pointer[func(RawClose)]

// ObserveRawCloses installs fn (nil: none), called before every close(2) of
// a raw descriptor with the gate's mutex held, and returns the previous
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
// the tenant API. Callers hold gate.mu and the exclusive side of gateIO.
func closeRaw(r *Raw) {
	if r.closed {
		return
	}
	if obs := closeObserver.Load(); obs != nil {
		ev := RawClose{Family: r.fam, FD: r.fd, Conns: r.connsLocked()}
		for fd, o := range gate.raws {
			if o.fam.Same(r.fam) {
				ev.RawFDs = append(ev.RawFDs, fd)
			}
		}
		(*obs)(ev)
	}
	r.closed = true
	_ = unix.Close(r.fd)
	delete(gate.raws, r.fd)
}

// GateStats is the gate's state for one family (everything that shares a
// key with it) now.
type GateStats struct {
	Conns   int // SQLite driver connections open
	Retired int // descriptors waiting to be closed
	Open    int // raw descriptors open, the retired ones included
	// Deferred counts the retirements so far, of descriptors opened through
	// this canonical name, that could not be closed at once because a
	// connection was open.
	Deferred uint64
	// RawFDs are the numbers of the open raw descriptors.
	RawFDs []int
}

// Stats returns the family's state.
func (f *Family) Stats() GateStats {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	st := GateStats{Conns: f.connsLocked(), Deferred: gate.defers[f.path]}
	for fd, r := range gate.raws {
		if !r.fam.Same(f) {
			continue
		}
		st.Open++
		if r.retired {
			st.Retired++
		}
		st.RawFDs = append(st.RawFDs, fd)
	}
	return st
}
