package registry

import (
	"fmt"
	"sort"
	"strings"
)

// sqlColumns is collection_store.py _COLUMNS (1494-1504), in its order: the
// exact column list Python's _SELECT reads. Go selects these and nothing
// else; extra columns (archive_version, anything a newer Python adds) are
// ignored. There is no SELECT *.
var sqlColumns = []string{
	"id", "label", "collection", "text_index", "embedding_api", "embedding_model",
	"embedding_model_dim", "embedding_endpoints", "embedding_sidecar_url",
	"chunk_method", "chunk_size", "chunk_overlap", "chunk_params",
	"spec_hash", "created_at", "updated_at", "owner", "max_chunks",
	"embedding_extra_body", "embedding_input_normalize", "embedding_max_input_chars",
	"embedding_input_overflow", "vector_datatype",
	"embedding_query_prefix", "embedding_passage_prefix", "embedding_query_extra_body",
	"embedding_output_dim",
	"state", "state_reason", "state_changed_at", "versions", "archive_pending",
	"last_accessed_at", "graph_archived_versions",
}

// columnSince names the first ragstack release whose collection store
// creates or migrates in each column (git history of collection_store.py:
// the base table and owner in v1.1.0, max_chunks and the lifecycle columns
// in v1.4.0, the input-policy, vector_datatype and role columns in v1.6.27).
// The schema has no version number (plan 4.4): this table IS the shape
// check. A table missing any column is a shape this reader does not know.
var columnSince = map[string]string{
	"max_chunks": "v1.4.0", "state": "v1.4.0", "state_reason": "v1.4.0",
	"state_changed_at": "v1.4.0", "versions": "v1.4.0", "archive_pending": "v1.4.0",
	"last_accessed_at": "v1.4.0", "graph_archived_versions": "v1.4.0",
	"embedding_extra_body": "v1.6.27", "embedding_input_normalize": "v1.6.27",
	"embedding_max_input_chars": "v1.6.27", "embedding_input_overflow": "v1.6.27",
	"vector_datatype": "v1.6.27", "embedding_query_prefix": "v1.6.27",
	"embedding_passage_prefix": "v1.6.27", "embedding_query_extra_body": "v1.6.27",
	"embedding_output_dim": "v1.6.27",
}

func since(col string) string {
	if v, ok := columnSince[col]; ok {
		return v
	}
	return "v1.1.0"
}

// SchemaError is a registry table this reader refuses to read.
type SchemaError struct {
	Where   string
	Missing []string // empty when the table itself is absent
	// NotTable is the sqlite_master type of a `collections` object that is
	// not a real table (a view); "" otherwise.
	NotTable string
}

func (e *SchemaError) Error() string {
	if e.NotTable != "" {
		return fmt.Sprintf("collection registry %s: `collections` is a %s, not a table; the "+
			"Go API reads only the table the Python API creates", e.Where, e.NotTable)
	}
	if len(e.Missing) == 0 {
		return fmt.Sprintf("collection registry %s: no collections table; the Python API "+
			"creates it on boot, and the Go API never runs DDL", e.Where)
	}
	parts := make([]string, len(e.Missing))
	for i, c := range e.Missing {
		parts[i] = fmt.Sprintf("%s (added in ragstack %s)", c, since(c))
	}
	return fmt.Sprintf("collection registry %s: the collections table lacks %s. This table "+
		"was written by an older Python API, which migrates it on boot; the Go API never "+
		"migrates. Start the tenant's current Python API once (or upgrade it), then retry",
		e.Where, strings.Join(parts, ", "))
}

// checkColumns compares the table's column names with sqlColumns.
func checkColumns(where string, have map[string]bool) error {
	if len(have) == 0 {
		return &SchemaError{Where: where}
	}
	var missing []string
	for _, c := range sqlColumns {
		if !have[c] {
			missing = append(missing, c)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return &SchemaError{Where: where, Missing: missing}
	}
	return nil
}

var selectSQL = "SELECT " + strings.Join(sqlColumns, ", ") + " FROM collections ORDER BY created_at, id"
