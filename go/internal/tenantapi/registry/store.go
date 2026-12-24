package registry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
)

// Backends (collection_store.py:81-84).
const (
	BackendJSON     = "json"
	BackendMemory   = "memory"
	BackendSQLite   = "sqlite"
	BackendPostgres = "postgres"
)

// Config selects and parameterises the reader. ConfigFromSettings fills it
// the way make_collection_store reads the settings.
type Config struct {
	Backend         string // json (default) | memory | sqlite | postgres
	CollectionsFile string // json: COLLECTIONS_FILE
	CollectionsJSON string // json, when CollectionsFile is "": COLLECTIONS_JSON
	SQLitePath      string // sqlite: COLLECTION_STORE_PATH
	// ReloadInterval is REGISTRY_RELOAD_SECONDS: how often Run re-reads the
	// whole registry whatever the change token says (the backstop). 0
	// disables it; every Snapshot and Lookup still checks the token.
	ReloadInterval time.Duration
	// StaleAfter bounds how old the last successful refresh may be before
	// Snapshot reports ErrStale. 0 = max(6 x ReloadInterval, 30 s). Ignored
	// when ReloadInterval is 0 (then only a failed refresh makes it stale).
	StaleAfter time.Duration
	// AllowForeignOwner skips the SQLite uid check (the access check stays).
	// For tests and break-glass only; the plan's rule is one account.
	AllowForeignOwner bool
	Logger            *slog.Logger
}

// ConfigFromSettings maps the tenant settings onto a Config.
func ConfigFromSettings(st *settings.Settings) Config {
	return Config{
		Backend:         st.CollectionStoreBackend,
		CollectionsFile: st.CollectionsFile,
		CollectionsJSON: st.CollectionsJSON,
		SQLitePath:      st.CollectionStorePath,
		ReloadInterval:  time.Duration(st.RegistryReloadSeconds * float64(time.Second)),
	}
}

// ErrStale is returned (wrapped in a *StaleError) by Store.Snapshot and
// Store.Lookup when the registry could not be confirmed current. The rule:
//
//  1. The check of this call found the registry CHANGED (its token differs
//     from the published snapshot's, or the files are in flux) and the
//     refresh failed: ErrStale at once, for every id and for listings
//     (StaleError.Outdated). Nothing is decided on a snapshot known to be
//     outdated, however recent it is.
//  2. The refresh failed but nothing says the registry changed (the token
//     could not be sampled at all, or equals the snapshot's): the last good
//     snapshot is served until the last successful check is older than the
//     staleness bound, then ErrStale; with the periodic reload disabled
//     there is no bound and ErrStale is immediate.
//  3. In case 2 an id the snapshot lacks is ErrStale at once all the same.
//
// HANDLERS MUST MAP IT TO 503, NOT 404: a collection missing from a stale
// registry may exist.
var ErrStale = errors.New("collection registry is stale")

// StaleError says why the registry is stale. errors.Is(err, ErrStale).
type StaleError struct {
	Source    string
	Age       time.Duration // since the last successful refresh
	Limit     time.Duration // 0 when the periodic reload is disabled
	LastError string        // the most recent refresh failure, if any
	// Outdated: the registry is known to have changed since the snapshot
	// was read and could not be re-read (rule 1 of ErrStale).
	Outdated bool
}

// outdatedError marks a refresh failure for a registry whose token was
// sampled and differs from the published snapshot's.
type outdatedError struct{ err error }

func (e *outdatedError) Error() string { return e.err.Error() }
func (e *outdatedError) Unwrap() error { return e.err }

func isOutdated(err error) bool {
	var oe *outdatedError
	return errors.As(err, &oe)
}

func (e *StaleError) Error() string {
	msg := fmt.Sprintf("collection registry %s is stale: last successful read %s ago",
		e.Source, e.Age.Round(time.Millisecond))
	if e.Outdated {
		msg = fmt.Sprintf("collection registry %s changed and could not be re-read: last "+
			"successful read %s ago", e.Source, e.Age.Round(time.Millisecond))
	} else if e.Limit > 0 {
		msg += fmt.Sprintf(" (limit %s)", e.Limit)
	}
	if e.LastError != "" {
		msg += "; last error: " + e.LastError
	}
	return msg
}

