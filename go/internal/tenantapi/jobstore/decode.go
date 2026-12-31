package jobstore

import (
	"bytes"
	"encoding/json"
	"fmt"
	"unicode/utf8"
)

// Job is one jobs row, decoded the way SqliteJobStore._row_to_job does
// (jobstore.py:523-538) into IngestJob (jobstore.py:36-92). The json tags
// are IngestJob's field names, so a Job marshals like model_dump(mode="json").
type Job struct {
	JobID        string   `json:"job_id"`
	Status       string   `json:"status"`
	Source       string   `json:"source"`
	ChunkIDs     []string `json:"chunk_ids"` // never nil
	Error        string   `json:"error"`
	TenantID     string   `json:"tenant_id"` // "" = unstamped legacy row (pre-#130)
	ArchiveRef   string   `json:"archive_ref"`
	UpdatedAt    string   `json:"updated_at"` // "YYYY-MM-DDTHH:MM:SS+00:00" or "" (legacy); opaque here
	CollectionID string   `json:"collection_id"`
	Kind         string   `json:"kind"`     // "" ingest | "graph"
	Warnings     []string `json:"warnings"` // never nil
}

// row is the raw column values of one jobs row in jobColumns order, as the
// driver returns them (string, []byte, int64, float64 or nil).
type row []any

// tenant decodes only the tenant_id column: the scope decision is taken on
// it before the rest of the row is decoded (see Store.visible).
func (r row) tenant(src string) (string, error) {
	id, _ := r[0].(string)
	return text(src, id, "tenant_id", r[5])
}

func (r row) id() string {
	switch v := r[0].(type) {
	case string:
		return v
	case []byte:
		return string(v)
	}
	return fmt.Sprint(r[0])
}

// decode mirrors _row_to_job:
//
//	chunk_ids=json.loads(chunk_ids)          a JSON list of strings, else error
//	kind=kind or ""                          NULL or "" -> ""
//	warnings=json.loads(warnings or "[]")    NULL or "" -> []; else a JSON list of strings
//
// and pydantic's IngestJob validation: every other column must be text (a
// NULL or a number in a str field raises ValidationError). Text must be
// UTF-8 (Python's sqlite3 raises OperationalError otherwise). Columns are
// NOT NULL in every DDL Python ever shipped, so the NULL branches only
// matter for a damaged file.
func (r row) decode(src string) (*Job, error) {
	id := r.id()
	var j Job
	var err error
	str := func(col string, v any) string {
		if err != nil {
			return ""
		}
		var s string
		s, err = text(src, id, col, v)
		return s
	}
	j.JobID = str("job_id", r[0])
	j.Status = str("status", r[1])
	j.Source = str("source", r[2])
	chunks := str("chunk_ids", r[3])
	j.Error = str("error", r[4])
	j.TenantID = str("tenant_id", r[5])
	j.ArchiveRef = str("archive_ref", r[6])
	j.UpdatedAt = str("updated_at", r[7])
	j.CollectionID = str("collection_id", r[8])
	if r[9] != nil {
		j.Kind = str("kind", r[9])
	}
	warnings := ""
	if r[10] != nil {
		warnings = str("warnings", r[10])
	}
	if err != nil {
		return nil, err
	}
	if j.ChunkIDs, err = strList(src, id, "chunk_ids", chunks); err != nil {
		return nil, err
	}
	if warnings == "" {
		warnings = "[]"
	}
	if j.Warnings, err = strList(src, id, "warnings", warnings); err != nil {
		return nil, err
	}
	return &j, nil
}

// text is a str column. string and BLOB ([]byte) values are accepted when
// they are UTF-8; NULL and numbers are refused as pydantic refuses them.
func text(src, id, col string, v any) (string, error) {
	var s string
	switch t := v.(type) {
	case string:
		s = t
	case []byte:
		s = string(t)
	case nil:
		return "", &DecodeError{Source: src, JobID: id, Column: col, Reason: "NULL in a text column"}
	default:
		return "", &DecodeError{Source: src, JobID: id, Column: col,
			Reason: fmt.Sprintf("a %T where Python requires a string", v)}
	}
	if !utf8.ValidString(s) {
		return "", &DecodeError{Source: src, JobID: id, Column: col, Reason: "text is not valid UTF-8"}
	}
	return s, nil
}

// strList is json.loads(s) validated as list[str]: a JSON array whose
// elements are all strings. "null", an object, a number array or text that
// is not JSON are errors (Python: JSONDecodeError or ValidationError).
func strList(src, id, col, s string) ([]string, error) {
	fail := func(reason string) error {
		return &DecodeError{Source: src, JobID: id, Column: col, Reason: reason}
	}
	trimmed := bytes.TrimLeft([]byte(s), " \t\r\n")
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, fail("not a JSON list")
	}
	var raw []json.RawMessage
	if err := json.Unmarshal([]byte(s), &raw); err != nil {
		return nil, fail("not a JSON list: " + err.Error())
	}
	out := make([]string, 0, len(raw))
	for _, el := range raw {
		if len(el) == 0 || el[0] != '"' {
			return nil, fail("a list element is not a string")
		}
		var v string
		if err := json.Unmarshal(el, &v); err != nil {
			return nil, fail(err.Error())
		}
		out = append(out, v)
	}
	return out, nil
}
