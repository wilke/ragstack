package lifecycle

import (
	"strings"
	"time"
)

// FormatStamp renders t exactly as Python's datetime.now(UTC).isoformat()
// (collection_store.py _now): UTC, microsecond precision (truncated, as
// CPython's clock conversion does), the fraction omitted when it is zero,
// and the literal offset "+00:00":
//
//	2026-12-23T12:34:56.123456+00:00
//	2026-12-23T12:34:56+00:00
//
// Python's readers (ops/evict.py parse_stamp, api/lifecycle.py _parse_stamp)
// call datetime.fromisoformat(v).astimezone(UTC); a value without an offset
// would be read as LOCAL time there, so the offset is never omitted.
//
// For two stamps in this format, byte order equals time order ('+' sorts
// before '.', so the fraction-less form sorts first within its second).
// TouchSQL relies on that.
func FormatStamp(t time.Time) string {
	t = t.UTC().Truncate(time.Microsecond)
	s := t.Format("2006-01-02T15:04:05")
	if us := t.Nanosecond() / 1000; us != 0 {
		var b strings.Builder
		b.WriteString(s)
		b.WriteByte('.')
		d := []byte("000000")
		for i := 5; i >= 0; i-- {
			d[i] = byte('0' + us%10)
			us /= 10
		}
		b.Write(d)
		s = b.String()
	}
	return s + "+00:00"
}

// ParseStamp parses a stamp in FormatStamp's format (what Python's
// isoformat() of an aware UTC datetime produces). ok is false for "" and for
// any other shape: the Go API never interprets a hand-edited stamp.
func ParseStamp(s string) (t time.Time, ok bool) {
	for _, layout := range []string{"2006-01-02T15:04:05.000000+00:00", "2006-01-02T15:04:05+00:00"} {
		if len(s) != len(layout) || !strings.HasSuffix(s, "+00:00") {
			continue
		}
		// The offset is matched literally above; parse the rest as UTC.
		p, err := time.Parse(strings.TrimSuffix(layout, "+00:00"), strings.TrimSuffix(s, "+00:00"))
		if err == nil {
			return p.UTC(), true
		}
	}
	return time.Time{}, false
}
