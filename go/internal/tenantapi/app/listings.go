package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/authz"
	"github.com/ragstack/ragstack/internal/tenantapi/embed"
	"github.com/ragstack/ragstack/internal/tenantapi/httpapi"
	"github.com/ragstack/ragstack/internal/tenantapi/jobstore"
	"github.com/ragstack/ragstack/internal/tenantapi/obs"
	"github.com/ragstack/ragstack/internal/tenantapi/vector"
	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// The listing stack (plan step P19): GET /v1/collections, /v1/documents,
// /v1/ingest/{job_id} and /v1/jobs. It shares the read stack's registry,
// authorizer, lifecycle gate and store backends (buildRead passes them in)
// and adds the job store and the collection describer.
//
// The job store: JOB_STORE_BACKEND=sqlite opens JOB_STORE_PATH read-only
// (a failure is a startup error). memory (Python's default) keeps the jobs
// inside the Python process, where this process cannot see them: the two job
// routes then stay unserved (501) rather than answer "unknown" for jobs that
// exist; the reason is logged. postgres and any other value are refused at
// startup by jobstore.Open.

// listingDeps are what buildRead hands the listing stack.
type listingDeps struct {
	authz *authz.Authorizer
	gate  httpapi.LifecycleGate
	vec   vector.Backend
	txt   TextBackend
	touch func(id string)
}

// buildListings returns the listing handlers.
func buildListings(c Config, log *slog.Logger, d listingDeps) (map[string]http.Handler, error) {
	s := c.Settings
	var jobs httpapi.JobReader
	switch strings.ToLower(strings.TrimSpace(s.JobStoreBackend)) {
	case jobstore.BackendMemory, "":
		log.Warn("JOB_STORE_BACKEND=memory: jobs live inside the Python API's process; "+
			"GET /v1/ingest/{job_id} and GET /v1/jobs are not served by this process",
			slog.String(obs.LoggerKey, logger))
	default:
		cfg := jobstore.ConfigFromSettings(s)
		cfg.Logger = log
		st, err := jobstore.Open(context.Background(), cfg)
		if err != nil {
			return nil, err
		}
		jobs = st
	}
	limit := s.MaxListLimit
	if limit < 1 {
		return nil, fmt.Errorf("MAX_LIST_LIMIT=%d: must be >= 1", limit)
	}
	return httpapi.ListingHandlers(httpapi.ListingOptions{
		Authz:        d.authz,
		Gate:         d.gate,
		Stores:       listingStores{vec: d.vec, txt: d.txt},
		Describe:     &describer{st: s, log: log},
		Jobs:         jobs,
		MaxListLimit: limit,
		Touch:        d.touch,
		Logger:       log,
	})
}

// listingStores is httpapi.ListingStores over the read stack's backends.
// c.ID, c.Physical and c.TextIndex come from the registry, never from
// request data.
type listingStores struct {
	vec vector.Backend
	txt TextBackend
}

func (l listingStores) VectorCounter(c authz.Collection) (httpapi.CountVector, error) {
	return l.vec.Collection(c.ID, c.Physical)
}

func (l listingStores) TextCounter(c authz.Collection) (httpapi.CountText, error) {
	return l.txt.Store(c.ID, c.TextIndex)
}

func (l listingStores) TextLister(c authz.Collection) (httpapi.ListText, error) {
	return l.txt.Store(c.ID, c.TextIndex)
}

// describer is httpapi.Describer: collections.py _collection_info (213-275)
// without the counts.
type describer struct {
	st  *settings.Settings
	log *slog.Logger
}

