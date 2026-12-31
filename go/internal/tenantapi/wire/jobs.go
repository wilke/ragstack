package wire

// DocumentInfo is one element of the GET /v1/documents array. The next-page
// cursor travels in the X-Next-Cursor header, not the body.
type DocumentInfo struct {
	DocID    string         `json:"doc_id"`
	Source   string         `json:"source"`
	Metadata map[string]any `json:"metadata"`
}

func (d DocumentInfo) MarshalJSON() ([]byte, error) {
	type plain DocumentInfo
	d.Metadata = obj(d.Metadata)
	return Marshal(plain(d))
}

// DocumentList is the GET /v1/documents body: a bare JSON array, [] when empty.
type DocumentList []DocumentInfo

func (l DocumentList) MarshalJSON() ([]byte, error) {
	if l == nil {
		l = DocumentList{}
	}
	return Marshal([]DocumentInfo(l))
}

// Ingest job statuses a read can report.
const StatusUnknown = "unknown"

// IngestItemCounts is per-document progress; Python always sends all four.
type IngestItemCounts struct {
	Total     int `json:"total"`
	Completed int `json:"completed"`
	Failed    int `json:"failed"`
	Pending   int `json:"pending"`
}

// IngestResponse is GET /v1/ingest/{job_id}. Items and Collection are always
// present and null when unknown (an unknown or foreign job_id answers
// status "unknown", empty chunk_ids, null items and collection); ChunkIDs and
// Warnings are always arrays.
type IngestResponse struct {
	JobID      string            `json:"job_id"`
	Status     string            `json:"status"`
	ChunkIDs   []string          `json:"chunk_ids"`
	Items      *IngestItemCounts `json:"items"`
	Collection *string           `json:"collection"`
	Warnings   []string          `json:"warnings"`
}

func (r IngestResponse) MarshalJSON() ([]byte, error) {
	type plain IngestResponse
	r.ChunkIDs = strs(r.ChunkIDs)
	r.Warnings = strs(r.Warnings)
	return Marshal(plain(r))
}

// JobItemCounts is the per-job item tally of GET /v1/jobs.
type JobItemCounts struct {
	Pending   int `json:"pending"`
	Completed int `json:"completed"`
	Failed    int `json:"failed"`
}

// JobSummary is one job of GET /v1/jobs. Error is "" when none.
type JobSummary struct {
	JobID    string        `json:"job_id"`
	Status   string        `json:"status"`
	Source   string        `json:"source"`
	Error    string        `json:"error"`
	Chunks   int           `json:"chunks"`
	Items    JobItemCounts `json:"items"`
	Warnings []string      `json:"warnings"`
}

func (j JobSummary) MarshalJSON() ([]byte, error) {
	type plain JobSummary
	j.Warnings = strs(j.Warnings)
	return Marshal(plain(j))
}

// JobsResponse is GET /v1/jobs (newest first).
type JobsResponse struct {
	Jobs []JobSummary `json:"jobs"`
}

func (r JobsResponse) MarshalJSON() ([]byte, error) {
	type plain JobsResponse
	if r.Jobs == nil {
		r.Jobs = []JobSummary{}
	}
	return Marshal(plain(r))
}
