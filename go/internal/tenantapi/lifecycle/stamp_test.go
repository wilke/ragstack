package lifecycle

import (
	"encoding/json"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type stampCase struct {
	UnixMicro int64  `json:"unix_micro"`
	ISO       string `json:"iso"`
}

func loadStamps(t *testing.T, dir string) []stampCase {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "stamps.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases []stampCase
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) < 100 {
		t.Fatalf("only %d stamp cases", len(cases))
	}
	return cases
}

// TestFormatStampMatchesPython: FormatStamp gives byte for byte what
// Python's datetime.isoformat() gave for the same instant (fixture written
// by Python), ParseStamp inverts it, and byte order is time order.
func TestFormatStampMatchesPython(t *testing.T) {
	checkStamps(t, loadStamps(t, committedFixtures))
}

func checkStamps(t *testing.T, cases []stampCase) {
	t.Helper()
	for i, c := range cases {
		at := time.UnixMicro(c.UnixMicro)
		if got := FormatStamp(at); got != c.ISO {
			t.Errorf("FormatStamp(%d) = %q, python %q", c.UnixMicro, got, c.ISO)
		}
		// Sub-microsecond digits are truncated, never rounded up.
		if got := FormatStamp(at.Add(999 * time.Nanosecond)); got != c.ISO {
			t.Errorf("FormatStamp(%d+999ns) = %q, want %q", c.UnixMicro, got, c.ISO)
		}
		// Another zone, same instant, same text.
		if got := FormatStamp(at.In(time.FixedZone("x", -6*3600))); got != c.ISO {
			t.Errorf("FormatStamp in another zone = %q, want %q", got, c.ISO)
		}
		back, ok := ParseStamp(c.ISO)
		if !ok || back.UnixMicro() != c.UnixMicro {
			t.Errorf("ParseStamp(%q) = %v %v, want %d", c.ISO, back.UnixMicro(), ok, c.UnixMicro)
		}
		if i > 0 { // the fixture is sorted by instant
			if p := cases[i-1]; !(p.ISO < c.ISO) {
				t.Errorf("byte order broke time order: %q !< %q", p.ISO, c.ISO)
			}
		}
	}
}

func TestStampByteOrderIsTimeOrder(t *testing.T) {
	rnd := rand.New(rand.NewSource(3))
	base := time.Date(2026, 12, 23, 23, 59, 58, 0, time.UTC)
	for i := 0; i < 20000; i++ {
		// Dense around second boundaries, where the fraction is dropped.
		a := base.Add(time.Duration(rnd.Intn(4_000_000)) * time.Microsecond)
		b := base.Add(time.Duration(rnd.Intn(4_000_000)) * time.Microsecond)
		if rnd.Intn(4) == 0 {
			a = a.Truncate(time.Second)
		}
		if rnd.Intn(4) == 0 {
			b = b.Truncate(time.Second)
		}
		sa, sb := FormatStamp(a), FormatStamp(b)
		if (sa < sb) != a.Before(b) || (sa == sb) != a.Equal(b) {
			t.Fatalf("%q vs %q disagree with %v vs %v", sa, sb, a, b)
		}
	}
}

func TestParseStampRefusesOtherShapes(t *testing.T) {
	for _, s := range []string{"", "2026-12-23T12:00:00", "2026-12-23T12:00:00Z", "2026-12-23 12:00:00+00:00",
		"2026-12-23T12:00:00-06:00", "2026-12-23T12:00:00.5+00:00", "garbage", "2026-13-40T12:00:00+00:00"} {
		if _, ok := ParseStamp(s); ok {
			t.Errorf("ParseStamp(%q) accepted", s)
		}
	}
}
