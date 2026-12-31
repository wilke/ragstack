package tenancy

// Only narrows s to the single tenant t: the scope of one cell of GET
// /v1/stats/tenants, which counts each readable tenant separately
// (api/routers/stats.py _probe: probe_tenant_count(store, [tenant])). It
// returns false, and the zero Scope, when t is not in s, so a narrowed scope
// is always a subset of one an authorization decision produced: narrowing
// can never add a tenant.
func (s Scope) Only(t string) (Scope, bool) {
	for _, have := range s.tenants {
		if have == t {
			return Scope{tenants: []string{t}, collection: s.collection}, true
		}
	}
	return Scope{}, false
}
