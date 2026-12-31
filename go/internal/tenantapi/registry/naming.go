package registry

import (
	"crypto/sha1"
	"encoding/hex"
	"strconv"
	"strings"
)

// Physical names and build-spec identity (plan 4.3.1). Go never derives a
// name for a registry row: Entry.Collection and Entry.TextIndex are read as
// stored. These functions exist for the settings-derived default entry,
// which has no row, and for Entry.SpecHash on the JSON backend, which stores
// none. Each is a direct port, replayed against testdata/fixtures/
// naming_golden.json (written by the Python functions themselves).

// slug is stores/qdrant.py _slug: runs of [^a-zA-Z0-9] become "_", the ends
// are stripped of "_", lower-cased, cut to n characters (ASCII by then).
func slug(s string, n int) string {
	var b strings.Builder
	inRun := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		alnum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if alnum {
			b.WriteByte(c)
			inRun = false
		} else if !inRun {
			b.WriteByte('_')
			inRun = true
		}
	}
	out := strings.ToLower(strings.Trim(b.String(), "_"))
	if len(out) > n {
		out = out[:n]
	}
	return out
}

func sha1Hex8(s string) string {
	sum := sha1.Sum([]byte(s))
	return hex.EncodeToString(sum[:])[:8]
}

// NameInput is the argument list of stores/qdrant.py collection_name. A nil
// pointer is Python's None; Model nil and "" behave alike except where Python
// distinguishes them (it does not: both read as "" / "default").
type NameInput struct {
	Base  string
	Model *string
	Dim   int
	Chunk *string // canonical chunk descriptor; nil = legacy (model, dim) name
	Name  *string // named-library semantics when non-nil and non-empty
	Embed *string // role identity; nil or "" adds nothing
}

// CollectionName is stores/qdrant.py collection_name (lines 196-255).
func CollectionName(in NameInput) string {
	model := ""
	if in.Model != nil {
		model = *in.Model
	}
	modelOrDefault := model
	if modelOrDefault == "" {
		modelOrDefault = "default"
	}
	tail := ""
	if in.Embed != nil && *in.Embed != "" {
		tail = "|" + *in.Embed
	}
	dim := strconv.Itoa(in.Dim)
	if in.Name != nil && *in.Name != "" {
		name := *in.Name
		parts := []string{
			in.Base, "lib",
			strings.Trim(slug(name, 32), "_"),
			strings.Trim(slug(modelOrDefault, 24), "_"),
			dim,
		}
		chunk := ""
		if in.Chunk != nil {
			chunk = *in.Chunk
			parts = append(parts, strings.Trim(slug(chunk, 20), "_"))
		}
		parts = append(parts, sha1Hex8(name+"|"+model+"|"+dim+"|"+chunk+tail))
		kept := parts[:0]
		for _, p := range parts {
			if p != "" {
				kept = append(kept, p)
			}
		}
		return strings.Join(kept, "_")
	}
	s := slug(modelOrDefault, 40)
	if in.Chunk == nil {
		return in.Base + "_" + s + "_" + dim + "_" + sha1Hex8(model+tail)
	}
	chunk := *in.Chunk
	return in.Base + "_" + s + "_" + dim + "_" + slug(chunk, 24) + "_" +
		sha1Hex8(model+"|"+dim+"|"+chunk+tail)
}

// ChunkDescriptor is provenance.py chunk_descriptor: method/size/overlap,
// plus the params as sorted compact ASCII JSON when params is non-empty.
func ChunkDescriptor(method string, size, overlap *int, params map[string]any) (string, error) {
	parts := []string{method, "", ""}
	if size != nil {
		parts[1] = strconv.Itoa(*size)
	}
	if overlap != nil {
		parts[2] = strconv.Itoa(*overlap)
	}
	if len(params) > 0 {
		js, err := pyDumps(params, true, true)
		if err != nil {
			return "", err
		}
		parts = append(parts, js)
	}
	return strings.Join(parts, "/"), nil
}

// RoleFields are the four role fields of embed_input.py ROLE_FIELDS.
type RoleFields struct {
	QueryPrefix    *string
	PassagePrefix  *string
	QueryExtraBody map[string]any // nil = None
	OutputDim      *int
}

// RoleIdentity is embed_input.py role_identity: "" when no field is set (an
// empty prefix or {} counts as unset), else sorted compact non-ASCII JSON of
// the set fields.
func RoleIdentity(f RoleFields) (string, error) {
	out := map[string]any{}
	if f.QueryPrefix != nil && *f.QueryPrefix != "" {
		out["embedding_query_prefix"] = *f.QueryPrefix
	}
	if f.PassagePrefix != nil && *f.PassagePrefix != "" {
		out["embedding_passage_prefix"] = *f.PassagePrefix
	}
	if len(f.QueryExtraBody) > 0 {
		out["embedding_query_extra_body"] = f.QueryExtraBody
	}
	if f.OutputDim != nil {
		// Python skips only None, "" and {}: an output dim of 0 is "set"
		// (unreachable: the spec validator requires >= 1).
		out["embedding_output_dim"] = *f.OutputDim
	}
	if len(out) == 0 {
		return "", nil
	}
	return pyDumps(out, true, false)
}

// SpecHash is provenance.py spec_hash.
func SpecHash(model string, dim int, chunk, embed string) string {
	key := model + "|" + strconv.Itoa(dim) + "|" + chunk
	if embed != "" {
		key += "|" + embed
	}
	return sha1Hex8(key)
}

// DerivedInput is what api/deps.py _derived_collection_name reads from the
// settings for the settings-derived default collection.
type DerivedInput struct {
	Explicit     string // QDRANT_COLLECTION_EXPLICIT
	Base         string // QDRANT_COLLECTION
	Model        string // EMBEDDING_MODEL
	Dim          int    // EMBEDDING_MODEL_DIM
	IncludeChunk bool   // COLLECTION_NAME_INCLUDE_CHUNK
	ChunkMethod  string // settings.unrecorded_chunk_method()
	ChunkSize    *int
	ChunkOverlap *int
	RoleIdentity string // role_identity(resolve_policy(settings).role_fields())
}

// DerivedCollectionName is api/deps.py _derived_collection_name (137-168).
func DerivedCollectionName(in DerivedInput) (string, error) {
	if in.Explicit != "" {
		return in.Explicit, nil
	}
	model := in.Model
	ni := NameInput{Base: in.Base, Model: &model, Dim: in.Dim}
	if in.IncludeChunk {
		c, err := ChunkDescriptor(in.ChunkMethod, in.ChunkSize, in.ChunkOverlap, nil)
		if err != nil {
			return "", err
		}
		ni.Chunk = &c
	}
	if in.RoleIdentity != "" {
		e := in.RoleIdentity
		ni.Embed = &e
	}
	return CollectionName(ni), nil
}

// DerivedTextIndex is api/deps.py _es_index_name (1381-1394): a pinned
// explicit collection also names the ES index unless ELASTICSEARCH_INDEX was
// changed from its default.
func DerivedTextIndex(explicit, esIndex, esIndexDefault string) string {
	if explicit != "" && esIndex == esIndexDefault {
		return explicit
	}
	return esIndex
}