func (e *StaleError) Unwrap() error { return ErrStale }

// staleLimit is max(6 x interval, 30 s), or 0 (no age bound) when the
// periodic reload is disabled.
func staleLimit(interval, override time.Duration) time.Duration {
	if interval <= 0 {
		return 0
	}
	if override > 0 {
		return override
	}
	if l := 6 * interval; l > 30*time.Second {
		return l
	}
	return 30 * time.Second
}

// source is one backend: a cheap change token and a full read.
type source interface {
	// Token samples the change token (token.go). "" means the source has
	// none: every check is a full read. settled reports whether an equal
	// later sample proves "unchanged".
	Token(ctx context.Context) (tok string, settled bool, err error)
	Load(ctx context.Context) ([]Entry, error)
	Describe() string
	Close() error
}

type memorySource struct{}

func (memorySource) Token(context.Context) (string, bool, error) { return "memory", true, nil }
func (memorySource) Load(context.Context) ([]Entry, error)       { return nil, nil }
func (memorySource) Describe() string                            { return "memory" }
func (memorySource) Close() error                                { return nil }

// Snapshot is one complete, validated read of the registry. It is never
// modified after it is published; treat its entries as read-only. The Store
// publishes a NEW Snapshot only when the registry's content changed, so the
// pointer identifies the content: a cache derived from a Snapshot is valid
// exactly as long as Store.Snapshot returns the same pointer.
type Snapshot struct {
	entries  []Entry
	index    map[string]int
	loadedAt time.Time
}

// Entries returns the entries in the store's listing order (SQL: ORDER BY
// created_at, id; JSON: file order). Read-only.
func (s *Snapshot) Entries() []Entry { return s.entries }

// Len is the number of entries.
func (s *Snapshot) Len() int { return len(s.entries) }

// LoadedAt is when this snapshot was read.
func (s *Snapshot) LoadedAt() time.Time { return s.loadedAt }

// Get returns the entry with id. The pointer name ReservedID is never one.
func (s *Snapshot) Get(id string) (*Entry, bool) {
	i, ok := s.index[id]
	if !ok {
		return nil, false
	}
	return &s.entries[i], true
}

// newSnapshot validates what Python validates over the whole registry:
// unique ids (specs_from_rows) and one registry id per physical store, on
// both legs and across them (api/deps.py:1228-1241, a Python startup error).
func newSnapshot(entries []Entry, at time.Time) (*Snapshot, error) {
	idx := make(map[string]int, len(entries))
	legs := map[string]string{}
	for i := range entries {
		e := &entries[i]
		if _, dup := idx[e.ID]; dup {
			return nil, fmt.Errorf("duplicate collection id %q in the registry", e.ID)
		}
		idx[e.ID] = i
		for _, leg := range []string{e.Collection, e.ESIndex()} {
			if prior, ok := legs[leg]; ok && prior != e.ID {
				return nil, fmt.Errorf("collection registry: %q and %q both serve %q; two "+
					"registry ids over one physical store are two independent ACLs over one "+
					"dataset (the Python API refuses to start on this)", e.ID, prior, leg)
			}
			legs[leg] = e.ID
		}
	}
	if entries == nil {
		entries = []Entry{}
	}
	return &Snapshot{entries: entries, index: idx, loadedAt: at}, nil
}

// Status reports the reload state, for health and logs.
type Status struct {
	Source      string
	Entries     int
	LoadedAt    time.Time // the published snapshot's read time
	CheckedAt   time.Time // the last successful full read
	LastError   string    // "" when the last attempt succeeded
	LastErrorAt time.Time
}

