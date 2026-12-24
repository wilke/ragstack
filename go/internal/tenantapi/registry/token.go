package registry

import (
	"bytes"
	"errors"
	"io"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// The change token (plan 4.4, "Corrected by the registry freshness fix").
//
// A token is a string sampled BEFORE the read it is published with. A later
// sample that is equal to a published, SETTLED token proves that the
// registry a reader would see now is the one the published snapshot was read
// from, so nothing is read. Anything else (a different token, a token that
// is not settled, a state marked "in flux", an error while sampling) costs
// one refresh: the token only ever errs towards "changed".
//
// What it records for SQLite:
//
//   - the database file and the -wal: presence, inode, size, mtime, ctime;
//   - the first 32 bytes of the -wal (magic, page size, checkpoint sequence,
//     salts);
//   - the WAL-INDEX HEADER: the inode of the -shm and the first of the two
//     48-byte header copies at its start (iChange, mxFrame, nPage, the
//     running frame checksum, the salts).
//
// For the JSON backend: the registry file and its lifecycle sidecar.
//
// Why the wal-index header. A WAL commit is: write the frames to the -wal
// (its size and mtime move HERE), fsync the -wal, and only then, as the last
// step, write the wal-index header, which is what makes the commit visible
// to readers. While the writer sits in that fsync (85 ms and more is
// ordinary on a loaded array) the files already look "written" but a reader
// still gets the old content. A token of file metadata alone, sampled then,
// was published with the old content and stayed equal after the commit
// completed: the commit was missed until the next write (review finding F1;
// 99 of 100 commits at an 85 ms fsync). The header is the very thing a
// reader's view is computed from, so it is in the token.
//
// The proof. Let T be a published settled token, sampled from time a on, L
// the read that followed it, and T' an equal token sampled later.
//
//  1. No write() reached the database file or the -wal between a and T'.
//     A write stamps its file with the kernel's current time. Before the
//     file's stat in T it makes T unsettled (the stamp is within a tick of
//     a); after it, it is later than every timestamp recorded in T, so the
//     file's record in T' differs. This is the only step that reads clocks:
//     it needs a timestamp granularity below settleMargin, and nothing
//     about how long any write or fsync takes.
//  2. A reader's view is a function of the bytes of those two files and of
//     the wal-index header (mxFrame and the salts say which frames count).
//     By 1 the bytes are constant, so the view can only move with the
//     header.
//  3. With constant files the header has two possible moves: the ONE commit
//     whose frames were all written before a completes (mxFrame rises to the
//     last frame, iChange + 1), and a recovery by the first connection to
//     open (mxFrame becomes the last valid commit frame, iChange 0). Any
//     other move (a new commit, a WAL restart, a checkpoint) writes a file
//     and falls under 1. mxFrame never decreases under these moves, so the
//     header cannot leave the value recorded in T and return to it with a
//     different mxFrame in between: the header L read under, the one in T
//     and the one in T' give the same view.
//
// So a commit that completed before T' was sampled is in the snapshot, and
// a commit still in its fsync when T was sampled changes the header when it
// completes, whenever that is.
//
// States:
//
//   - -shm absent, -wal absent or empty: no connection has the database open
//     in WAL mode (the first to open creates the -shm, the last to close
//     removes it after its checkpoint), or the database is in a rollback
//     journal mode. The database file's record decides. Rollback modes are
//     covered by it: there the writer holds the EXCLUSIVE file lock from its
//     first write to the database file until the journal is gone, so a
//     reader cannot read between "file written" and "commit visible"; it
//     waits (busy_timeout) or fails.
//   - -shm present, both header copies equal and initialised: as above.
//   - IN FLUX, never settled, refreshed on every call: the two header copies
//     differ (a writer is between its two memcpy), the header is not
//     initialised, the -shm is shorter than the header (the first connection
//     truncates it before recovery), the -shm or -wal changed under the
//     sample, or a non-empty -wal has no -shm (a writer in EXCLUSIVE locking
//     mode keeps its wal-index in heap memory, where it cannot be seen; the
//     Python stores never set that mode; it is also the instant between the
//     two unlinks of a last close).
//
// An EMPTY -wal counts as an absent one, and its timestamps are not
// recorded: every connection that closes last removes the -wal and the next
// one to open (this reader included) creates it empty, without any commit.
// A commit makes the -wal non-empty, and a -wal can only become empty or
// absent again through a checkpoint, which wrote the database file.
//
// The reader's own files. A mode=ro connection still creates the -shm and an
// empty -wal when it is the first to open, truncates and rebuilds the -shm
// (recovery), and writes read marks behind the header. None of that is in
// the token: no size or timestamp of the -shm is recorded, the read marks
// lie after the bytes read, and a recovery of an unchanged -wal writes the
// same header every time. After a write the reader therefore refreshes at
// most twice more (the -shm appeared; iChange was reset by its recovery) and
// then not at all (TestSteadyStateReadsNothing).
//
// Settled. A token is trusted as evidence of "unchanged" only when every
// timestamp in it is older than its sampling time minus settleMargin (step
// 1). That also covers what the header cannot: two commits inside one
// clock tick by a connection per operation, which leave no -wal, no -shm
// and possibly an identical database file record. Every request refreshes
// until a refresh samples a settled token, i.e. for settleMargin after the
// last write and once more. Refreshes are single-flight.
//
// Limits. Step 1 needs file timestamps taken from the clock this process
// reads: a local file system. A backward step of the system clock larger
// than the margin voids it. Reading the header with pread needs a file
// system whose read() sees what another process stored through a shared
// mapping (every local Linux file system and tmpfs; SQLite's WAL mode needs
// the same of mmap). Removing the -shm of a database that a process still
// has open hides that process's commits (and corrupts the database for
// SQLite itself). The periodic reload (REGISTRY_RELOAD_SECONDS) ignores the
// token and is the backstop for all of these.
//
// What is opened. The -wal, read-only, for one 32-byte read. The -shm,
// read-only, for one 96-byte pread per sample: never mapped, never locked,
// never written. The database file is never opened here. The -shm
// descriptor is KEPT between samples and closed only when the path no longer
// names its inode, and then not while this reader has its SQLite connection
// open (walProbe.reap): closing any descriptor of a file drops all POSIX
// locks this process holds on it, and SQLite's are on the database file and
// the -shm. Nothing is used to decide whether to open the database (the rule
// of step P6 stands: the open itself is the test).

// settleMargin is how much older than its sampling time every timestamp of a
// token must be before the token is trusted. The kernel tick is at most
// 10 ms (CONFIG_HZ >= 100).
const settleMargin = 100 * time.Millisecond

// coarseMargin applies when every timestamp in the token is a whole second:
// a file system that stores no finer time (2 s on some).
const coarseMargin = 2500 * time.Millisecond

const walHeaderSize = 32

// The wal-index header: two copies of a 48-byte WalIndexHdr at the start of
// the -shm (SQLite's wal.c; the file format document, "WAL-index header").
// A writer stores the second copy first, then the first; a reader that
// finds them different is looking at a header being written.
const (
	shmHdrCopy = 48
	shmHdrSize = 2 * shmHdrCopy
	shmIsInit  = 12 // WalIndexHdr.isInit: 1 once the header is valid
)

// tokenBuilder accumulates one token.
type tokenBuilder struct {
	at     time.Time
	b      []byte
	newest int64 // latest timestamp recorded, UnixNano
	subSec bool  // some timestamp has a sub-second part
	flux   bool  // a state that is refreshed on every call: never settled
	err    error // something could not be sampled at all
	buf    [320]byte
}

func (tb *tokenBuilder) start() {
	tb.at = time.Now()
	tb.b = tb.buf[:0]
}

func (tb *tokenBuilder) stamp(ts unix.Timespec) {
	ns := ts.Sec*1e9 + ts.Nsec
	if ns > tb.newest {
		tb.newest = ns
	}
	if ts.Nsec != 0 {
		tb.subSec = true
	}
	tb.b = strconv.AppendInt(tb.b, ns, 36)
}

func statNoIntr(path string, st *unix.Stat_t) error {
	err := unix.Stat(path, st)
	for errors.Is(err, unix.EINTR) {
		err = unix.Stat(path, st)
	}
	return err
}

// stat records path: "-" when it does not exist, and also, with emptyIsAbsent,
// when it is empty (then its timestamps are not recorded either).
func (tb *tokenBuilder) stat(path string, emptyIsAbsent bool) (size int64, exists bool) {
	var st unix.Stat_t
	if err := statNoIntr(path, &st); err != nil {
		if errors.Is(err, unix.ENOENT) {
			tb.b = append(tb.b, "-|"...)
			return 0, false
		}
		tb.fail(err)
		return 0, false
	}
	if emptyIsAbsent && st.Size == 0 {
		tb.b = append(tb.b, "-|"...)
		return 0, false
	}
	tb.b = strconv.AppendUint(tb.b, st.Ino, 36)
	tb.b = append(tb.b, ':')
	tb.b = strconv.AppendInt(tb.b, st.Size, 36)
	tb.b = append(tb.b, ':')
	tb.stamp(st.Mtim)
	tb.b = append(tb.b, ':')
	tb.stamp(st.Ctim)
	tb.b = append(tb.b, '|')
	return st.Size, true
}

func (tb *tokenBuilder) hex(p []byte) {
	const digits = "0123456789abcdef"
	for _, c := range p {
		tb.b = append(tb.b, digits[c>>4], digits[c&15])
	}
}

// head records the first n bytes of path (n <= 64).
func (tb *tokenBuilder) head(path string, n int) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	for errors.Is(err, unix.EINTR) {
		fd, err = unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	}
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			tb.inFlux('w') // removed since the stat: a change in progress
			return
		}
		tb.fail(err)
		return
	}
	var buf [64]byte
	got, err := unix.Pread(fd, buf[:n], 0)
	for errors.Is(err, unix.EINTR) {
		got, err = unix.Pread(fd, buf[:n], 0)
	}
	_ = unix.Close(fd)
	if err != nil {
		tb.fail(err)
		return
	}
	tb.hex(buf[:got])
	tb.b = append(tb.b, '|')
}