// One registry entry never fails the listing. An entry this process cannot
// SERVE (its embedding endpoint is refused by MODEL_URL_ALLOWLIST; reads of
// it answer 503) is still an entry of the registry, and the Python API lists
// it: the listing reports what the row says and reaches no embedder, so it
// is described from embed.ListingPolicy, which applies no endpoint gate and
// carries no endpoint. Should even that fail for a row (the registry reader
// refuses every row it would fail on, so this is defence in depth), the
// entry is listed with the row's own fields and the default input policy,
// and the cause is logged. Only the settings-derived entry can fail, which
// is a tenant-wide misconfiguration that startup already refuses.
func (d *describer) Describe(c authz.Collection) (wire.CollectionInfo, error) {
	policy, err := embed.ListingPolicy(d.st, c.Entry)
	if err != nil {
		if c.Entry == nil {
			return wire.CollectionInfo{}, fmt.Errorf("collection %q: embedding policy: %w", c.ID, err)
		}
		d.log.Error("a registered collection's embedding policy cannot be resolved; listing it with the default policy",
			slog.String(obs.LoggerKey, logger), slog.String("coll", c.ID), slog.String("error", err.Error()))
		policy = embed.Policy{ExtraBody: map[string]any{}, Overflow: embed.OverflowWarn}
	}
	var info wire.CollectionInfo
	if e := c.Entry; e != nil {
		// build_collection_entry (deps.py:597-622) and the registry row's
		// lifecycle fields (_records_by_id).
		info = wire.CollectionInfo{
			ID: e.ID, Label: e.Label, Model: e.EmbeddingModel, Dim: e.EmbeddingModelDim,
			ChunkSize:      e.ChunkSize,
			State:          wire.Ptr(e.State),
			ArchivePending: wire.Ptr(e.ArchivePending),
			Versions:       append([]int{}, e.Versions...),
			VectorDatatype: e.VectorDatatype,
		}
		if info.Label == "" {
			info.Label = e.ID
		}
		if e.ChunkMethod != "" {
			info.ChunkMethod = wire.Ptr(e.ChunkMethod)
		}
	} else {
		// The settings-derived entry (deps.py:1166-1186): no registry row,
		// so no lifecycle fields and no recorded vector type.
		info = wire.CollectionInfo{
			ID: c.ID, Label: c.ID, Model: d.st.EmbeddingModel, Dim: d.st.EmbeddingModelDim,
			ChunkMethod: wire.Ptr(unrecordedChunkMethod(d.st)),
			ChunkSize:   wire.Ptr(d.st.ChunkSize),
		}
	}
	info.Provenance = readManifest(d.st.CollectionManifestDir, c.Physical, d.log)
	info.EmbeddingExtraBody = policy.ExtraBody
	info.EmbeddingInputNormalize = policy.Normalize
	info.EmbeddingMaxInputChars = policy.MaxChars
	info.EmbeddingInputOverflow = policy.Overflow
	info.EmbeddingQueryPrefix = policy.QueryPrefix
	info.EmbeddingPassagePrefix = policy.PassagePrefix
	info.EmbeddingQueryExtraBody = policy.QueryExtraBody
	if policy.OutputDim != 0 {
		info.EmbeddingOutputDim = wire.Ptr(policy.OutputDim)
	}
	return info, nil
}

// unrecordedChunkMethod is Settings.unrecorded_chunk_method (config.py:725):
// CHUNK_METHOD when the operator chose it, else "fixed". This process sees
// only the value, so a CHUNK_METHOD equal to its default is read as not
// chosen (see derivedDefault for the same limit).
func unrecordedChunkMethod(s *settings.Settings) string {
	def, _ := settings.Lookup("CHUNK_METHOD")
	if s.ChunkMethod != def.Default {
		return s.ChunkMethod
	}
	return "fixed"
}

// manifestUnsafe is provenance._safe_name's pattern.
var manifestUnsafe = regexp.MustCompile(`[^A-Za-z0-9_.-]+`)

// readManifest is provenance.read_manifest (provenance.py:199-211) plus the
// Provenance projection of _collection_info: nil when the directory is
// unset, the file is missing, or it does not validate as a
// CollectionManifest. The file name is the physical collection name made
// filesystem-safe, so it cannot leave dir.
func readManifest(dir, physical string, log *slog.Logger) *wire.Provenance {
	if dir == "" {
		return nil
	}
	path := filepath.Join(dir, manifestUnsafe.ReplaceAllString(physical, "_")+".json")
	b, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Warn("provenance: manifest unreadable", slog.String(obs.LoggerKey, logger),
				slog.String("path", path), slog.String("error", err.Error()))
		}
		return nil
	}
	p, err := decodeManifest(b)
	if err != nil {
		log.Warn("provenance: manifest unreadable", slog.String(obs.LoggerKey, logger),
			slog.String("path", path), slog.String("error", err.Error()))
		return nil
	}
	return p
}

var errManifest = errors.New("not a valid collection manifest")

