package wire

// StoreCount is one store's tenant-filtered count; Count is null when the
// store is unavailable.
type StoreCount struct {
	Backend   string `json:"backend"`
	Available bool   `json:"available"`
	Count     *int   `json:"count"`
}

// StoreStatsResponse is GET /v1/stats/stores.
type StoreStatsResponse struct {
	Tenants []string   `json:"tenants"`
	Vector  StoreCount `json:"vector"`
	Text    StoreCount `json:"text"`
	Graph   StoreCount `json:"graph"`
}

func (r StoreStatsResponse) MarshalJSON() ([]byte, error) {
	type plain StoreStatsResponse
	r.Tenants = strs(r.Tenants)
	return Marshal(plain(r))
}

// TenantCollectionCount is one (tenant, collection) cell; both counts are
// always sent and null when not counted.
type TenantCollectionCount struct {
	Collection  string `json:"collection"`
	Label       string `json:"label"`
	VectorCount *int   `json:"vector_count"`
	TextCount   *int   `json:"text_count"`
}

// TenantRow is one readable tenant of GET /v1/stats/tenants.
type TenantRow struct {
	Tenant      string                  `json:"tenant"`
	Own         bool                    `json:"own"`
	Collections []TenantCollectionCount `json:"collections"`
}

func (r TenantRow) MarshalJSON() ([]byte, error) {
	type plain TenantRow
	if r.Collections == nil {
		r.Collections = []TenantCollectionCount{}
	}
	return Marshal(plain(r))
}

// TenantsResponse is GET /v1/stats/tenants. RestrictedTo is null (nil) when
// unrestricted and [] when restricted to nothing; Policy is null for
// non-admins. Both are always present. The contract for this operation lives
// only in openapi.yaml (components.schemas.TenantsResponse), not in
// contracts/schemas.
type TenantsResponse struct {
	Tenant       string              `json:"tenant"`
	Role         string              `json:"role"`
	Readable     []string            `json:"readable"`
	RestrictedTo []string            `json:"restricted_to"`
	AuthEnabled  bool                `json:"auth_enabled"`
	Policy       map[string][]string `json:"policy"`
	Tenants      []TenantRow         `json:"tenants"`
}

func (r TenantsResponse) MarshalJSON() ([]byte, error) {
	type plain TenantsResponse
	r.Readable = strs(r.Readable)
	if r.Tenants == nil {
		r.Tenants = []TenantRow{}
	}
	return Marshal(plain(r))
}

// EndpointStatus is one probed model endpoint; nullable fields are always
// sent.
type EndpointStatus struct {
	URL         string   `json:"url"`
	Reachable   bool     `json:"reachable"`
	LatencyMS   *float64 `json:"latency_ms"`
	Detail      *string  `json:"detail"`
	InFlight    *int     `json:"in_flight"`
	PoolHealthy *bool    `json:"pool_healthy"`
}

// ModelStatus is one model of GET /v1/stats/models (role embedding, llm or
// reranker).
type ModelStatus struct {
	Role      string           `json:"role"`
	Model     string           `json:"model"`
	Backend   *string          `json:"backend"`
	Dim       *int             `json:"dim"`
	Endpoints []EndpointStatus `json:"endpoints"`
	Reachable bool             `json:"reachable"`
	Note      *string          `json:"note"`
}

func (m ModelStatus) MarshalJSON() ([]byte, error) {
	type plain ModelStatus
	if m.Endpoints == nil {
		m.Endpoints = []EndpointStatus{}
	}
	return Marshal(plain(m))
}

// ModelsStatusResponse is GET /v1/stats/models.
type ModelsStatusResponse struct {
	Models []ModelStatus `json:"models"`
}

func (r ModelsStatusResponse) MarshalJSON() ([]byte, error) {
	type plain ModelsStatusResponse
	if r.Models == nil {
		r.Models = []ModelStatus{}
	}
	return Marshal(plain(r))
}
