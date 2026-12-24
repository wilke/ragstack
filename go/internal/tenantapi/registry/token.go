package registry

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ragstack/ragstack/internal/tenantapi/sqliteread"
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
//     initialised or its checksum is wrong, the -shm is shorter than the header (the first connection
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
// Which files. The configured path is a NAME, and what it reaches can change
// while the process runs (a symbolic link in it re-pointed, a directory
// swapped). Every sample therefore resolves it anew, every symbolic link
// included, to the canonical name SQLite itself would use, and samples the
// database THAT name reaches and the "-wal" and "-shm" beside it: for a
// symbolic link to the database file those are beside the link's target,
// not beside the link. The canonical name is part of
// the token, so a path that reaches another database is a changed token,
// and the next read opens whatever the path reaches then. A path that
// reaches nothing (a dangling link, a missing file) is a token of absent
// files; the read that follows fails and the registry is unavailable until
// the path reaches a database again.
//
// Resolving costs one lstat per path component, more than the rest of a
// sample together, so the last resolution is kept, and USED only after this
// sample has proved, without resolving, that the files it is about to look
// at are the right ones:
//
//   - The final component of the configured path is not a symbolic link (one
//     lstat, which is also the token's record of the database: a regular
//     file, the inode of the kept resolution). Then "<path>-wal" and
//     "<path>-shm" are, by the same walk through the same directories, the
//     files beside the database the path reaches, whatever links the
//     directories pass through and whatever they are called. The sidecars
//     are sampled through the CONFIGURED path; the kept canonical name is
//     used only to open a descriptor (below), where a stale one is refused.
//   - The path IS a symbolic link to the database file: the configured path
//     and the kept canonical name reach the same inode now (two stats, the
//     second being the token's record), and that inode has exactly one
//     link. A file with one link has one directory entry, so the kept name
//     reaches that entry and the files beside it are SQLite's. A linked
//     database with more than one hard link is resolved in full on every
//     sample.
//
// Anything else (another inode, no file, a failed stat) discards the kept
// resolution and resolves in full, in the same sample. So does the next
// sample after a descriptor could not be opened through the kept name: the
// open follows no symbolic link in any component (openat2), so a name that
// has stopped being canonical opens nothing (sqliteread.ErrMoved), and a
// file that is not the one just sampled is not used.
//
// What is opened. The -wal and the -shm, read-only, for one pread each per
// sample (32 and 96 bytes): never mapped, never locked, never written. The
// database file is never opened here. Both descriptors are KEPT between
// samples, each for as long as its path names its inode, so an unchanged
// check opens and closes nothing. Nothing is used to decide whether to open
// the database (the rule of step P6 stands: the open itself is the test).
//
// What is closed: nothing, here. Closing any descriptor of a file drops
// every POSIX lock this PROCESS holds on that file, and SQLite's (the
// registry reader's read mark, the lifecycle writer's write lock) are on the
// database file and the -shm. A descriptor this probe no longer wants is
// handed to the descriptor gate (sqliteread, gate.go), which closes it only
// while no SQLite connection of this process is open on the database the
// descriptor was opened beside (identified at its open by canonical name
// and by inode, never by the configured path), and never during a pread.
// While sqliteread.MaxRetired descriptors wait there (a connection has been
// open without a break while the -wal or -shm was replaced that often), the
// probe opens no new one and reports IN FLUX ('f'): the registry is read on
// every call until the gate has drained. That state is counted
// (Stats.GateFullSamples, Stats.GateFull) and logged when it is entered and
// when it is left.
//
// The wal-index header is used only if SQLite itself would use it: both
// copies equal, isInit set, and aCksum correct (walIndexTryHdr). Anything
// else is IN FLUX.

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
	// WalIndexHdr.aCksum: the checksum of the 40 bytes before it.
	shmCksumOff = 40
)

