// Package modelreg reads the model registry file (MODELS_REGISTRY_FILE) the
// Python API's admin routes write (python/ragstack/api/model_registry.py,
// ModelRegistry.save/load), for GET /v1/models/available and the
// per-request `llm` override (plan section 4.2 row 9, step P18).
//
// # Read-only
//
// The Go API never writes the file. Python writes it non-atomically
// (Path.write_text, model_registry.py:180-185), so a read can see a torn
// file: a parse failure is retried once at once; if it still fails the last
// good parse is served for at most Config.StaleAfter (30 s by default), and
// after that the registry is EMPTY (every override 404, the listing []),
// the state Python starts in when the file is unreadable. A missing file is
// an empty registry, as in Python. Parsing follows ModelRegistry.load: an
// entry that does not validate as a ModelEntry makes the whole file
// unreadable; entries are not otherwise validated by Python.
//
// # The URL gate, at load and at use
//
// Python checks a registered URL only when an admin creates or updates the
// entry. Go holds every base URL of every entry to MODEL_URL_ALLOWLIST
// (settings.ModelURLAllowed, the one gate, strict port rule by default)
// when the file is read: an entry with a URL the gate refuses, no URL, a URL
// with a query or fragment, or (task llm) params this build will not send,
// is Refused. A refused entry is not listed by Available and Resolve answers
// 400 for it; the reason is logged once per read, with the entry's name,
// never its URL or the allowlist. The client builder checks the gate again before any
// request is sent (tenantapi/generate).
//
// DELIBERATE DIFFERENCES FROM PYTHON: Python lists every llm/reranker entry
// and calls whatever URL an entry names; Go lists and uses only entries the
// gate passes. Python merges an llm entry's params into the chat body
// as-is; Go refuses params that set `model`, `messages` or `stream` (the
// client sets those), stream_options, tools, tool_choice, functions,
// function_call, n or user (in any letter case), or carry a credential-like
// key at any depth (params are served by the admin registry route and are
// not a place for a secret).
package modelreg

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// Tasks.
const (
	TaskEmbedding = "embedding"
	TaskTokenizer = "tokenizer"
	TaskLLM       = wire.TaskLLM
	TaskReranker  = wire.TaskReranker
)

// hotSwappable is model_registry.HOT_SWAPPABLE.
func hotSwappable(task string) bool { return task == TaskLLM || task == TaskReranker }

// DefaultStaleAfter bounds how long a last good parse is served while the
// file does not parse.
const DefaultStaleAfter = 30 * time.Second

// MaxFileBytes caps the file read.
const MaxFileBytes = 4 << 20

// Entry is a registered model (model_registry.ModelEntry).
type Entry struct {
	ID       string
	Task     string
	Provider string // default "openai"
	BaseURLs []string
	Model    string
	Params   map[string]any
	// Refused is "" for an entry this server may call, else why not (for
	// the log; never a URL or the allowlist).
	Refused string
}

// Registry is one parse of the file.
type Registry struct {
	entries     []Entry // in the order ids first appear; a later duplicate's value wins
	byID        map[string]int
	Assignments map[string]string
}

// Empty is the registry of a tenant without a (readable) file.
func Empty() *Registry { return &Registry{byID: map[string]int{}, Assignments: map[string]string{}} }

// Get returns the entry for id.
func (r *Registry) Get(id string) (Entry, bool) {
	if r == nil {
		return Entry{}, false
	}
	i, ok := r.byID[id]
	if !ok {
		return Entry{}, false
	}
	return r.entries[i], true
}

// Entries returns every entry in registry order.
func (r *Registry) Entries() []Entry {
	if r == nil {
		return nil
	}
	return append([]Entry(nil), r.entries...)
}

// Available is GET /v1/models/available: the entries of a hot-swappable task
// that this server may call, in registry order; label is the model, else
// the id. base_urls and params are never exposed.
func (r *Registry) Available() []wire.AvailableModel {
	out := []wire.AvailableModel{}
	if r == nil {
		return out
	}
	for _, e := range r.entries {
		if !hotSwappable(e.Task) || e.Refused != "" {
			continue
		}
		label := e.Model
		if label == "" {
			label = e.ID
		}
		out = append(out, wire.AvailableModel{ID: e.ID, Task: e.Task, Label: label, Model: e.Model, Provider: e.Provider})
	}
	return out
}

