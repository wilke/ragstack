package settings

import (
	"testing"

	shared "github.com/ragstack/ragstack/internal/settings"
)

// TestSharedFieldClassesMatchClassify is plan step P2's class-equality test:
// the shared field table (internal/settings) and this package's Classify
// must agree on the secrecy class of every config.py field, so the two
// cannot drift before Classify is replaced by a lookup in the shared table.
// Retired keys are Unsupported in both. A Go-only setting the ctl does not
// classify yet is skipped; once the ctl classifies one, the two must agree.
func TestSharedFieldClassesMatchClassify(t *testing.T) {
	inConfig := map[string]bool{}
	for _, k := range settingsFields(t) {
		inConfig[k] = true
	}
	n := 0
	for _, f := range shared.Fields() {
		ctl := Classify(f.Name)
		if _, retired := Retired(f.Name); retired {
			ctl = Unsupported
		}
		if f.GoOnly && ctl == Unsupported {
			continue
		}
		if !f.GoOnly {
			n++
			if !inConfig[f.Name] {
				t.Errorf("shared table field %s is not a config.py Settings field", f.Name)
			}
		}
		if f.Class.String() != ctl.String() {
			t.Errorf("%s: shared table says %s, ctl Classify says %s", f.Name, f.Class, ctl)
		}
	}
	if n != len(inConfig) {
		t.Errorf("shared table has %d config.py fields, config.py has %d", n, len(inConfig))
	}
}
