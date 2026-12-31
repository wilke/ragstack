package jobstore

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

// ErrUnavailable: the job store could not be read (file missing or
// unreadable, a lock that outlived the busy timeout, a table shape this
// reader does not know). Handlers answer 503. It is never turned into an
// empty answer: "unknown" means the store was read and has no such job
// visible to the caller, never that it could not be read.
var ErrUnavailable = errors.New("job store unavailable")

// UnavailableError wraps the cause. errors.Is(err, ErrUnavailable); the cause
// (e.g. a *SchemaError) is reachable with errors.As.
type UnavailableError struct {
	Source string
	Err    error
}

func (e *UnavailableError) Error() string {
	return fmt.Sprintf("job store %s unavailable: %v", e.Source, e.Err)
}

func (e *UnavailableError) Unwrap() error { return e.Err }

func (e *UnavailableError) Is(target error) bool { return target == ErrUnavailable }

func unavailable(src string, err error) error {
	var u *UnavailableError
	if errors.As(err, &u) {
		return err
	}
	return &UnavailableError{Source: src, Err: err}
}

// DecodeError is a stored row Python itself could not decode (it raises,
// and the route answers 500): a chunk_ids or warnings column that is not a
// JSON list of strings, a NULL or non-text value in a text column, text
// that is not UTF-8. Handlers answer 500, as Python does; a row is never
// skipped or patched up.
type DecodeError struct {
	Source string
	JobID  string
	Column string
	Reason string
}

func (e *DecodeError) Error() string {
	return fmt.Sprintf("job store %s: job %q: column %s: %s", e.Source, e.JobID, e.Column, e.Reason)
}

// LimitError is a List limit outside [MinLimit, MaxLimit]. The store refuses
// it rather than clamping (SQLite reads LIMIT -1 as "no limit"); the HTTP
// layer answers 422 before it gets here, as FastAPI does.
type LimitError struct{ Limit int }

func (e *LimitError) Error() string {
	return fmt.Sprintf("job list limit %d is outside [%d, %d]", e.Limit, MinLimit, MaxLimit)
}

// columnsRead are the columns this reader selects, per table, in SELECT
// order (jobstore.py _get_sync / _list_jobs_sync / _item_counts_sync).
var jobColumns = []string{
	"job_id", "status", "source", "chunk_ids", "error", "tenant_id", "archive_ref",
	"updated_at", "collection_id", "kind", "warnings",
}

var itemColumns = []string{"job_id", "status"}

// columnSince names the first ragstack release whose job store creates or
// migrates in each column (git history of python/ragstack/jobstore.py:
// jobs in v0.4.0 (c73da0cc), job_items in v0.5.0 (25c8cee3), tenant_id,
// archive_ref, updated_at, collection_id and kind in v1.4.0, warnings in
// v1.6.21 (7c8138c8)). No schema version exists (plan 4.4); this table IS
// the shape check.
var columnSince = map[string]string{
	"jobs.tenant_id": "v1.4.0", "jobs.archive_ref": "v1.4.0", "jobs.updated_at": "v1.4.0",
	"jobs.collection_id": "v1.4.0", "jobs.kind": "v1.4.0", "jobs.warnings": "v1.6.21",
}

func since(table, col string) string {
	if v, ok := columnSince[table+"."+col]; ok {
		return v
	}
	if table == "job_items" {
		return "v0.5.0"
	}
	return "v0.4.0"
}

// SchemaError is a job database this reader refuses to read.
type SchemaError struct {
	Where   string
	Table   string
	Missing []string // empty when the table itself is absent
	// NotTable is the sqlite_master type of an object named Table that is
	// not a real table (a view); "" otherwise.
	NotTable string
}

func (e *SchemaError) Error() string {
	if e.NotTable != "" {
		return fmt.Sprintf("job store %s: `%s` is a %s, not a table; the Go API reads only the "+
			"tables the Python API creates", e.Where, e.Table, e.NotTable)
	}
	if len(e.Missing) == 0 {
		return fmt.Sprintf("job store %s: no %s table; the Python API creates it on boot, and "+
			"the Go API never runs DDL", e.Where, e.Table)
	}
	parts := make([]string, len(e.Missing))
	for i, c := range e.Missing {
		parts[i] = fmt.Sprintf("%s (added in ragstack %s)", c, since(e.Table, c))
	}
	return fmt.Sprintf("job store %s: the %s table lacks %s. It was written by an older Python "+
		"API, which migrates it on boot; the Go API never migrates. Start the tenant's current "+
		"Python API once (or upgrade it), then retry", e.Where, e.Table, strings.Join(parts, ", "))
}

// checkColumns compares a table's column names with the columns read.
func checkColumns(where, table string, want []string, have map[string]bool) error {
	if len(have) == 0 {
		return &SchemaError{Where: where, Table: table}
	}
	var missing []string
	for _, c := range want {
		if !have[c] {
			missing = append(missing, c)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return &SchemaError{Where: where, Table: table, Missing: missing}
	}
	return nil
}