// inFlux marks a state no token may be trusted in (token.go, States).
func (tb *tokenBuilder) inFlux(why byte) {
	tb.flux = true
	tb.b = append(tb.b, '~', why, '|')
}

// fail records that part of the token could not be sampled.
func (tb *tokenBuilder) fail(err error) {
	if tb.err == nil {
		tb.err = err
	}
	tb.b = append(tb.b, '!')
	var en unix.Errno
	if errors.As(err, &en) {
		tb.b = strconv.AppendInt(tb.b, int64(en), 10)
	}
	tb.b = append(tb.b, '|')
}

// finish returns the token, whether it is settled, and the first sampling
// error. A token returned with an error is never settled.
func (tb *tokenBuilder) finish() (string, bool, error) {
	margin := settleMargin
	if !tb.subSec {
		margin = coarseMargin
	}
	settled := tb.err == nil && !tb.flux && tb.at.UnixNano()-tb.newest > int64(margin)
	return string(tb.b), settled, tb.err
}

// shmFile is the kept read-only descriptor of one -shm inode.
type shmFile struct {
	f        *os.File
	dev, ino uint64
}

// walProbe samples the token of one SQLite database. It keeps the -shm
// descriptor (see "What is opened" above).
type walProbe struct {
	path string // the database file
	cur  atomic.Pointer[shmFile]

	mu      sync.Mutex // guards replacing cur, and retired
	retired []*os.File // descriptors of inodes the path no longer names
}