// RequestError is a refusal with the status and detail the route answers
// (Python's RegistryError status taxonomy).
type RequestError struct {
	Status int
	Detail string
}

func (e *RequestError) Error() string { return e.Detail }

// Resolve is ModelRegistry.resolve_assignment for a per-request override:
// unknown id 404 (the caller adds "; see GET /v1/models/available"), an
// entry of another task 400, and then, Go only, a Refused entry 400.
func (r *Registry) Resolve(task, id string) (Entry, error) {
	if !hotSwappable(task) {
		return Entry{}, &RequestError{Status: 400, Detail: fmt.Sprintf(
			"task %s is not hot-swappable; embedding/chunking changes build a new collection", pyRepr(task))}
	}
	e, ok := r.Get(id)
	if !ok {
		return Entry{}, &RequestError{Status: 404, Detail: "unknown model " + pyRepr(id)}
	}
	if e.Task != task {
		return Entry{}, &RequestError{Status: 400, Detail: fmt.Sprintf("model %s serves task %s, not %s",
			pyRepr(id), pyRepr(e.Task), pyRepr(task))}
	}
	if task == TaskReranker && e.Provider == "vllm" && strings.TrimSpace(e.Model) == "" {
		return Entry{}, &RequestError{Status: 400, Detail: fmt.Sprintf(
			"model %s: a vllm reranker requires 'model' (the served model id)", pyRepr(e.ID))}
	}
	if e.Refused == RefusedNoURL {
		return Entry{}, ErrNoBaseURL
	}
	if e.Refused != "" {
		return Entry{}, &RequestError{Status: 400, Detail: fmt.Sprintf(
			"model %s: %s", pyRepr(e.ID), e.Refused)}
	}
	return e, nil
}

// ErrNoBaseURL is an override naming an entry without base_urls: a server
// error, as in Python (deps._llm_from_entry indexes base_urls[0]).
var ErrNoBaseURL = errors.New("modelreg: the entry registers no base_urls")

// Refusal texts (they reach the caller: they name no URL and no allowlist).
const (
	RefusedNoURL     = "it registers no base_urls"
	RefusedGate      = "its endpoint is not permitted by model_url_allowlist"
	RefusedBadURL    = "its endpoint carries a query or fragment (a path prefix is allowed)"
	refusedParamsFmt = "its params may not set %s (this server sends them itself)"
	refusedCredsFmt  = "its params may not carry credential-like keys %s"
)

// reservedParams are the chat body fields a registry entry may not set: the
// ones the client sets (model, messages) and the ones that change what the
// answer is or who it is attributed to (streaming, tool calling, several
// choices, the end-user id). Sampling knobs (temperature, max_tokens, top_p,
// chat_template_kwargs, ...) stay allowed. Matched case-insensitively,
// surrounding space ignored.
var reservedParams = map[string]bool{
	"model": true, "messages": true, "stream": true, "stream_options": true,
	"tools": true, "tool_choice": true, "functions": true, "function_call": true,
	"n": true, "user": true,
}

// CheckParams is the rule an llm entry's params are held to before they are
// merged into a chat body: "" when acceptable, else a refusal text. A
// top-level key that is a reserved field in any letter case, or a
// credential-like key at any depth (settings.CredentialLikePaths, which
// ignores case too), refuses the entry.
func CheckParams(params map[string]any) string {
	var set []string
	for k := range params {
		if reservedParams[strings.ToLower(strings.TrimSpace(k))] {
			set = append(set, k)
		}
	}
	if len(set) > 0 {
		return fmt.Sprintf(refusedParamsFmt, pyList(set))
	}
	if p := settings.CredentialLikePaths(params); len(p) > 0 {
		return fmt.Sprintf(refusedCredsFmt, pyList(p))
	}
	return ""
}