// Stats counts what the freshness check did, for measurements and health.
type Stats struct {
	Checks    uint64 // token checks made by Snapshot and Lookup
	Unchanged uint64 // of those, answered by the token alone (nothing read)
	Loads     uint64 // full reads of the registry (any trigger)
	Published uint64 // full reads that changed the content
	Failures  uint64 // full reads that failed

	// The change check's descriptors (sqlite only; token.go, "What is
	// closed"; sqliteread, gate.go), for the database the path reaches now.
	// GateFull: the check is in its fallback state: descriptors of replaced
	// -wal/-shm files wait for a moment without an open SQLite connection of
	// this process, the bound (sqliteread.MaxRetired) is reached, and the
	// registry is read on every call. GateFullSamples counts the checks made
	// in that state since start.
	GateFull        bool
	GateFullSamples uint64
	GateConns       int    // SQLite connections of this process open on it
	GateRetired     int    // descriptors waiting to be closed
	GateOpen        int    // raw descriptors open, the waiting ones included
	GateDeferred    uint64 // closes that had to wait for a connection, so far
}

// gateReporter is a source whose change check keeps descriptors.
type gateReporter interface {
	gateStats(*Stats)
}

// published is what one atomic load gives a reader: the snapshot and the
// token sampled BEFORE that snapshot was read (so the snapshot is at least
// as new as the token).
type published struct {
	snap    *Snapshot
	tok     string
	settled bool // an equal later sample proves the snapshot current
}

// Store serves the registry with read-your-writes freshness across
// processes: every Snapshot and Lookup first samples the change token
// (token.go; a few system calls: three stats, the -wal header and one read
// of the wal-index header) and
// returns the published snapshot only when the token proves it current.
// Otherwise it refreshes first. Refreshes are single-flight: one runs at a
// time, and a caller that waited for one that STARTED after it arrived
// shares its result (a refresh already running when the caller arrived may
// predate the write the caller must see, so that caller runs the next one,
// together with everyone else who is waiting).
type Store struct {
	src      source
	interval time.Duration
	log      *slog.Logger

	cur atomic.Pointer[published]
	// verifiedAt is the UnixNano time (Store.now) the published snapshot was
	// last confirmed current: a refresh succeeded or a token check matched.
	// failing is set while the most recent refresh failed.
	verifiedAt atomic.Int64
	failing    atomic.Bool
	staleAfter time.Duration // 0 = no age bound
	now        func() time.Time

	// The single flight. sem serialises refreshes; started counts refreshes
	// begun (read by arriving callers before they wait), finished and lastErr
	// describe the last one that ended (guarded by sem).
	sem      chan struct{}
	started  atomic.Uint64
	finished uint64
	lastErr  error
	// The failure memo (guarded by sem): a refresh that failed is not
	// repeated for failGap while the token still reads the same, so a
	// registry that cannot be read does not turn every request into a read.
	// Requests in that gap get the recorded failure, never a "not found".
	failTok string
	failAt  time.Time
	failErr error
	failGap time.Duration

	checks, unchanged, loads, publishes, failures atomic.Uint64

	status    Status
	statusMu  sync.Mutex
	lastLogAt time.Time
	lastLog   string
}

// defaultFailGap is how long a failed refresh is remembered for an unchanged
// token.
const defaultFailGap = 250 * time.Millisecond

// refreshTimeout bounds one refresh. A refresh runs detached from the
// request that triggered it (others share its result): SQLite's busy timeout
// is 10 s and an open is retried once; the JSON lock wait is 10 s.
const refreshTimeout = 30 * time.Second

