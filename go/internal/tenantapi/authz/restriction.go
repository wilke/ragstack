package authz

import "sort"

// Restriction is GET /v1/stats/tenants' restricted_to
// (api/routers/stats.py:213-215): the collection ids p's tenant is confined
// to by TENANT_COLLECTIONS, sorted, with the pointer name "default" replaced
// by the id it points at (CollectionRegistry.permitted). restricted is
// false when the tenant is unrestricted. The ids are the operator's list as
// written: they need not be registered.
//
// It describes the caller's own confinement only; nothing about another
// tenant is returned.
func (a *Authorizer) Restriction(p Principal) (ids []string, restricted bool, err error) {
	w, err := identify(p)
	if err != nil {
		return nil, false, err
	}
	v, err := a.view()
	if err != nil {
		return nil, false, err
	}
	set, confined := permitted(a.cfg.TenantCollections, w.subject, v)
	if !confined {
		return nil, false, nil
	}
	ids = make([]string, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, true, nil
}

// Policy is the whole TENANT_COLLECTIONS map, which names other tenants:
// GET /v1/stats/tenants shows it to an administrator only
// (api/routers/stats.py:226-230). The caller must have checked the role; a
// copy is returned.
func (a *Authorizer) Policy() map[string][]string {
	out := make(map[string][]string, len(a.cfg.TenantCollections))
	for k, v := range a.cfg.TenantCollections {
		out[k] = append([]string{}, v...)
	}
	return out
}