// decodeManifest validates b as pydantic's CollectionManifest.model_validate_json
// does for the fields the listing reports: collection, model (str) and dim
// (int) required; str fields refuse every other JSON type; int fields take
// pydantic's lax inputs (an integral number, a bool, a numeric string);
// chunk_params an object; unknown keys ignored; the last of two equal keys
// wins.
func decodeManifest(b []byte) (*wire.Provenance, error) {
	if !utf8.Valid(b) {
		return nil, errManifest
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var raw map[string]json.RawMessage
	if err := dec.Decode(&raw); err != nil || raw == nil {
		return nil, errManifest
	}
	if len(bytes.TrimLeft(b[dec.InputOffset():], " \t\r\n")) != 0 {
		return nil, errManifest // trailing data
	}
	str := func(k string, required bool, def string) (string, error) {
		v, ok := raw[k]
		if !ok {
			if required {
				return "", errManifest
			}
			return def, nil
		}
		var s string
		if v[0] != '"' || json.Unmarshal(v, &s) != nil {
			return "", errManifest
		}
		return s, nil
	}
	optInt := func(k string, required bool) (*int, error) {
		v, ok := raw[k]
		if !ok {
			if required {
				return nil, errManifest
			}
			return nil, nil
		}
		if string(v) == "null" {
			if required {
				return nil, errManifest
			}
			return nil, nil
		}
		n, ok := laxInt(v)
		if !ok {
			return nil, errManifest
		}
		return &n, nil
	}
	var p wire.Provenance
	var err error
	if p.Collection, err = str("collection", true, ""); err != nil {
		return nil, err
	}
	if p.Model, err = str("model", true, ""); err != nil {
		return nil, err
	}
	if p.Dim, err = optInt("dim", true); err != nil {
		return nil, err
	}
	for _, f := range []struct {
		k   string
		dst *string
		def string
	}{{"embedding_api", &p.EmbeddingAPI, ""}, {"spec_hash", &p.SpecHash, ""}, {"corpus", &p.Corpus, ""},
		{"ingested_at", &p.IngestedAt, ""}, {"ragstack_version", &p.RagstackVersion, ""},
		{"source", &p.Source, "ingest"}} {
		if *f.dst, err = str(f.k, false, f.def); err != nil {
			return nil, err
		}
	}
	method, err := str("chunk_method", false, "")
	if err != nil {
		return nil, err
	}
	if method != "" {
		p.ChunkMethod = &method
	}
	if p.ChunkSize, err = optInt("chunk_size", false); err != nil {
		return nil, err
	}
	if p.ChunkOverlap, err = optInt("chunk_overlap", false); err != nil {
		return nil, err
	}
	if p.ChunkCount, err = optInt("chunk_count", false); err != nil {
		return nil, err
	}
	p.ChunkParams = map[string]any{}
	if v, ok := raw["chunk_params"]; ok {
		if v[0] != '{' {
			return nil, errManifest
		}
		d := json.NewDecoder(bytes.NewReader(v))
		d.UseNumber()
		if d.Decode(&p.ChunkParams) != nil {
			return nil, errManifest
		}
	}
	// Fields the listing does not report are still validated, as pydantic
	// refuses the whole manifest for one bad field.
	if v, ok := raw["embedding_endpoints"]; ok {
		var l []string
		if v[0] != '[' || json.Unmarshal(v, &l) != nil {
			return nil, errManifest
		}
	}
	for _, k := range []string{"enrichment", "limits", "embedding"} {
		if v, ok := raw[k]; ok {
			var m map[string]any
			if v[0] != '{' || json.Unmarshal(v, &m) != nil {
				return nil, errManifest
			}
		}
	}
	return &p, nil
}

// laxString is pydantic-core's string form of an int: Unicode White_Space
// trimmed, an optional sign, digits with single underscores, an optional
// fraction of zeros.
var laxString = regexp.MustCompile(`^[+-]?[0-9]+(_[0-9]+)*(\.0+)?$`)

// laxInt is a pydantic lax-mode int from one JSON value: an integer, an
// integral float, a bool, or a numeric string. Values outside the int range
// of this platform are refused (Python would accept them; such a manifest
// is reported as absent).
func laxInt(v json.RawMessage) (int, bool) {
	switch {
	case string(v) == "true":
		return 1, true
	case string(v) == "false":
		return 0, true
	case v[0] == '"':
		var s string
		if json.Unmarshal(v, &s) != nil {
			return 0, false
		}
		s = strings.TrimFunc(s, unicode.IsSpace)
		if !laxString.MatchString(s) {
			return 0, false
		}
		if i := strings.IndexByte(s, '.'); i >= 0 {
			s = s[:i]
		}
		n, err := strconv.ParseInt(strings.ReplaceAll(s, "_", ""), 10, 64)
		if err != nil || n > math.MaxInt32 || n < math.MinInt32 {
			return 0, false
		}
		return int(n), true
	case v[0] == '-' || (v[0] >= '0' && v[0] <= '9'):
		if n, err := strconv.ParseInt(string(v), 10, 64); err == nil {
			if n > math.MaxInt32 || n < math.MinInt32 {
				return 0, false
			}
			return int(n), true
		}
		f, err := strconv.ParseFloat(string(v), 64)
		if err != nil || f != math.Trunc(f) || math.Abs(f) > math.MaxInt32 {
			return 0, false
		}
		return int(f), true
	}
	return 0, false
}