// Open builds the configured reader and reads the registry once. Any error
// here (absent SQLite file, foreign owner, unknown table shape, a row Python
// would reject, a Postgres registry) is a startup failure.
func Open(ctx context.Context, cfg Config) (*Store, error) {
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	backend := strings.ToLower(cfg.Backend)
	if backend == "" {
		backend = BackendJSON
	}
	var src source
	var err error
	switch backend {
	case BackendSQLite:
		src, err = openSQLite(ctx, cfg.SQLitePath, cfg.AllowForeignOwner, log)
	case BackendPostgres:
		// No tenant uses it; the reader returns when a tenant needs it
		// (plan 4.4, open question). The source interface is where it plugs in.
		return nil, errors.New("collection registry: COLLECTION_STORE_BACKEND=postgres is not " +
			"supported in this build of the Go API; run the tenant on the Python API, or use " +
			"the sqlite or json registry")
	case BackendMemory:
		// Process-local in Python: nothing another process could read.
		log.Warn("collection registry: COLLECTION_STORE_BACKEND=memory is process-local; " +
			"the Go API sees an empty registry")
		src = memorySource{}
	default:
		if backend != BackendJSON {
			log.Warn("collection registry: unknown COLLECTION_STORE_BACKEND; falling back to json",
				"backend", cfg.Backend)
		}
		src = &jsonSource{path: cfg.CollectionsFile, inline: cfg.CollectionsJSON, log: log,
			lockWait: 10 * time.Second}
	}
	if err != nil {
		return nil, err
	}
	s := &Store{src: src, interval: cfg.ReloadInterval, log: log, failGap: defaultFailGap,
		staleAfter: staleLimit(cfg.ReloadInterval, cfg.StaleAfter), now: time.Now,
		sem: make(chan struct{}, 1)}
	s.status.Source = src.Describe()
	if err := s.flight(ctx, true, true); err != nil {
		src.Close()
		return nil, err
	}
	return s, nil
}

// Snapshot returns the registry as of this call: it checks the change token
// and refreshes first when the token does not prove the published snapshot
// current. The snapshot is never nil after Open. The error, when not nil, is
// a *StaleError (errors.Is(err, ErrStale)): the registry could not be
// confirmed current for longer than the staleness bound (or at all, when
// the periodic reload is disabled). Handlers serve requests only when err
// is nil and map ErrStale to 503, never to 404. The registry is never
// replaced by an empty one on failure: the snapshot returned with an error
// is still the last good read, for logs and health.
//
// A failed refresh of a registry that is not known to have changed returns
// the last good snapshot with a nil error inside the bound (the plan's
// staleness bound; ErrStale, rule 2). "Not in this snapshot" is then not
// proof of absence; Lookup reports that case as stale. A failed refresh of
// a registry known to have changed is an error at once (rule 1).
func (s *Store) Snapshot() (*Snapshot, error) {
	if err := s.ensure(context.Background()); isOutdated(err) {
		return s.cur.Load().snap, s.outdated(err)
	}
	return s.cur.Load().snap, s.staleErr()
}

// LastGood returns the last good snapshot without any check. For health
// reports, diagnostics, tests, and code that runs after a Snapshot or Lookup
// of the same request; request handlers use Snapshot.
func (s *Store) LastGood() *Snapshot { return s.cur.Load().snap }

func (s *Store) staleErr() error {
	age := s.now().Sub(time.Unix(0, s.verifiedAt.Load()))
	failing := s.failing.Load()
	if s.staleAfter > 0 && age <= s.staleAfter {
		return nil
	}
	if s.staleAfter <= 0 && !failing {
		return nil
	}
	e := &StaleError{Source: s.src.Describe(), Age: age, Limit: s.staleAfter}
	if failing {
		e.LastError = s.Status().LastError
	}
	return e
}

// unconfirmed is the error of an answer that would need a current registry
// (an id the snapshot lacks) when the check for it failed.
func (s *Store) unconfirmed(cause error) error {
	var se *StaleError
	if errors.As(cause, &se) {
		return se
	}
	return &StaleError{Source: s.src.Describe(), Limit: s.staleAfter,
		Age:       s.now().Sub(time.Unix(0, s.verifiedAt.Load())),
		LastError: cause.Error()}
}

// outdated is the error of rule 1 of ErrStale.
func (s *Store) outdated(cause error) error {
	return &StaleError{Source: s.src.Describe(), Limit: s.staleAfter, Outdated: true,
		Age:       s.now().Sub(time.Unix(0, s.verifiedAt.Load())),
		LastError: cause.Error()}
}