func newWALProbe(path string) *walProbe { return &walProbe{path: path} }

// token is the token of the database (token.go).
func (p *walProbe) token() (string, bool, error) {
	var tb tokenBuilder
	tb.start()
	tb.stat(p.path, false)
	walSize, wal := tb.stat(p.path+"-wal", true)
	if wal && walSize >= walHeaderSize {
		tb.head(p.path+"-wal", walHeaderSize)
	}
	p.shm(&tb, wal)
	return tb.finish()
}

// shm records the wal-index header.
func (p *walProbe) shm(tb *tokenBuilder, walHasContent bool) {
	path := p.path + "-shm"
	var st unix.Stat_t
	if err := statNoIntr(path, &st); err != nil {
		if !errors.Is(err, unix.ENOENT) {
			tb.fail(err)
			return
		}
		p.retire(nil)
		if walHasContent {
			// Frames without a shared wal-index: it is in a writer's heap
			// (EXCLUSIVE locking mode), or the last close is in progress.
			tb.inFlux('x')
			return
		}
		tb.b = append(tb.b, "-|"...)
		return
	}
	sf := p.cur.Load()
	if sf == nil || sf.ino != st.Ino || sf.dev != uint64(st.Dev) {
		var err error
		if sf, err = p.reopen(path); err != nil {
			if errors.Is(err, unix.ENOENT) || errors.Is(err, errShmChanged) {
				tb.inFlux('r') // replaced or removed since the stat
				return
			}
			tb.fail(err)
			return
		}
	}
	var buf [shmHdrSize]byte
	n, err := sf.f.ReadAt(buf[:], 0)
	switch {
	case n == shmHdrSize:
	case errors.Is(err, os.ErrClosed):
		tb.inFlux('r') // retired by a concurrent sample
		return
	case err == nil || errors.Is(err, io.EOF):
		tb.inFlux('s') // shorter than a header: truncated for recovery
		return
	default:
		tb.fail(err)
		return
	}
	first, second := buf[:shmHdrCopy], buf[shmHdrCopy:]
	if !bytes.Equal(first, second) {
		tb.inFlux('t') // being written
		return
	}
	if first[shmIsInit] != 1 {
		tb.inFlux('i') // not initialised (yet)
		return
	}
	tb.b = strconv.AppendUint(tb.b, st.Ino, 36)
	tb.b = append(tb.b, ':')
	tb.hex(first)
	tb.b = append(tb.b, '|')
}