// refusal is the gate at load for one entry.
func refusal(e Entry, gate func(string) bool) string {
	if len(e.BaseURLs) == 0 {
		return RefusedNoURL
	}
	for _, u := range e.BaseURLs {
		if gate == nil || !gate(u) {
			return RefusedGate
		}
		if settings.BaseURLProblem(u) != "" {
			return RefusedBadURL
		}
	}
	if e.Task == TaskLLM {
		return CheckParams(e.Params)
	}
	return ""
}

// Parse reads the file's JSON as ModelRegistry.load does and applies the
// gate to every entry.
func Parse(data []byte, gate func(string) bool) (*Registry, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return nil, errors.New("not a JSON object")
	}
	reg := Empty()
	if raw, ok := top["models"]; ok {
		var list []json.RawMessage
		if err := json.Unmarshal(raw, &list); err != nil {
			return nil, errors.New("models is not a list")
		}
		for i, r := range list {
			e, err := parseEntry(r)
			if err != nil {
				return nil, fmt.Errorf("models[%d]: %v", i, err)
			}
			e.Refused = refusal(e, gate)
			if j, dup := reg.byID[e.ID]; dup {
				reg.entries[j] = e
				continue
			}
			reg.byID[e.ID] = len(reg.entries)
			reg.entries = append(reg.entries, e)
		}
	}
	if raw, ok := top["assignments"]; ok && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		if err := json.Unmarshal(raw, &reg.Assignments); err != nil || reg.Assignments == nil {
			return nil, errors.New("assignments is not an object of strings")
		}
	}
	return reg, nil
}

func parseEntry(raw json.RawMessage) (Entry, error) {
	var f map[string]json.RawMessage
	if err := json.Unmarshal(raw, &f); err != nil || f == nil {
		return Entry{}, errors.New("not an object")
	}
	e := Entry{Provider: "openai", BaseURLs: []string{}, Params: map[string]any{}}
	str := func(key string, dst *string, required bool) error {
		v, ok := f[key]
		if !ok {
			if required {
				return fmt.Errorf("%s is required", key)
			}
			return nil
		}
		if bytes.Equal(bytes.TrimSpace(v), []byte("null")) || json.Unmarshal(v, dst) != nil {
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
			return Entry{}, err
		}
	}
	if v, ok := f["base_urls"]; ok {
		if err := json.Unmarshal(v, &e.BaseURLs); err != nil || e.BaseURLs == nil {
			return Entry{}, errors.New("base_urls is not a list of strings")
		}
	}
	if v, ok := f["params"]; ok {
		dec := json.NewDecoder(bytes.NewReader(v))
		dec.UseNumber() // forwarded with the digits written
		if err := dec.Decode(&e.Params); err != nil || e.Params == nil {
			return Entry{}, errors.New("params is not an object")
		}
	}
	if v, ok := f["dim"]; ok {
		var x any
		_ = json.Unmarshal(v, &x)
		switch t := x.(type) {
		case nil, float64:
		case string:
			var n float64
			if _, err := fmt.Sscan(strings.TrimSpace(t), &n); err != nil {
				return Entry{}, errors.New("dim is not an integer")
			}
		default:
			return Entry{}, errors.New("dim is not an integer")
		}
	}
	return e, nil
}

// Config configures a Reader.
type Config struct {
	Path string // MODELS_REGISTRY_FILE; "" = no file
	// Gate is the URL gate (settings.ModelURLAllowed). nil refuses every URL.
	Gate       func(string) bool
	StaleAfter time.Duration // 0 = DefaultStaleAfter
	Logger     *slog.Logger
	Now        func() time.Time
}

// Reader serves the current registry, re-reading the file when its size or
// modification time changes.
type Reader struct {
	cfg Config
	log *slog.Logger

	mu        sync.Mutex
	size      int64
	mtime     time.Time
	statOK    bool
	good      *Registry // last good parse
	failSince time.Time // zero while the file parses
	emptied   bool      // the stale bound passed: serving Empty
	empty     *Registry // the one empty registry this reader serves
}