// Lookup returns the entry for id as of this call (see Snapshot: the token
// is checked first, so a collection the Python API created before this call
// is found and one it purged is not; plan 4.3.12). An id the registry lacks
// costs no read while the token is unchanged, so unknown ids cannot be used
// to make this process read. A non-nil error is a *StaleError and comes with
// no entry: the caller answers 503. In particular a miss is reported as
// stale, never as "not found", when the check for this call failed; and so
// is a hit when that check found the registry changed (ErrStale, rule 1): a
// collection purged before this call is never served from the old snapshot.
func (s *Store) Lookup(ctx context.Context, id string) (*Entry, bool, error) {
	if id == ReservedID {
		// The pointer name is never a row and never causes a read.
		return nil, false, s.staleErr()
	}
	cerr := s.ensure(ctx)
	if isOutdated(cerr) {
		return nil, false, s.outdated(cerr)
	}
	if err := s.staleErr(); err != nil {
		return nil, false, err
	}
	if e, ok := s.cur.Load().snap.Get(id); ok {
		return e, true, nil
	}
	if cerr != nil {
		return nil, false, s.unconfirmed(cerr)
	}
	return nil, false, nil
}

// markVerified records that the published snapshot was just proven current.
func (s *Store) markVerified() {
	now := s.now().UnixNano()
	// One shared word: write it at most every 10 ms, not on every request.
	if last := s.verifiedAt.Load(); now-last > int64(10*time.Millisecond) || now < last {
		s.verifiedAt.Store(now)
	}
	if s.failing.Load() {
		s.failing.Store(false)
	}
}

// ensure makes the published snapshot current as of this call, or returns
// why it could not. The fast path is one token sample.
func (s *Store) ensure(ctx context.Context) error {
	s.checks.Add(1)
	tok, _, terr := s.src.Token(ctx)
	if p := s.cur.Load(); terr == nil && tok != "" && p.settled && tok == p.tok {
		s.unchanged.Add(1)
		s.markVerified()
		return nil
	}
	err := s.flight(ctx, false, false)
	if err != nil && !isOutdated(err) && ctx.Err() != nil &&
		terr == nil && tok != "" && tok != s.cur.Load().tok {
		// No refresh was run for this caller (it gave up waiting), and its
		// own sample says the registry changed.
		err = &outdatedError{err}
	}
	return err
}

// Refresh reads the whole registry whatever the change token says and
// publishes it when its content changed. On failure the previous snapshot
// stays published and the error is returned and recorded.
func (s *Store) Refresh(ctx context.Context) error { return s.flight(ctx, true, false) }

// flight runs or shares one refresh (see Store). force: read even when the
// token is unchanged, and share nobody else's result.
func (s *Store) flight(ctx context.Context, force, first bool) error {
	before := s.started.Load()
	select {
	case s.sem <- struct{}{}:
	case <-ctx.Done():
		return s.unconfirmed(ctx.Err())
	}
	defer func() { <-s.sem }()
	if !force && s.finished > before {
		// A refresh that started after this caller arrived has ended.
		return s.lastErr
	}
	n := s.started.Add(1)
	// A refresh others may share runs detached from the request that
	// happened to start it; a forced one (Open, Run, Refresh) is its caller's.
	rctx, cancel := ctx, context.CancelFunc(func() {})
	if !force {
		rctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), refreshTimeout)
	}
	err := s.refresh(rctx, force, first)
	cancel()
	s.finished, s.lastErr = n, err
	return err
}

// refresh is one refresh, under sem.
func (s *Store) refresh(ctx context.Context, force, first bool) error {
	loaded, err := s.reload(ctx, force, first)
	now := time.Now()
	if loaded || err != nil {
		s.statusMu.Lock()
		if err != nil {
			s.status.LastError, s.status.LastErrorAt = err.Error(), now
		} else {
			s.status.LastError, s.status.CheckedAt = "", now
			snap := s.cur.Load().snap
			s.status.Entries, s.status.LoadedAt = snap.Len(), snap.LoadedAt()
		}
		s.statusMu.Unlock()
	}
	if err != nil {
		if loaded {
			s.failures.Add(1)
		}
		s.failing.Store(true)
	} else {
		s.verifiedAt.Store(s.now().UnixNano())
		s.failing.Store(false)
	}
	if !first {
		s.logOutcome(err, now)
	}
	return err
}

