package rerank

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"
)

// ModelEntry is api/model_registry.ModelEntry: a registered model.
type ModelEntry struct {
	ID       string
	Task     string
	Provider string // default "openai"
	BaseURLs []string
	Model    string
	Params   map[string]any
}

// Models is a read-only view of the model registry file
// (MODELS_REGISTRY_FILE) as ModelRegistry.load reads it
// (model_registry.py:208-218): models by id (a later duplicate wins) and the
// task assignments. Python loads WITHOUT validating entries; so does this.
type Models struct {
	entries     map[string]ModelEntry
	Assignments map[string]string
}

// EmptyModels is the registry of a tenant without a file.
func EmptyModels() *Models {
	return &Models{entries: map[string]ModelEntry{}, Assignments: map[string]string{}}
}

// Get returns the entry for id.
func (m *Models) Get(id string) (ModelEntry, bool) {
	e, ok := m.entries[id]
	return e, ok
}

// ParseModels reads the registry file's JSON. Like Python, any entry that
// does not validate as a ModelEntry (id and task strings required;
// provider, model strings; base_urls a list of strings; params an object;
// dim null, a number or a numeric string) makes the WHOLE file unreadable.
func ParseModels(data []byte) (*Models, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return nil, fmt.Errorf("not a JSON object")
	}
	m := EmptyModels()
	if raw, ok := top["models"]; ok {
		var list []json.RawMessage
		if err := json.Unmarshal(raw, &list); err != nil {
			return nil, fmt.Errorf("models is not a list")
		}
		for i, r := range list {
			e, err := parseEntry(r)
			if err != nil {
				return nil, fmt.Errorf("models[%d]: %v", i, err)
			}
			m.entries[e.ID] = e
		}
	}
	if raw, ok := top["assignments"]; ok && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		if err := json.Unmarshal(raw, &m.Assignments); err != nil {
			return nil, fmt.Errorf("assignments is not an object of strings")
		}
	}
	return m, nil
}

func parseEntry(raw json.RawMessage) (ModelEntry, error) {
	var f map[string]json.RawMessage
	if err := json.Unmarshal(raw, &f); err != nil {
		return ModelEntry{}, fmt.Errorf("not an object")
	}
	e := ModelEntry{Provider: "openai", BaseURLs: []string{}, Params: map[string]any{}}
	str := func(key string, dst *string, required bool) error {
		v, ok := f[key]
		if !ok {
			if required {
				return fmt.Errorf("%s is required", key)
			}
			return nil
		}
		if err := json.Unmarshal(v, dst); err != nil || bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			return fmt.Errorf("%s is not a string", key)
		}
		return nil
	}
	for _, s := range []struct {
		k   string
		d   *string
		req bool
	}{{"id", &e.ID, true}, {"task", &e.Task, true}, {"provider", &e.Provider, false}, {"model", &e.Model, false}} {
		if err := str(s.k, s.d, s.req); err != nil {
			return ModelEntry{}, err
		}
	}
	if v, ok := f["base_urls"]; ok {
		if err := json.Unmarshal(v, &e.BaseURLs); err != nil || e.BaseURLs == nil {
			return ModelEntry{}, fmt.Errorf("base_urls is not a list of strings")
		}
	}
	if v, ok := f["params"]; ok {
		if err := json.Unmarshal(v, &e.Params); err != nil || e.Params == nil {
			return ModelEntry{}, fmt.Errorf("params is not an object")
		}
	}
	if v, ok := f["dim"]; ok {
		var x any
		json.Unmarshal(v, &x)
		switch t := x.(type) {
		case nil, float64:
		case string:
			var n float64
			if _, err := fmt.Sscan(strings.TrimSpace(t), &n); err != nil {
				return ModelEntry{}, fmt.Errorf("dim is not an integer")
			}
		default:
			return ModelEntry{}, fmt.Errorf("dim is not an integer")
		}
	}
	return e, nil
}

// LoadModels is ModelRegistry.load: a missing file (or path "") is an empty
// registry; an unreadable or invalid one is an empty registry and one WARN.
func LoadModels(path string, log *slog.Logger) *Models {
	if path == "" {
		return EmptyModels()
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			logger(log).Warn("model registry file unreadable; starting empty", "path", path, "error", "read failed")
		}
		return EmptyModels()
	}
	m, err := ParseModels(data)
	if err != nil {
		logger(log).Warn("model registry file unreadable; starting empty", "path", path, "error", err.Error())
		return EmptyModels()
	}
	return m
}

func logger(l *slog.Logger) *slog.Logger {
	if l == nil {
		return slog.Default()
	}
	return l
}

// ResolveAssignment is ModelRegistry.resolve_assignment for a task
// (model_registry.py:149-169): the entry, or a *RequestError with Python's
// status and text (404 unknown, 400 wrong task / vllm reranker without a
// model / not hot-swappable).
func (m *Models) ResolveAssignment(task, id string) (ModelEntry, error) {
	if task != "llm" && task != "reranker" {
		return ModelEntry{}, &RequestError{Status: 400, Detail: fmt.Sprintf(
			"task %s is not hot-swappable; embedding/chunking changes build a new collection", pyRepr(task))}
	}
	e, ok := m.Get(id)
	if !ok {
		return ModelEntry{}, &RequestError{Status: 404, Detail: fmt.Sprintf("unknown model %s", pyRepr(id))}
	}
	if e.Task != task {
		return ModelEntry{}, &RequestError{Status: 400, Detail: fmt.Sprintf(
			"model %s serves task %s, not %s", pyRepr(id), pyRepr(e.Task), pyRepr(task))}
	}
	if e.Task == "reranker" && e.Provider == "vllm" && strings.TrimSpace(e.Model) == "" {
		return ModelEntry{}, &RequestError{Status: 400, Detail: fmt.Sprintf(
			"model %s: a vllm reranker requires 'model' (the served model id)", pyRepr(e.ID))}
	}
	return e, nil
}

// ModelFile serves the current registry file, re-reading it when its size
// or modification time changes. Python holds the registry in memory and
// rewrites the file on every admin change; a Go process serving reads next
// to a Python one sees those changes through the file.
type ModelFile struct {
	path string
	log  *slog.Logger

	mu    sync.Mutex
	size  int64
	mtime time.Time
	cur   *Models
}

// NewModelFile reads path now.
func NewModelFile(path string, log *slog.Logger) *ModelFile {
	f := &ModelFile{path: path, log: log}
	f.Current()
	return f
}

// Current returns the registry as of the file's current state.
func (f *ModelFile) Current() *Models {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.path == "" {
		if f.cur == nil {
			f.cur = EmptyModels()
		}
		return f.cur
	}
	st, err := os.Stat(f.path)
	var size int64 = -1
	var mtime time.Time
	if err == nil {
		size, mtime = st.Size(), st.ModTime()
	}
	if f.cur == nil || size != f.size || !mtime.Equal(f.mtime) {
		f.cur = LoadModels(f.path, f.log)
		f.size, f.mtime = size, mtime
	}
	return f.cur
}
