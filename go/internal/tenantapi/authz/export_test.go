package authz

import "github.com/ragstack/ragstack/internal/tenantapi/registry"

// Test-only exports.

var PyRepr = pyRepr

// ViewInfo is what the view tests read.
type ViewInfo struct {
	Collections []Collection
	DefaultID   string
	CoResident  map[string]bool
	// DefaultMissing: the configured default names no entry.
	DefaultMissing bool
}

func BuildViewForTest(entries []registry.Entry, derived *Derived, configuredDefault string) (ViewInfo, error) {
	v, err := buildView(entries, derived, configuredDefault)
	if err != nil {
		return ViewInfo{}, err
	}
	co := map[string]bool{}
	for _, c := range v.cols {
		co[c.ID] = v.coResident(c)
	}
	return ViewInfo{Collections: v.cols, DefaultID: v.defaultID, CoResident: co, DefaultMissing: v.defaultMissing}, nil
}
