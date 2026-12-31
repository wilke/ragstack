package authz

import (
	"fmt"
	"sort"
	"strings"

	"github.com/ragstack/ragstack/internal/tenantapi/registry"
)

// Collection is one entry of the serving registry: what Python's
// CollectionRegistry holds (api/collections.py:160), which is the stored
// rows plus, unless a row claims its stores, the settings-derived legacy
// shared surface (api/deps.py:1171-1189, 1284-1310).
type Collection struct {
	ID string
	// Physical is the Qdrant collection; TextIndex the effective ES index.
	Physical  string
	TextIndex string
	// SharedSurface is CollectionEntry.is_shared_surface: the
	// settings-derived collection, where the per-chunk tenant_id is the
	// isolation and the owner row is a backfill artifact. Never true for a
	// stored row (deps.py:607).
	SharedSurface bool
	// Pointer reports whether this is the GLOBAL default pointer's target
	// (registry.default_id): the listing's per-item is_default. It is not
	// "the default for this caller"; see Listing.Default.
	Pointer bool
	// Entry is the stored row; nil for the settings-derived entry.
	Entry *registry.Entry
}

// Derived names the settings-derived collection's two physical legs
// (deps.derived_default_stores). Its registry id is its Qdrant name.
type Derived struct {
	Collection string
	TextIndex  string // "" = same as Collection
}

func (d Derived) esIndex() string {
	if d.TextIndex != "" {
		return d.TextIndex
	}
	return d.Collection
}

// view is the serving registry built from one snapshot.
type view struct {
	cols      []Collection
	idx       map[string]int
	defaultID string // registry.default_id; "" when nothing is the pointer
	// defaultMissing: DEFAULT_COLLECTION_ID is set and names no entry.
	// defaultID then matches nothing and the default-collection path is
	// refused (Authorizer.Visible); it is never replaced by another entry.
	defaultMissing bool
	shared         map[string]bool
}

// defaultErr describes defaultMissing (deps.py:1371-1377).
func (v *view) defaultErr() error {
	ids := make([]string, len(v.cols))
	for i, c := range v.cols {
		ids[i] = c.ID
	}
	sort.Strings(ids)
	return fmt.Errorf("authz: DEFAULT_COLLECTION_ID=%q names no registered collection (have: %q). "+
		"It is the collection every request that omits 'collection' resolves to; refusing to "+
		"resolve such requests to any other collection", v.defaultID, ids)
}

func (v *view) get(id string) (Collection, bool) {
	i, ok := v.idx[id]
	if !ok {
		return Collection{}, false
	}
	return v.cols[i], true
}

// coResident is the second half of scope._widening_eligible (scope.py:33-37):
// another entry serves the same Qdrant collection or the same ES index.
func (v *view) coResident(c Collection) bool {
	return v.shared["q\x00"+c.Physical] || v.shared["e\x00"+c.TextIndex]
}

// buildView ports the entry list and default pointer of
// _build_collection_registry (deps.py:1136-1334) and _resolve_default_id
// (1350-1378) for the parts that do not need a store: the derived entry
// goes first unless one row claims BOTH of its legs; a row that claims one
// leg, or takes the derived id over other stores, is the same error it is
// in Python (there a startup failure, here an unusable registry: 503).
//
// A configured DEFAULT_COLLECTION_ID that names no entry is recorded as
// defaultMissing, not returned as an error: New turns it into a construction
// error when the registry can be read then (Python's startup failure,
// deps.py:1371-1377), and because the registry reloads while the process
// runs, Visible turns it into a 503 on the default-collection path at
// request time. In neither case does another entry become the default.
func buildView(entries []registry.Entry, derived *Derived, configuredDefault string) (*view, error) {
	v := &view{idx: map[string]int{}, shared: map[string]bool{}}
	var claimed string
	if derived != nil {
		var vec, es *registry.Entry
		for i := range entries {
			e := &entries[i]
			if e.ID == derived.Collection &&
				(e.Collection != derived.Collection || e.ESIndex() != derived.esIndex()) {
				return nil, fmt.Errorf("collection registry: row %q takes the id of the "+
					"settings-derived collection but serves other stores", e.ID)
			}
			if vec == nil && e.Collection == derived.Collection {
				vec = e
			}
			if es == nil && e.ESIndex() == derived.esIndex() {
				es = e
			}
		}
		if (vec == nil) != (es == nil) || (vec != nil && vec.ID != es.ID) {
			return nil, fmt.Errorf("collection registry: a configured collection claims only "+
				"one leg of the server default (vectors=%q, text index=%q)",
				derived.Collection, derived.esIndex())
		}
		if vec == nil {
			v.cols = append(v.cols, Collection{ID: derived.Collection, Physical: derived.Collection,
				TextIndex: derived.esIndex(), SharedSurface: true})
			claimed = derived.Collection
		} else {
			claimed = vec.ID
		}
	}
	for i := range entries {
		e := &entries[i]
		if e.ID == registry.ReservedID {
			continue // never an entry (deps.py:1202-1213); the readers drop it already
		}
		v.cols = append(v.cols, Collection{ID: e.ID, Physical: e.Collection, TextIndex: e.ESIndex(), Entry: e})
	}
	v.defaultID = strings.TrimSpace(configuredDefault)
	configured := v.defaultID != ""
	if !configured {
		v.defaultID = claimed
	}
	seenQ, seenE := map[string]bool{}, map[string]bool{}
	for i := range v.cols {
		c := &v.cols[i]
		if _, dup := v.idx[c.ID]; dup {
			return nil, fmt.Errorf("collection registry: duplicate collection id %q", c.ID)
		}
		v.idx[c.ID] = i
		c.Pointer = c.ID == v.defaultID
		if seenQ[c.Physical] {
			v.shared["q\x00"+c.Physical] = true
		}
		if seenE[c.TextIndex] {
			v.shared["e\x00"+c.TextIndex] = true
		}
		seenQ[c.Physical], seenE[c.TextIndex] = true, true
	}
	if _, ok := v.idx[v.defaultID]; configured && !ok {
		v.defaultMissing = true
	}
	return v, nil
}

// permitted is tenancy.allowed_collection_ids (tenancy.py:53-68) followed by
// CollectionRegistry.permitted (collections.py:244-251): nil, false when the
// tenant is unrestricted (no mapping, or the tenant is not listed); else the
// set it is confined to, with the pointer name "default" replaced by the id
// it points at. A listed tenant with an empty list is confined to nothing.
func permitted(mapping map[string][]string, tenant string, v *view) (map[string]bool, bool) {
	if len(mapping) == 0 {
		return nil, false
	}
	listed, ok := mapping[tenant]
	if !ok {
		return nil, false
	}
	set := make(map[string]bool, len(listed))
	for _, id := range listed {
		if id == registry.ReservedID {
			id = v.defaultID
		}
		set[id] = true
	}
	return set, true
}
