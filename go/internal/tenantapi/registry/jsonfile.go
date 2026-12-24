package registry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// jsonSource reads the json backend (JsonFileCollectionStore,
// collection_store.py:1008-1206): COLLECTIONS_FILE, a JSON list of specs, and
// its lifecycle sidecar {COLLECTIONS_FILE}.lifecycle.json, both read under a
// SHARED flock on {COLLECTIONS_FILE}.lock (plan 4.4 point 4). Python's
// readers and writers take LOCK_EX on that file, so a shared lock excludes
// every writer and lets Go readers run in parallel; registry and sidecar are
// therefore never half of each. With COLLECTIONS_FILE unset the registry is
// COLLECTIONS_JSON (inline) and lifecycle is process-local in Python, i.e.
// empty for Go.
type jsonSource struct {
	path   string
	inline string
	log    *slog.Logger
	warn   sync.Once
	// lockWait bounds the wait for Python's exclusive lock.
	lockWait time.Duration
}

func (s *jsonSource) Describe() string {
	if s.path == "" {
		return "json:COLLECTIONS_JSON"
	}
	return "json:" + s.path
}

func statToken(path string) string {
	st, err := os.Stat(path)
	if err != nil {
		return "-"
	}
	t := strconv.FormatInt(st.ModTime().UnixNano(), 10) + ":" + strconv.FormatInt(st.Size(), 10)
	if sys, ok := st.Sys().(*syscall.Stat_t); ok {
		t = strconv.FormatUint(uint64(sys.Ino), 10) + ":" + t
	}
	return t
}

// Token is inode, mtime and size of the registry file and of the sidecar
// (Python writes both by temp file + os.replace, so every write moves the
// inode). The inline registry never changes.
func (s *jsonSource) Token(context.Context) (string, error) {
	if s.path == "" {
		return "inline", nil
	}
	return statToken(s.path) + "|" + statToken(lifecyclePath(s.path)), nil
}

func lifecyclePath(path string) string { return path + ".lifecycle.json" }

// sharedLock takes LOCK_SH on {path}.lock. Like json_file_lock it degrades
// to unlocked when the lock file cannot be opened; unlike it, Go never
// CREATES the lock file (that would leave a file owned by the Go process):
// no lock file means no Python process has locked yet, and the registry file
// itself is replaced atomically, so the read is still never torn.
func (s *jsonSource) sharedLock(ctx context.Context) (func(), error) {
	fd, err := unix.Open(s.path+".lock", unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		if !errors.Is(err, unix.ENOENT) {
			s.log.Warn("collection registry: could not open the lock file; reading unlocked",
				"path", s.path+".lock", "err", err)
		}
		return func() {}, nil
	}
	deadline := time.Now().Add(s.lockWait)
	for {
		err = unix.Flock(fd, unix.LOCK_SH|unix.LOCK_NB)
		if err == nil {
			return func() {
				_ = unix.Flock(fd, unix.LOCK_UN)
				_ = unix.Close(fd)
			}, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) || time.Now().After(deadline) || ctx.Err() != nil {
			_ = unix.Close(fd)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("collection registry %s: shared lock on %s.lock: %v",
				s.path, s.path, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (s *jsonSource) Load(ctx context.Context) ([]Entry, error) {
	if s.path == "" {
		return s.parseRows("COLLECTIONS_JSON", s.inline, true, nil)
	}
	unlock, err := s.sharedLock(ctx)
	if err != nil {
		return nil, err
	}
	raw, rerr := os.ReadFile(s.path)
	lcRaw, lcErr := os.ReadFile(lifecyclePath(s.path))
	unlock()
	if rerr != nil {
		if errors.Is(rerr, os.ErrNotExist) {
			return nil, nil // read_json_file: absent = empty registry
		}
		return nil, fmt.Errorf("collections_file unreadable: %v", rerr)
	}
	lifecycle := map[string]any{}
	if lcErr == nil {
		v, err := decodeJSON(string(lcRaw))
		if d, ok := v.(map[string]any); err == nil && ok {
			lifecycle = d
		} else if err != nil {
			s.log.Warn("collection registry: lifecycle sidecar unreadable; ignoring",
				"path", lifecyclePath(s.path), "err", err)
		}
	} else if !errors.Is(lcErr, os.ErrNotExist) {
		s.log.Warn("collection registry: lifecycle sidecar unreadable; ignoring",
			"path", lifecyclePath(s.path), "err", lcErr)
	}
	return s.parseRows(s.path, string(raw), false, lifecycle)
}

// parseRows is read_json_file / parse_specs + specs_from_rows +
// with_lifecycle. inline: parse_specs treats a blank document as empty.
func (s *jsonSource) parseRows(where, text string, inline bool, lifecycle map[string]any) ([]Entry, error) {
	if inline && pyStrip(text) == "" {
		return nil, nil
	}
	v, err := decodeJSON(text)
	if err != nil {
		if inline {
			return nil, fmt.Errorf("collections config is not valid JSON: %v", err)
		}
		return nil, fmt.Errorf("collections_file unreadable: %v", err)
	}
	rows, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("collection registry %s must be a JSON list of specs", where)
	}
	warn := func(msg string) { s.log.Warn(msg, "registry", where) }
	var out []Entry
	for _, row := range rows {
		if m, isMap := row.(map[string]any); isMap {
			if id, _ := m["id"].(string); id == ReservedID {
				s.warn.Do(func() { warnLegacyDefault(s.log, where) })
				continue
			}
		}
		var lc map[string]any
		if m, isMap := row.(map[string]any); isMap {
			if id, isStr := m["id"].(string); isStr {
				lc, _ = lifecycle[id].(map[string]any)
			}
		}
		e, err := entryFromJSON(row, lc, warn)
		if err != nil {
			return nil, fmt.Errorf("collection registry %s: %w", where, err)
		}
		out = append(out, e)
	}
	return out, nil
}

func (s *jsonSource) Close() error { return nil }
