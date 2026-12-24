// Package obs is the Go tenant API's logging and per-request observability:
// the log line format (the Python API's logfmt and JSON spellings, so one
// parser reads both implementations; plan 4.1), the per-request context
// (request id, tenant, role, route), stage timers, and the "request complete"
// summary line.
//
// Nothing here formats a settings value. Secret-class settings are
// settings.Hidden values whose every formatting path prints settings.Redacted; obs adds no
// way around that and never logs headers, query strings or bodies.
package obs

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Missing is what a context field renders as when it has no value; such
// fields are left off the line, as in Python (observability/context.py).
const Missing = "-"

// LoggerKey is the slog attribute carrying the logger name; it is rendered
// in the third column, never as key=value.
const LoggerKey = "logger"

// ParseLevel maps LOG_LEVEL onto a slog level the way Python's
// resolve_log_level does: case-insensitive, WARN is WARNING, FATAL is
// CRITICAL, an unknown value is INFO plus a warning text (a typo degrades the
// logs; it never stops the server).
func ParseLevel(raw string) (slog.Level, string) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "":
		return slog.LevelInfo, ""
	case "DEBUG", "NOTSET":
		return slog.LevelDebug, ""
	case "INFO":
		return slog.LevelInfo, ""
	case "WARNING", "WARN":
		return slog.LevelWarn, ""
	case "ERROR":
		return slog.LevelError, ""
	case "CRITICAL", "FATAL":
		return LevelCritical, ""
	}
	return slog.LevelInfo, fmt.Sprintf("LOG_LEVEL=%q is not a known level (CRITICAL, DEBUG, ERROR, FATAL, INFO, NOTSET, WARN, WARNING); falling back to INFO", raw)
}

// LevelCritical is Python's CRITICAL.
const LevelCritical = slog.Level(12)

func levelName(l slog.Level) string {
	switch {
	case l >= LevelCritical:
		return "CRITICAL"
	case l >= slog.LevelError:
		return "ERROR"
	case l >= slog.LevelWarn:
		return "WARNING"
	case l >= slog.LevelInfo:
		return "INFO"
	}
	return "DEBUG"
}

// Handler is a slog.Handler writing one line per record in the Python API's
// format: logfmt `TS LEVEL logger k=v ... msg="..."` (LOG_FORMAT=logfmt, the
// default and the fallback for any unknown value) or one JSON object
// (LOG_FORMAT=json). Context fields (rid, upstream_rid, tenant, role, route)
// are taken from the record's context, so every line logged with a request's
// context carries them.
type Handler struct {
	mu     *sync.Mutex
	w      io.Writer
	json   bool
	level  slog.Leveler
	attrs  []slog.Attr
	logger string
	now    func() time.Time
}

// NewHandler builds a Handler. format is LOG_FORMAT.
func NewHandler(w io.Writer, format string, level slog.Leveler) *Handler {
	return &Handler{
		mu:     &sync.Mutex{},
		w:      w,
		json:   strings.EqualFold(strings.TrimSpace(format), "json"),
		level:  level,
		logger: "ragstack",
		now:    time.Now,
	}
}

func (h *Handler) Enabled(_ context.Context, l slog.Level) bool { return l >= h.level.Level() }

func (h *Handler) WithAttrs(as []slog.Attr) slog.Handler {
	c := *h
	c.attrs = append([]slog.Attr{}, h.attrs...)
	for _, a := range as {
		if a.Key == LoggerKey {
			c.logger = a.Value.String()
			continue
		}
		c.attrs = append(c.attrs, a)
	}
	return &c
}

// WithGroup is accepted and ignored: the line format is flat, and group
// members are rendered with a "group." prefix by the attr walk instead.
func (h *Handler) WithGroup(string) slog.Handler { return h }

type kv struct{ k, v string }

func (h *Handler) Handle(ctx context.Context, r slog.Record) error {
	logger := h.logger
	var fields []kv
	if rc := FromContext(ctx); rc != nil {
		for _, f := range rc.contextFields() {
			if f.v != "" && f.v != Missing {
				fields = append(fields, f)
			}
		}
	}
	add := func(a slog.Attr) bool {
		if a.Key == LoggerKey {
			logger = a.Value.String()
			return true
		}
		fields = appendAttr(fields, "", a)
		return true
	}
	for _, a := range h.attrs {
		add(a)
	}
	r.Attrs(add)
	ts := r.Time
	if ts.IsZero() {
		ts = h.now()
	}
	stamp := ts.UTC().Format("2006-01-02T15:04:05.000Z")
	var line []byte
	if h.json {
		// Python's key order: ts, level, logger, msg, then the fields.
		all := append([]kv{{"ts", stamp}, {"level", levelName(r.Level)}, {"logger", logger}, {"msg", r.Message}}, fields...)
		seen := map[string]bool{}
		var b strings.Builder
		b.WriteByte('{')
		for _, f := range all {
			if seen[f.k] {
				continue
			}
			seen[f.k] = true
			if b.Len() > 1 {
				b.WriteByte(',')
			}
			b.WriteString(jsonString(f.k))
			b.WriteByte(':')
			b.WriteString(jsonString(f.v))
		}
		b.WriteByte('}')
		line = []byte(b.String())
	} else {
		var b strings.Builder
		b.WriteString(stamp)
		b.WriteByte(' ')
		b.WriteString(levelName(r.Level))
		b.WriteByte(' ')
		b.WriteString(logger)
		for _, f := range fields {
			b.WriteByte(' ')
			b.WriteString(f.k)
			b.WriteByte('=')
			b.WriteString(Quote(f.v))
		}
		b.WriteString(" msg=")
		b.WriteString(Quote(r.Message))
		line = []byte(b.String())
	}
	line = append(line, '\n')
	h.mu.Lock()
	defer h.mu.Unlock()
	_, err := h.w.Write(line)
	return err
}

func appendAttr(fields []kv, prefix string, a slog.Attr) []kv {
	a.Value = a.Value.Resolve() // runs LogValuer: settings.Hidden -> settings.Redacted
	if a.Equal(slog.Attr{}) {
		return fields
	}
	key := a.Key
	if prefix != "" {
		key = prefix + "." + key
	}
	if a.Value.Kind() == slog.KindGroup {
		for _, g := range a.Value.Group() {
			fields = appendAttr(fields, key, g)
		}
		return fields
	}
	return append(fields, kv{key, a.Value.String()})
}

// Quote is Python's logfmt value quoting (observability/logging_config.py
// _quote): bare when a simple token, JSON-quoted when it has whitespace, a
// quote, a backslash, '=' or a control character, so a value can never forge
// a second line.
func Quote(v string) string {
	if v == "" {
		return `""`
	}
	for _, c := range v {
		if unicode.IsSpace(c) || c == '"' || c == '\\' || c == '=' || c < 0x20 {
			return jsonString(v)
		}
	}
	return v
}

// jsonString is v as a JSON string, UTF-8 and <>& left as they are (Python's
// json.dumps(ensure_ascii=False)).
func jsonString(v string) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return strings.TrimSuffix(b.String(), "\n")
}