// tokenBuilder accumulates one token.
type tokenBuilder struct {
	at     time.Time
	b      []byte
	newest int64 // latest timestamp recorded, UnixNano
	subSec bool  // some timestamp has a sub-second part
	flux   bool  // a state that is refreshed on every call: never settled
	err    error // something could not be sampled at all
	buf    [768]byte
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
// when it is empty (then its timestamps are not recorded either). present is
// false in both cases and when the stat failed.
func (tb *tokenBuilder) stat(path string, emptyIsAbsent bool) (st unix.Stat_t, present bool) {
	if err := statNoIntr(path, &st); err != nil {
		if errors.Is(err, unix.ENOENT) {
			tb.b = append(tb.b, "-|"...)
			return st, false
		}
		tb.fail(err)
		return st, false
	}
	if emptyIsAbsent && st.Size == 0 {
		tb.b = append(tb.b, "-|"...)
		return st, false
	}
	tb.record(&st)
	return st, true
}

// name records the canonical name of the database.
func (tb *tokenBuilder) name(canon string) {
	tb.b = append(tb.b, canon...)
	tb.b = append(tb.b, '|')
}

// record records a file that is present.
func (tb *tokenBuilder) record(st *unix.Stat_t) {
	tb.b = strconv.AppendUint(tb.b, uint64(st.Dev), 36)
	tb.b = append(tb.b, '.')
	tb.b = strconv.AppendUint(tb.b, st.Ino, 36)
	tb.b = append(tb.b, ':')
	tb.b = strconv.AppendInt(tb.b, st.Size, 36)
	tb.b = append(tb.b, ':')
	tb.stamp(st.Mtim)
	tb.b = append(tb.b, ':')
	tb.stamp(st.Ctim)
	tb.b = append(tb.b, '|')
}

func (tb *tokenBuilder) hex(p []byte) {
	const digits = "0123456789abcdef"
	for _, c := range p {
		tb.b = append(tb.b, digits[c>>4], digits[c&15])
	}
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

// walProbe samples the token of one SQLite database. It keeps one read-only
// descriptor of the -wal and one of the -shm (see "What is opened" above),
// each of the inode its path named when it was last looked at.
type walProbe struct {
	path string // the configured database path, absolute; resolved per sample
	log  *slog.Logger

	mu       sync.Mutex // serialises replacing a kept descriptor
	wal, shm atomic.Pointer[sqliteread.Raw]
	// res is the last resolution of path ("Which files"): a hint that every
	// sample proves before it uses it.
	res atomic.Pointer[resolution]

	// The fallback state of the descriptor bound ('f').
	fullSamples atomic.Uint64 // samples that could not have a descriptor
	full        atomic.Bool   // the last sample that needed one was refused
	fullMu      sync.Mutex    // the fields below
	fullSince   time.Time
	fullAtEnter uint64    // fullSamples when the state was entered
	fullLogAt   time.Time // the last "entered" line
	fullLogged  bool      // the current episode's entry was logged
	fullQuiet   uint64    // episodes not logged since fullLogAt
}

type resolution struct {
	canon    string // the canonical name
	dev, ino uint64 // the database it reached
	viaLink  bool   // the configured path's final component is a symbolic link
}

// resolve starts the token: the canonical name of the path and the record
// of the database it reaches. side is the name the -wal and -shm are
// SAMPLED beside; canon the one a descriptor is opened beside ("Which
// files").
func (p *walProbe) resolve(tb *tokenBuilder) (canon, side string, dbst unix.Stat_t, present bool) {
	if c := p.res.Load(); c != nil {
		var via unix.Stat_t
		if c.viaLink {
			// One link, one directory entry: both names reach it.
			if statNoIntr(p.path, &via) == nil && via.Nlink == 1 && via.Ino == c.ino && uint64(via.Dev) == c.dev {
				tb.name(c.canon)
				dbst, present = tb.stat(c.canon, false)
				if present && dbst.Ino == via.Ino && dbst.Dev == via.Dev && dbst.Nlink == 1 {
					return c.canon, c.canon, dbst, true
				}
			}
		} else {
			// The path's last component is the file: its sidecars are
			// beside it, by the same walk.
			err := unix.Lstat(p.path, &via)
			for errors.Is(err, unix.EINTR) {
				err = unix.Lstat(p.path, &via)
			}
			if err == nil && via.Mode&unix.S_IFMT == unix.S_IFREG && via.Ino == c.ino && uint64(via.Dev) == c.dev {
				tb.name(c.canon)
				tb.record(&via)
				return c.canon, p.path, via, true
			}
		}
		p.res.Store(nil)
		*tb = tokenBuilder{}
		tb.start()
	}
	canon, err := sqliteread.Canonical(p.path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		var en unix.Errno
		if !errors.As(err, &en) {
			en = unix.EIO
		}
		tb.fail(en)
	}
	tb.name(canon)
	dbst, present = tb.stat(canon, false)
	if err == nil && present {
		// Is the final component of the configured path the file itself?
		var via unix.Stat_t
		if lerr := unix.Lstat(p.path, &via); lerr == nil {
			switch {
			case via.Mode&unix.S_IFMT == unix.S_IFREG && via.Ino == dbst.Ino && via.Dev == dbst.Dev:
				p.res.Store(&resolution{canon: canon, dev: uint64(dbst.Dev), ino: dbst.Ino})
			case via.Mode&unix.S_IFMT == unix.S_IFLNK && dbst.Nlink == 1:
				p.res.Store(&resolution{canon: canon, dev: uint64(dbst.Dev), ino: dbst.Ino, viaLink: true})
			}
		}
	}
	return canon, canon, dbst, present
}

// fullLogGap is the least time between two "entered" lines.
const fullLogGap = time.Minute

func newWALProbe(path string, log *slog.Logger) *walProbe {
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &walProbe{path: path, log: log}
}

// family is the gate's family of the database the path reaches now.
func (p *walProbe) family() *sqliteread.Family { return sqliteread.FamilyOf(p.path) }

// token is the token of the database (token.go).
func (p *walProbe) token() (string, bool, error) {
	var tb tokenBuilder
	tb.start()
	// The canonical name as of THIS sample ("Which files").
	canon, side, dbst, present := p.resolve(&tb)
	var fam *sqliteread.Family
	if present {
		fam = sqliteread.FamilyAt(canon, uint64(dbst.Dev), dbst.Ino)
	} else {
		fam = sqliteread.FamilyAt(canon, 0, 0)
	}
	refused := false
	st, wal := tb.stat(side+"-wal", true)
	switch {
	case !wal:
		p.drop(&p.wal)
	case st.Size >= walHeaderSize:
		refused = p.walHead(&tb, fam, canon+"-wal", &st) || refused
	}
	refused = p.shmHead(&tb, fam, side+"-shm", canon+"-shm", wal) || refused
	p.noteFull(refused, fam)
	return tb.finish()
}

// noteFull keeps the account of the fallback state and logs its edges: one
// WARN when it is entered (at most one a minute; episodes in between are
// counted and reported with the next line) and one line when an episode
// whose entry was logged ends. Nothing is logged that the start-up lines do
// not already carry: the registry path and counts.
func (p *walProbe) noteFull(refused bool, fam *sqliteread.Family) {
	if refused {
		p.fullSamples.Add(1)
	}
	if p.full.Load() == refused {
		return
	}
	p.fullMu.Lock()
	defer p.fullMu.Unlock()
	if !p.full.CompareAndSwap(!refused, refused) {
		return
	}
	now := time.Now()
	gs := fam.Stats()
	if refused {
		p.fullSince, p.fullAtEnter = now, p.fullSamples.Load()-1
		if !p.fullLogAt.IsZero() && now.Sub(p.fullLogAt) < fullLogGap {
			p.fullLogged = false
			p.fullQuiet++
			return
		}
		p.log.Warn("collection registry: change check degraded: descriptors of replaced -wal/-shm "+
			"files wait for a moment without an open SQLite connection of this process and the "+
			"bound is reached; the registry is read on every request until they are closed",
			"registry", "sqlite:"+p.path, "waiting", gs.Retired, "bound", sqliteread.MaxRetired,
			"connections", gs.Conns, "raw_descriptors", gs.Open,
			"episodes_not_logged", p.fullQuiet)
		p.fullLogAt, p.fullLogged, p.fullQuiet = now, true, 0
		return
	}
	if !p.fullLogged {
		return
	}
	p.log.Warn("collection registry: change check back to normal: the waiting descriptors were closed",
		"registry", "sqlite:"+p.path, "after", now.Sub(p.fullSince).Round(time.Millisecond).String(),
		"samples_degraded", p.fullSamples.Load()-p.fullAtEnter,
		"waiting", gs.Retired, "connections", gs.Conns, "raw_descriptors", gs.Open)
}

// errChanged: the path names another inode than the stat of this sample saw.
var errChanged = errors.New("replaced while it was sampled")

// hold returns the kept descriptor of the inode st describes, which path (a
// file beside fam's canonical name) named a moment ago. A descriptor it
// opens belongs to fam, the family of THIS sample; a kept one stays in the
// family it was opened through. It never makes a second descriptor of an inode it
// already holds: the replacement runs under p.mu and looks again first. A
// descriptor it replaces is retired, never closed here (sqliteread, gate.go).
func (p *walProbe) hold(fam *sqliteread.Family, slot *atomic.Pointer[sqliteread.Raw], path string, st *unix.Stat_t) (*sqliteread.Raw, error) {
	same := func(r *sqliteread.Raw, st *unix.Stat_t) bool {
		return r != nil && r.Ino() == st.Ino && r.Dev() == uint64(st.Dev)
	}
	if r := slot.Load(); same(r, st) {
		return r, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	cur := slot.Load()
	if same(cur, st) {
		return cur, nil // another sample replaced it meanwhile
	}
	if cur != nil {
		// Is it this sample's stat that is out of date? Then the kept
		// descriptor is the right one and nothing is opened.
		var now unix.Stat_t
		if err := statNoIntr(path, &now); err != nil {
			if errors.Is(err, unix.ENOENT) {
				sqliteread.Retire(slot.Swap(nil))
			}
			return nil, err
		}
		if same(cur, &now) {
			return nil, errChanged
		}
	}
	r, err := fam.OpenRaw(path)
	if err != nil {
		if errors.Is(err, sqliteread.ErrMoved) {
			p.res.Store(nil) // the kept name is not what it was: resolve in full
		}
		if errors.Is(err, unix.ENOENT) {
			sqliteread.Retire(slot.Swap(nil))
		}
		return nil, err
	}
	if same(cur, &unix.Stat_t{Ino: r.Ino(), Dev: r.Dev()}) {
		// The path went back to the kept inode between the two looks.
		sqliteread.Retire(r)
		return nil, errChanged
	}
	sqliteread.Retire(slot.Swap(r))
	if !same(r, st) {
		// Not the file this sample looked at: replaced meanwhile, or the
		// kept name is not the name of what the path reaches. The next
		// sample resolves in full and looks again.
		p.res.Store(nil)
		return nil, errChanged
	}
	return r, nil
}

// drop gives up the kept descriptor of a file that is gone.
func (p *walProbe) drop(slot *atomic.Pointer[sqliteread.Raw]) {
	if slot.Load() == nil {
		return
	}
	p.mu.Lock()
	sqliteread.Retire(slot.Swap(nil))
	p.mu.Unlock()
}

// close gives up both descriptors. They are closed by the gate, at once or
// when the last SQLite connection of this process on the database closes.
func (p *walProbe) close() {
	p.drop(&p.wal)
	p.drop(&p.shm)
}

// headErr records why a header could not be read: "in flux" (refresh on
// every call) for everything that is a change in progress, and for a full
// retire list (why 'f': this state is the fallback of the descriptor bound).
func (tb *tokenBuilder) headErr(err error, why byte) {
	switch {
	case errors.Is(err, unix.ENOENT), errors.Is(err, errChanged), errors.Is(err, sqliteread.ErrMoved),
		errors.Is(err, sqliteread.ErrRetired), errors.Is(err, sqliteread.ErrNotRegular):
		tb.inFlux(why)
	case errors.Is(err, sqliteread.ErrTooManyRetired):
		tb.inFlux('f')
	default:
		tb.fail(err)
	}
}

// walHead records the -wal header. refused: no descriptor could be had
// because the retire list is full.
func (p *walProbe) walHead(tb *tokenBuilder, fam *sqliteread.Family, path string, st *unix.Stat_t) (refused bool) {
	r, err := p.hold(fam, &p.wal, path, st)
	if err != nil {
		tb.headErr(err, 'w') // removed or replaced since the stat
		return errors.Is(err, sqliteread.ErrTooManyRetired)
	}
	var buf [walHeaderSize]byte
	n, err := r.ReadAt(buf[:], 0)
	if err != nil {
		tb.headErr(err, 'w')
		return false
	}
	tb.hex(buf[:n])
	tb.b = append(tb.b, '|')
	return false
}

// shmHead records the wal-index header.
func (p *walProbe) shmHead(tb *tokenBuilder, fam *sqliteread.Family, side, path string, walHasContent bool) (refused bool) {
	var st unix.Stat_t
	if err := statNoIntr(side, &st); err != nil {
		if !errors.Is(err, unix.ENOENT) {
			tb.fail(err)
			return false
		}
		p.drop(&p.shm)
		if walHasContent {
			// Frames without a shared wal-index: it is in a writer's heap
			// (EXCLUSIVE locking mode), or the last close is in progress.
			tb.inFlux('x')
			return false
		}
		tb.b = append(tb.b, "-|"...)
		return false
	}
	r, err := p.hold(fam, &p.shm, path, &st)
	if err != nil {
		tb.headErr(err, 'r') // replaced or removed since the stat
		return errors.Is(err, sqliteread.ErrTooManyRetired)
	}
	var buf [shmHdrSize]byte
	n, err := r.ReadAt(buf[:], 0)
	switch {
	case err != nil:
		tb.headErr(err, 'r') // retired by a concurrent sample
		return false
	case n != shmHdrSize:
		tb.inFlux('s') // shorter than a header: truncated for recovery
		return false
	}
	first, second := buf[:shmHdrCopy], buf[shmHdrCopy:]
	if !bytes.Equal(first, second) {
		tb.inFlux('t') // being written
		return false
	}
	if first[shmIsInit] != 1 {
		tb.inFlux('i') // not initialised (yet)
		return false
	}
	if !shmChecksumOK(first) {
		tb.inFlux('c') // not a header SQLite would accept: it would recover
		return false
	}
	tb.b = strconv.AppendUint(tb.b, st.Ino, 36)
	tb.b = append(tb.b, ':')
	tb.hex(first)
	tb.b = append(tb.b, '|')
	return false
}

// shmChecksum is WalIndexHdr.aCksum as SQLite computes it (wal.c,
// walIndexWriteHdr: walChecksumBytes(1, hdr, offsetof(aCksum), 0, ...)) over
// the 40 bytes before it. The wal-index is not a portable format: the header
// is the in-memory struct, and this checksum is always taken over NATIVE
// 32-bit words. WalIndexHdr.bigEndCksum says which byte order the checksums
// of the -wal FILE (its header and frames) use and plays no part here.
func shmChecksum(hdr []byte) (s1, s2 uint32) {
	for i := 0; i < shmCksumOff; i += 8 {
		s1 += binary.NativeEndian.Uint32(hdr[i:]) + s2
		s2 += binary.NativeEndian.Uint32(hdr[i+4:]) + s1
	}
	return s1, s2
}

// shmChecksumOK is the test SQLite's walIndexTryHdr applies after comparing
// the two copies and isInit: a header that fails it is not used by any
// reader (it takes the write lock and recovers instead).
func shmChecksumOK(hdr []byte) bool {
	s1, s2 := shmChecksum(hdr)
	return s1 == binary.NativeEndian.Uint32(hdr[shmCksumOff:]) &&
		s2 == binary.NativeEndian.Uint32(hdr[shmCksumOff+4:])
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
