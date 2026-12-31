package wire

// HealthResponse is GET /health.
type HealthResponse struct {
	Status string `json:"status"`
}

// VersionResponse is GET /v1/version. Python always emits all six keys;
// GitTag and GitSHA are null when unknown. Python is the interpreter version:
// the Go API has no truthful value (plan Q6) and sends "" until the contract
// makes it optional.
type VersionResponse struct {
	Version   string  `json:"version"`
	GitTag    *string `json:"git_tag"`
	GitSHA    *string `json:"git_sha"`
	StartedAt string  `json:"started_at"`
	Python    string  `json:"python"`
	Impl      string  `json:"impl"`
}

// Impl values.
const (
	ImplPython = "python"
	ImplGo     = "go"
)

// Deep-health states.
const (
	StateOK       = "ok"
	StateDegraded = "degraded"
	StateDown     = "down"
	StateDisabled = "disabled"
)

// DeepCheck is one element of DeepHealthResponse.Checks. Python always
// serialises detail and latency_ms, as null when absent.
type DeepCheck struct {
	Name      string   `json:"name"`
	OK        bool     `json:"ok"`
	State     string   `json:"state"`
	Detail    *string  `json:"detail"`
	LatencyMS *float64 `json:"latency_ms"`
}

// DeepHealthResponse is GET /v1/health/deep (always 200).
type DeepHealthResponse struct {
	Status string      `json:"status"`
	Checks []DeepCheck `json:"checks"`
}

func (r DeepHealthResponse) MarshalJSON() ([]byte, error) {
	type plain DeepHealthResponse
	if r.Checks == nil {
		r.Checks = []DeepCheck{}
	}
	return Marshal(plain(r))
}
