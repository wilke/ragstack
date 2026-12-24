package registry

import (
	"errors"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

// The change token (plan 4.4, "Corrected by the registry freshness fix").
//
// A token is a string built from file metadata, sampled BEFORE the read it
// is published with. A later sample that is equal to a published, SETTLED
// token proves that no write committed in between, so the published
// snapshot is current and nothing is read. Anything else (a different
// token, a token that is not settled, an error while sampling) costs one
// refresh: the token only ever errs towards "changed".
//
// What it records, per file: presence, inode, size, mtime and ctime (ns).
// For SQLite: the database file and the -wal, plus the first 32 bytes of the
// -wal (its header: magic, page size, checkpoint sequence, salts).
// For the JSON backend: the registry file and its lifecycle sidecar.
//
// Why file metadata alone is NOT enough, and what "settled" is. Timestamps
// advance with the kernel's clock tick (1 to 10 ms). Two commits inside one
// tick can leave every recorded value equal: a WAL that restarted after a
// checkpoint is overwritten from its start, so its size does not change and
// its header changes only with the first of those commits; a connection per
// operation (Python's) checkpoints into a database file of unchanged size
// and removes the -wal again; and a freed inode number is reused at once.
// Measured on tmpfs: more than half of back-to-back commits leave size,
// inode, timestamps and the WAL header identical to the commit before.
//
// So a token is trusted as evidence of "unchanged" only when it is settled:
// every timestamp in it is older than its sampling time minus settleMargin.
// A write after the sampling stamps its file with the kernel's current time,
// which is then later than every recorded timestamp, so the file differs
// from the record whichever way the write went:
//
//   - a commit appends to (or restarts) the -wal: the -wal's mtime moves;
//   - the -wal was since checkpointed and removed (the last connection
//     closed): the checkpoint wrote the database file, whose mtime moves, and
//     the -wal is now absent or a new file;
//   - a restore renamed another database into place: inode and ctime differ;
//   - PRAGMA wal_checkpoint(TRUNCATE): the -wal's size and mtime move;
//   - JSON: every write is a new file (temp file + rename).
//
// An EMPTY -wal counts as an absent one, and its timestamps are not
// recorded: every connection that closes last removes the -wal and the next
// one to open (this reader included) creates it empty, without any commit.
// The cases above do not need it: a commit makes the -wal non-empty, and a
// -wal can only become empty or absent again through a checkpoint, which
// wrote the database file.
//
// A token that is not settled is never trusted: every request refreshes
// until a refresh samples a settled one, i.e. for settleMargin after the last
// write, and once more after that. Refreshes are single-flight, so that
// costs at most one refresh at a time.
//
// Limits. The proof needs file timestamps taken from the clock this process
// reads, with a granularity below settleMargin: a local file system. A
// backward step of the system clock larger than the margin voids the
// "later than every recorded timestamp" step; the commit is then missed only
// if its timestamp lands on exactly the recorded nanosecond. A network file
// system that caches attributes voids it entirely (SQLite's WAL mode does
// not work there either). The periodic reload (REGISTRY_RELOAD_SECONDS)
// ignores the token and is the backstop for all of these.
//
// What is opened. Only the -wal, read-only, for one 32-byte read. The
// database file and the -shm are never opened here: SQLite keeps POSIX locks
// on both, and closing any descriptor of a file drops this process's locks
// on it. Nothing is used to decide whether to open the database (the rule of
// step P6 stands: the open itself is the test).

// settleMargin is how much older than its sampling time every timestamp of a
// token must be before the token is trusted. The kernel tick is at most
// 10 ms (CONFIG_HZ >= 100).
const settleMargin = 100 * time.Millisecond

// coarseMargin applies when every timestamp in the token is a whole second:
// a file system that stores no finer time (2 s on some).
const coarseMargin = 2500 * time.Millisecond

const walHeaderSize = 32

// tokenBuilder accumulates one token.
type tokenBuilder struct {
	at       time.Time
	b        []byte
	newest   int64 // latest timestamp recorded, UnixNano
	subSec   bool  // some timestamp has a sub-second part
	doubtful bool  // something could not be sampled: never settled
	buf      [160]byte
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

// stat records path: "-" when it does not exist, and also, with emptyIsAbsent,
// when it is empty (then its timestamps are not recorded either).
func (tb *tokenBuilder) stat(path string, emptyIsAbsent bool) (size int64, exists bool) {
	var st unix.Stat_t
	err := unix.Stat(path, &st)
	for errors.Is(err, unix.EINTR) {
		err = unix.Stat(path, &st)
	}
	if err != nil {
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

// head records the first n bytes of path (n <= 64).
func (tb *tokenBuilder) head(path string, n int) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	for errors.Is(err, unix.EINTR) {
		fd, err = unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	}
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			tb.b = append(tb.b, "-|"...) // removed since the stat: a change in progress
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
	const hex = "0123456789abcdef"
	for _, c := range buf[:got] {
		tb.b = append(tb.b, hex[c>>4], hex[c&15])
	}
	tb.b = append(tb.b, '|')
}

func (tb *tokenBuilder) fail(err error) {
	tb.doubtful = true
	tb.b = append(tb.b, '!')
	var en unix.Errno
	if errors.As(err, &en) {
		tb.b = strconv.AppendInt(tb.b, int64(en), 10)
	}
	tb.b = append(tb.b, '|')
}

// finish returns the token and whether it is settled.
func (tb *tokenBuilder) finish() (string, bool) {
	margin := settleMargin
	if !tb.subSec {
		margin = coarseMargin
	}
	settled := !tb.doubtful && tb.at.UnixNano()-tb.newest > int64(margin)
	return string(tb.b), settled
}

// sqliteToken is the token of a SQLite registry at path.
func sqliteToken(path string) (string, bool) {
	var tb tokenBuilder
	tb.start()
	tb.stat(path, false)
	if size, ok := tb.stat(path+"-wal", true); ok && size >= walHeaderSize {
		tb.head(path+"-wal", walHeaderSize)
	}
	return tb.finish()
}

// filesToken is the token of files that are replaced by rename on every
// write (the JSON registry and its sidecar).
func filesToken(paths ...string) (string, bool) {
	var tb tokenBuilder
	tb.start()
	for _, p := range paths {
		tb.stat(p, false)
	}
	return tb.finish()
}