var errShmChanged = errors.New("-shm is not a regular file or changed while it was opened")

// reopen makes the kept descriptor one of the file path names now.
func (p *walProbe) reopen(path string) (*shmFile, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		var pe *os.PathError
		if errors.As(err, &pe) {
			return nil, pe.Err
		}
		return nil, err
	}
	fi, err := f.Stat()
	st, ok := (*syscall.Stat_t)(nil), false
	if err == nil {
		st, ok = fi.Sys().(*syscall.Stat_t)
	}
	if err != nil || !ok || !fi.Mode().IsRegular() {
		p.mu.Lock()
		p.retired = append(p.retired, f) // never closed here
		p.mu.Unlock()
		if err == nil {
			err = errShmChanged
		}
		return nil, err
	}
	sf := &shmFile{f: f, dev: uint64(st.Dev), ino: st.Ino}
	p.retire(sf)
	return sf, nil
}

// retire replaces the kept descriptor by sf (nil: none). The old one is not
// closed here: see reap.
func (p *walProbe) retire(sf *shmFile) {
	if sf == nil && p.cur.Load() == nil {
		return
	}
	p.mu.Lock()
	if old := p.cur.Swap(sf); old != nil {
		p.retired = append(p.retired, old.f)
	}
	p.mu.Unlock()
}

// reap closes the descriptors of -shm inodes the path no longer names; with
// all, the kept one too. Closing a descriptor drops every POSIX lock this
// process holds on that inode, SQLite's included, so the caller must not
// have a SQLite connection to the database open: sqliteSource calls it
// before it opens one, under the mutex that serialises its reads.
func (p *walProbe) reap(all bool) {
	p.mu.Lock()
	if all {
		if old := p.cur.Swap(nil); old != nil {
			p.retired = append(p.retired, old.f)
		}
	}
	old := p.retired
	p.retired = nil
	p.mu.Unlock()
	for _, f := range old {
		_ = f.Close()
	}
}

// filesToken is the token of files that are replaced by rename on every
// write (the JSON registry and its sidecar).
func filesToken(paths ...string) (string, bool, error) {
	var tb tokenBuilder
	tb.start()
	for _, p := range paths {
		tb.stat(p, false)
	}
	return tb.finish()
}
