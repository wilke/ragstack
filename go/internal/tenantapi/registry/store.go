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
	// ReloadInterval is REGISTRY_RELOAD_SECONDS: how often Run checks the
	// change token. 0 disables the periodic check (a miss still checks).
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
// Store.Lookup when the registry could not be confirmed current: the last
// successful refresh is older than the staleness bound, or (periodic reload
// disabled) the most recent refresh failed. HANDLERS MUST MAP IT TO 503, NOT
// 404: a collection missing from a stale registry may exist.
var ErrStale = errors.New("collection registry is stale")

// StaleError says why the registry is stale. errors.Is(err, ErrStale).
type StaleError struct {
	Source    string
	Age       time.Duration // since the last successful refresh
	Limit     time.Duration // 0 when the periodic reload is disabled
	LastError string        // the most recent refresh failure, if any
}

func (e *StaleError) Error() string {
	msg := fmt.Sprintf("collection registry %s is stale: last successful read %s ago",
		e.Source, e.Age.Round(time.Millisecond))
	if e.Limit > 0 {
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

// source is one backend: a cheap change token ("" = no cheap token; the
// Store then compares full reads) and a full read.
type source interface {
	Token(ctx context.Context) (string, error)
	Load(ctx context.Context) ([]Entry, error)
	Describe() string
	Close() error
}

type memorySource struct{}

func (memorySource) Token(context.Context) (string, error) { return "memory", nil }
func (memorySource) Load(context.Context) ([]Entry, error) { return nil, nil }
func (memorySource) Describe() string                      { return "memory" }
func (memorySource) Close() error                          { return nil }

// Snapshot is one complete, validated read of the registry. It is never
// modified after it is published; treat its entries as read-only.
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
	CheckedAt   time.Time // the last successful token check or read
	LastError   string    // "" when the last attempt succeeded
	LastErrorAt time.Time
}

// Store serves the last good Snapshot and refreshes it. Reads never block on
// a refresh: Snapshot is one atomic load.
type Store struct {
	src      source
	interval time.Duration
	log      *slog.Logger
	missGap  time.Duration

	snap atomic.Pointer[Snapshot]
	// verifiedAt is the UnixNano time of the last successful refresh (a
	// new snapshot published, or the current one confirmed unchanged);
	// failing is set while the most recent refresh failed. Read lock-free
	// by Snapshot.
	verifiedAt atomic.Int64
	failing    atomic.Bool
	staleAfter time.Duration // 0 = no age bound
	now        func() time.Time

	mu        sync.Mutex // serialises refreshes
	token     string
	lastMiss  time.Time
	status    Status
	statusMu  sync.Mutex
	lastLogAt time.Time
	lastLog   string
}

// defaultMissGap bounds how often an unknown id may trigger a refresh, so a
// flood of 404s cannot turn into a flood of registry reads.
const defaultMissGap = time.Second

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
	s := &Store{src: src, interval: cfg.ReloadInterval, log: log, missGap: defaultMissGap,
		staleAfter: staleLimit(cfg.ReloadInterval, cfg.StaleAfter), now: time.Now}
	s.status.Source = src.Describe()
	s.mu.Lock()
	err = s.refreshLocked(ctx, true)
	s.mu.Unlock()
	if err != nil {
		src.Close()
		return nil, err
	}
	return s, nil
}

// Snapshot returns the last good snapshot (never nil after Open) and, when
// it cannot be confirmed current, a *StaleError (errors.Is(err, ErrStale)).
// Handlers serve requests only when err is nil and map ErrStale to 503, never
// to 404. The registry is never replaced by an empty one on failure: a stale
// snapshot is still the last good read, returned for logs and health.
func (s *Store) Snapshot() (*Snapshot, error) {
	snap := s.snap.Load()
	return snap, s.staleErr()
}

// LastGood returns the last good snapshot without the staleness check. For
// health reports, diagnostics and tests only; request handlers use Snapshot.
func (s *Store) LastGood() *Snapshot { return s.snap.Load() }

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

// Lookup returns the entry for id. On a miss it checks for a newer registry
// once before answering (plan 4.3.12: a collection Python just created must
// not 404), at most once per missGap across all callers. A non-nil error is
// a *StaleError and comes with no entry: the caller answers 503.
func (s *Store) Lookup(ctx context.Context, id string) (*Entry, bool, error) {
	if snap, err := s.Snapshot(); err == nil {
		if e, ok := snap.Get(id); ok {
			return e, true, nil
		}
	}
	if id == ReservedID {
		return nil, false, s.staleErr()
	}
	asked := time.Now()
	s.mu.Lock()
	if s.status.CheckedAt.Before(asked) && time.Since(s.lastMiss) >= s.missGap {
		s.lastMiss = time.Now()
		_ = s.refreshLocked(ctx, false)
	}
	s.mu.Unlock()
	snap, err := s.Snapshot()
	if err != nil {
		return nil, false, err
	}
	e, ok := snap.Get(id)
	return e, ok, nil
}

// Refresh checks the change token and, when it moved (or the source has no
// cheap token), reads the whole registry and publishes it. On failure the
// previous snapshot stays published and the error is returned and recorded.
func (s *Store) Refresh(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refreshLocked(ctx, false)
}

func (s *Store) refreshLocked(ctx context.Context, first bool) error {
	err := s.reload(ctx, first)
	now := time.Now()
	s.statusMu.Lock()
	if err != nil {
		s.status.LastError, s.status.LastErrorAt = err.Error(), now
	} else {
		s.status.LastError, s.status.CheckedAt = "", now
		snap := s.snap.Load()
		s.status.Entries, s.status.LoadedAt = snap.Len(), snap.LoadedAt()
	}
	s.statusMu.Unlock()
	if err != nil {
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

func (s *Store) reload(ctx context.Context, first bool) error {
	tok, err := s.src.Token(ctx)
	if err != nil {
		return fmt.Errorf("collection registry %s: change check: %w", s.src.Describe(), err)
	}
	if !first && tok != "" && tok == s.token {
		return nil
	}
	at := time.Now()
	entries, err := s.src.Load(ctx)
	if err != nil {
		return err
	}
	if !first && tok == "" {
		if cur := s.snap.Load(); cur != nil && reflect.DeepEqual(cur.entries, nonNil(entries)) {
			return nil
		}
	}
	snap, err := newSnapshot(entries, at)
	if err != nil {
		return err
	}
	s.snap.Store(snap)
	s.token = tok
	if !first {
		s.log.Info("collection registry reloaded", "registry", s.src.Describe(), "entries", snap.Len())
	}
	return nil
}

func nonNil(e []Entry) []Entry {
	if e == nil {
		return []Entry{}
	}
	return e
}

// logOutcome logs a failure when it is new, and again at most once a minute
// while it persists; and logs the recovery.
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

// Run refreshes every ReloadInterval until ctx ends. Each refresh is bounded
// by the interval (at least 10 s), so a hung store cannot stack refreshes.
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

// Close releases the reader's connections.
func (s *Store) Close() error { return s.src.Close() }