// Open reads the file now (a problem is logged, never fatal: Python starts
// with an empty registry too).
func Open(cfg Config) *Reader {
	if cfg.StaleAfter <= 0 {
		cfg.StaleAfter = DefaultStaleAfter
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	r := &Reader{cfg: cfg, log: cfg.Logger, empty: Empty()}
	if r.log == nil {
		r.log = slog.Default()
	}
	r.Current()
	return r
}

// Current returns the registry as of the file's current state.
func (r *Reader) Current() *Registry {
	if r == nil {
		return Empty()
	}
	if r.cfg.Path == "" {
		return r.empty
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st, err := os.Stat(r.cfg.Path)
	switch {
	case err != nil && os.IsNotExist(err):
		r.good, r.failSince, r.emptied, r.statOK = r.empty, time.Time{}, false, false
		return r.good
	case err != nil:
		return r.failing("unreadable")
	}
	changed := !r.statOK || st.Size() != r.size || !st.ModTime().Equal(r.mtime)
	if !changed && r.failSince.IsZero() && r.good != nil {
		return r.good
	}
	reg, perr := r.read()
	if perr != nil {
		// A torn write: read once more before deciding.
		reg, perr = r.read()
	}
	if perr != nil {
		r.size, r.mtime, r.statOK = st.Size(), st.ModTime(), true
		return r.failing(perr.Error())
	}
	r.size, r.mtime, r.statOK = st.Size(), st.ModTime(), true
	r.good, r.failSince, r.emptied = reg, time.Time{}, false
	r.logRefused(reg)
	return reg
}

func (r *Reader) read() (*Registry, error) {
	f, err := os.Open(r.cfg.Path)
	if err != nil {
		return nil, errors.New("unreadable")
	}
	defer f.Close()
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(io.LimitReader(f, MaxFileBytes+1)); err != nil {
		return nil, errors.New("unreadable")
	}
	if buf.Len() > MaxFileBytes {
		return nil, fmt.Errorf("larger than %d bytes", MaxFileBytes)
	}
	return Parse(buf.Bytes(), r.cfg.Gate)
}

// failing serves the last good parse within the stale bound, then Empty.
func (r *Reader) failing(why string) *Registry {
	now := r.cfg.Now()
	if r.failSince.IsZero() {
		r.failSince = now
		r.log.Warn("model registry file does not parse; serving the last good read",
			slog.String("path", r.cfg.Path), slog.String("error", why))
	}
	if r.good != nil && now.Sub(r.failSince) <= r.cfg.StaleAfter {
		return r.good
	}
	if !r.emptied {
		r.emptied = true
		r.log.Warn("model registry file still does not parse; serving an empty registry (no override is usable)",
			slog.String("path", r.cfg.Path), slog.String("error", why))
	}
	return r.empty
}

func (r *Reader) logRefused(reg *Registry) {
	for _, e := range reg.entries {
		if e.Refused == "" || !hotSwappable(e.Task) {
			continue
		}
		// The entry's name, never its URLs.
		r.log.Warn("model registry entry is not usable by this server: "+e.Refused,
			slog.String("model", e.ID), slog.String("task", e.Task))
	}
}

func pyList(items []string) string {
	sort.Strings(items)
	parts := make([]string, len(items))
	for i, s := range items {
		parts[i] = pyRepr(s)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// pyRepr is repr() of a str (as tenantapi/rerank's).
func pyRepr(s string) string {
	q := byte('\'')
	if strings.ContainsRune(s, '\'') && !strings.ContainsRune(s, '"') {
		q = '"'
	}
	var b strings.Builder
	b.WriteByte(q)
	for _, c := range s {
		switch {
		case c == rune(q) || c == '\\':
			b.WriteByte('\\')
			b.WriteRune(c)
		case c == '\t':
			b.WriteString(`\t`)
		case c == '\n':
			b.WriteString(`\n`)
		case c == '\r':
			b.WriteString(`\r`)
		case c < 0x20 || c == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, c)
		default:
			b.WriteRune(c)
		}
	}
	b.WriteByte(q)
	return b.String()
}