func (s *Store) reload(ctx context.Context, force, first bool) (loaded bool, err error) {
	// The token is sampled BEFORE the read: the snapshot is then at least as
	// new as its token, and a write that lands in between only makes the
	// next check refresh once more.
	tok, settled, terr := s.src.Token(ctx)
	pubTok := tok // what the snapshot is published with
	if terr != nil {
		pubTok, settled = "", false // an incomplete sample proves nothing later
	}
	cur := s.cur.Load()
	if !force && cur != nil && tok != "" {
		if cur.settled && tok == cur.tok {
			return false, nil // a refresh that ran while this one waited already read it
		}
		if s.failErr != nil && tok == s.failTok && time.Since(s.failAt) < s.failGap {
			return false, s.failErr
		}
	}
	// Rule 1 of ErrStale: the token was sampled and is not the published
	// snapshot's, so the registry is known to have changed.
	changed := terr == nil && tok != "" && cur != nil && tok != cur.tok
	fail := func(err error) (bool, error) {
		if changed {
			err = &outdatedError{err}
		}
		s.failTok, s.failAt, s.failErr = tok, time.Now(), err
		return true, err
	}
	at := time.Now()
	s.loads.Add(1)
	entries, err := s.src.Load(ctx)
	if err != nil {
		if terr != nil {
			err = fmt.Errorf("%w (change check: %v)", err, terr)
		}
		return fail(err)
	}
	s.failErr, s.failTok = nil, ""
	if cur != nil && reflect.DeepEqual(cur.snap.entries, nonNil(entries)) {
		// Same content (a checkpoint, a reader's -shm, a write of a column
		// this reader does not carry): keep the snapshot, move the token.
		s.cur.Store(&published{snap: cur.snap, tok: pubTok, settled: settled})
		return true, nil
	}
	snap, err := newSnapshot(entries, at)
	if err != nil {
		return fail(err)
	}
	s.cur.Store(&published{snap: snap, tok: pubTok, settled: settled})
	s.publishes.Add(1)
	if !first {
		s.log.Info("collection registry reloaded", "registry", s.src.Describe(), "entries", snap.Len())
	}
	return true, nil
}

func nonNil(e []Entry) []Entry {
	if e == nil {
		return []Entry{}
	}
	return e
}

// logOutcome logs a failure when it is new, and again at most once a minute
// while it persists; and logs the recovery. Called under sem.
func (s *Store) logOutcome(err error, now time.Time) {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	switch {
	case err != nil && (msg != s.lastLog || now.Sub(s.lastLogAt) >= time.Minute):
		s.log.Warn("collection registry reload failed; serving the last good snapshot",
			"registry", s.src.Describe(), "err", msg,
			"since_last_success", now.Sub(time.Unix(0, s.verifiedAt.Load())).Round(time.Second).String())
		s.lastLog, s.lastLogAt = msg, now
	case err == nil && s.lastLog != "":
		s.log.Info("collection registry reload recovered", "registry", s.src.Describe())
		s.lastLog = ""
	}
}

// Status returns the reload state.
func (s *Store) Status() Status {
	s.statusMu.Lock()
	defer s.statusMu.Unlock()
	return s.status
}

// Stats returns the freshness counters.
func (s *Store) Stats() Stats {
	st := Stats{Checks: s.checks.Load(), Unchanged: s.unchanged.Load(), Loads: s.loads.Load(),
		Published: s.publishes.Load(), Failures: s.failures.Load()}
	if g, ok := s.src.(gateReporter); ok {
		g.gateStats(&st)
	}
	return st
}

// Run re-reads the whole registry every ReloadInterval until ctx ends,
// whatever the change token says: the backstop for anything the token could
// miss (token.go, Limits). Each read is bounded by the interval (at least
// 10 s), so a hung store cannot stack reads.
func (s *Store) Run(ctx context.Context) {
	if s.interval <= 0 {
		return
	}
	t := time.NewTicker(s.interval)
	defer t.Stop()
	limit := s.interval
	if limit < 10*time.Second {
		limit = 10 * time.Second
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			rctx, cancel := context.WithTimeout(ctx, limit)
			_ = s.Refresh(rctx)
			cancel()
		}
	}
}

// Close releases the reader.
func (s *Store) Close() error { return s.src.Close() }
