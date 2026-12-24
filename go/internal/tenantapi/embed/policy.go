package embed

import (
	"fmt"
	"math"
	"strings"
	"unicode"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/registry"
)

// Role is the role an embed call is made in (embed_input.ROLES).
type Role string

const (
	RoleQuery   Role = "query"
	RolePassage Role = "passage"
)

// Normalisation ops, in the order they are applied (embed_input.NORMALIZE_OPS).
const (
	OpStripWhitespace = "strip_whitespace"
	OpUppercase       = "uppercase"
)

// Overflow modes (embed_input.OVERFLOW_MODES).
const (
	OverflowWarn   = "warn"
	OverflowRefuse = "refuse"
)

// InputTooLongReason is embed_input.INPUT_TOO_LONG_REASON.
const InputTooLongReason = "embedding_input_too_long"

// Embedding APIs.
const (
	APISidecar = "sidecar"
	APIOpenAI  = "openai"
)

// Policy is everything one collection's query embedding depends on: the
// backend (api, model, endpoint URLs, in Python's order) and
// embed_input.EmbedInputPolicy (extra body, normalisation, length guard,
// role prefixes, query extra body, output dimension), plus VectorDim, the
// size of the vectors the collection stores. Resolve it once per registry
// entry (ResolvePolicy); it is read-only afterwards.
type Policy struct {
	API       string
	Model     string
	Endpoints []string
	// VectorDim: the stored vector size (CollectionSpec.vector_dim, or
	// EMBEDDING_MODEL_DIM for the settings-derived default collection).
	// Every returned vector must have exactly this many components after
	// the output-dimension cut; 0 or less = unknown, not checked.
	VectorDim int

	ExtraBody      map[string]any // effective; never nil ({} for the sidecar)
	Normalize      []string       // canonical order
	MaxChars       int            // 0 = guard off
	Overflow       string         // warn | refuse
	QueryPrefix    string
	PassagePrefix  string
	QueryExtraBody map[string]any // nil = none
	OutputDim      int            // 0 = off
}

// ResolvePolicy is embed_input.resolve_policy plus the backend choice of
// api/deps.py: entry nil is the settings-derived default collection
// (_build_embedder, deps.py:331-335; urls = embedding_urls(), 311-315), a
// non-nil entry one registry collection (_embedder_for_spec, deps.py:385-389).
//
// Precedence (embed_input.py:469-512):
//   - extra body, normalisation, length guard, overflow: a spec value that is
//     set (non-nil) REPLACES the tenant's (no deep merge); an unset one
//     inherits the tenant setting only when the spec embeds with the tenant's
//     api AND model (an empty spec value meaning the tenant's,
//     inherits_tenant_policy, 454-462), else it is the default
//     ({} / [] / 0 / warn);
//   - role fields (prefixes, query extra body, output dim) are collection
//     IDENTITY: the tenant's EMBEDDING_QUERY_PREFIX / _PASSAGE_PREFIX /
//     _QUERY_EXTRA_BODY apply only to the default collection; a spec uses its
//     own and nil means none (495-498, tenant_role_fields 532-541);
//   - an effective api of "sidecar" sends no extra body and no query extra
//     body (500-502);
//   - a query call's body is the extra body with the query extra body merged
//     over it (body_for, 394-399).
//
// Refusals: what Python refuses when it builds the spec — a sidecar spec
// that sets an extra body (collection_store.py:240-251), an output dim
// above the model dim or next to an extra body `dimensions` (253-269). New
// adds make_embedder's (api "openai" without a model, an unknown api;
// embedders.py:355-370), which Python raises when it builds the embedder. Python has no query-time refusal of a
// role prefix: a collection's prefix is always its own, never the tenant's,
// so there is nothing the tenant could fail to supply.
func ResolvePolicy(st *settings.Settings, e *registry.Entry) (Policy, error) {
	p, err := resolvePolicy(st, e)
	if err != nil {
		return Policy{}, err
	}
	if e != nil {
		if err := gateRegistryEndpoints(st, e.ID, p.Endpoints); err != nil {
			return Policy{}, err
		}
	}
	return p, nil
}

// ListingPolicy is the policy a collection LISTING reports: ResolvePolicy
// without the endpoint gate, and without the endpoints. A registry entry
// whose embedding endpoint this tenant does not permit cannot be read
// (ResolvePolicy refuses it, every read of it answers 503), but it exists
// and its owner must still see it listed, as the Python API lists it: the
// listing reports the entry's input policy and reaches no embedder. The
// result carries no endpoint, so no client can be built from it.
func ListingPolicy(st *settings.Settings, e *registry.Entry) (Policy, error) {
	p, err := resolvePolicy(st, e)
	if err != nil {
		return Policy{}, err
	}
	p.Endpoints = nil
	return p, nil
}

// resolvePolicy is ResolvePolicy before the endpoint gate.
func resolvePolicy(st *settings.Settings, e *registry.Entry) (Policy, error) {
	p := Policy{}
	inherit := true
	if e == nil {
		p.API = st.EmbeddingAPI
		p.Model = st.EmbeddingModel
		p.Endpoints = append([]string(nil), st.EmbeddingEndpoints...)
		if len(p.Endpoints) == 0 {
			p.Endpoints = []string{st.EmbeddingSidecarURL}
		}
		p.VectorDim = st.EmbeddingModelDim
	} else {
		p.API = e.EmbeddingAPI
		p.Model = e.EmbeddingModel
		p.Endpoints = append([]string(nil), e.EmbeddingEndpoints...)
		if len(p.Endpoints) == 0 {
			u := e.EmbeddingSidecarURL
			if u == "" {
				u = st.EmbeddingSidecarURL
			}
			p.Endpoints = []string{u}
		}
		p.VectorDim = e.VectorDim()
		api, model := e.EmbeddingAPI, e.EmbeddingModel
		if api == "" {
			api = st.EmbeddingAPI
		}
		if model == "" {
			model = st.EmbeddingModel
		}
		inherit = api == st.EmbeddingAPI && model == st.EmbeddingModel
	}

	// The three inheritable knobs.
	var extra map[string]any
	switch {
	case e != nil && e.EmbeddingExtraBody != nil:
		extra = e.EmbeddingExtraBody
	case inherit:
		extra = st.EmbeddingExtraBody
	}
	p.ExtraBody = copyMap(extra)
	switch {
	case e != nil && e.EmbeddingInputNormalize != nil:
		p.Normalize = canonicalOps(e.EmbeddingInputNormalize)
	case inherit:
		p.Normalize = canonicalOps(st.EmbeddingInputNormalize)
	}
	switch {
	case e != nil && e.EmbeddingMaxInputChars != nil:
		p.MaxChars = *e.EmbeddingMaxInputChars
	case inherit:
		p.MaxChars = st.EmbeddingMaxInputChars
	}
	p.Overflow = OverflowWarn
	switch {
	case e != nil && e.EmbeddingInputOverflow != nil:
		if *e.EmbeddingInputOverflow != "" {
			p.Overflow = *e.EmbeddingInputOverflow
		}
	case inherit:
		if st.EmbeddingInputOverflow != "" {
			p.Overflow = st.EmbeddingInputOverflow
		}
	}

	// The role fields: never inherited by a spec.
	var queryExtra map[string]any
	if e == nil {
		p.QueryPrefix = st.EmbeddingQueryPrefix
		p.PassagePrefix = st.EmbeddingPassagePrefix
		queryExtra = st.EmbeddingQueryExtraBody
	} else {
		if e.EmbeddingQueryPrefix != nil {
			p.QueryPrefix = *e.EmbeddingQueryPrefix
		}
		if e.EmbeddingPassagePrefix != nil {
			p.PassagePrefix = *e.EmbeddingPassagePrefix
		}
		queryExtra = e.EmbeddingQueryExtraBody
		if e.EmbeddingOutputDim != nil {
			p.OutputDim = *e.EmbeddingOutputDim
		}
	}
	effectiveAPI := p.API
	if effectiveAPI == "" {
		effectiveAPI = st.EmbeddingAPI
	}
	if effectiveAPI == APISidecar {
		p.ExtraBody = map[string]any{}
		queryExtra = nil
	}
	if len(queryExtra) > 0 {
		p.QueryExtraBody = copyMap(queryExtra)
	}

	if err := specRefusals(e); err != nil {
		return Policy{}, err
	}
	return p, nil
}

// gateRegistryEndpoints holds every endpoint a collection's registry entry
// supplies to MODEL_URL_ALLOWLIST (settings.ModelURLAllowed: the one gate,
// strict port rule by default) before any client is built or the key is
// sent. An endpoint that is one of the tenant's own (EMBEDDING_ENDPOINTS,
// EMBEDDING_SIDECAR_URL) is trusted as a setting, as is the
// EMBEDDING_SIDECAR_URL fallback of an entry that names none. Python holds
// a collection's embedding endpoints to no allowlist at all; Go refuses an
// endpoint a registry row could otherwise point anywhere (with the key).
// The refusal names neither the URL nor the allowlist; Error.Endpoint has
// the URL without userinfo or query, for the server's log.
func gateRegistryEndpoints(st *settings.Settings, id string, endpoints []string) error {
	own := map[string]bool{strings.TrimRight(st.EmbeddingSidecarURL, "/"): true}
	for _, u := range st.EmbeddingEndpoints {
		own[strings.TrimRight(u, "/")] = true
	}
	for _, u := range endpoints {
		if own[strings.TrimRight(u, "/")] {
			continue
		}
		if !st.ModelURLAllowed(u) {
			return &Error{Kind: KindConfig, Endpoint: redactURL(u), msg: fmt.Sprintf(
				"collection %s: its embedding endpoint is not permitted by model_url_allowlist", pyRepr(id))}
		}
	}
	return nil
}

// specRefusals are CollectionSpec's model validators.
func specRefusals(e *registry.Entry) error {
	if e != nil {
		if e.EmbeddingAPI == APISidecar && (len(e.EmbeddingExtraBody) > 0 || len(e.EmbeddingQueryExtraBody) > 0) {
			field := "embedding_query_extra_body"
			if len(e.EmbeddingExtraBody) > 0 {
				field = "embedding_extra_body"
			}
			return configErr(fmt.Sprintf("collection %s: embedding_api 'sidecar' cannot send %s (the sidecar's /embed has no extra fields)", pyRepr(e.ID), field))
		}
		if e.EmbeddingOutputDim != nil {
			n := *e.EmbeddingOutputDim
			if n < 1 {
				return configErr(fmt.Sprintf("embedding_output_dim must be at least 1; got %d", n))
			}
			if n > e.EmbeddingModelDim {
				return configErr(fmt.Sprintf("collection %s: embedding_output_dim %d is larger than embedding_model_dim %d", pyRepr(e.ID), n, e.EmbeddingModelDim))
			}
			for _, f := range []struct {
				name string
				body map[string]any
			}{{"embedding_extra_body", e.EmbeddingExtraBody}, {"embedding_query_extra_body", e.EmbeddingQueryExtraBody}} {
				if _, ok := f.body["dimensions"]; ok {
					return configErr(fmt.Sprintf("collection %s: embedding_output_dim and %s.dimensions are exclusive (the API slices; the backend must return full-size vectors)", pyRepr(e.ID), f.name))
				}
			}
		}
	}
	return nil
}

// Format prints the policy with its endpoints redacted (no userinfo, query
// or fragment), for every verb (%v, %+v, %#v, %s).
func (p Policy) Format(f fmt.State, _ rune) {
	eps := make([]string, len(p.Endpoints))
	for i, u := range p.Endpoints {
		eps[i] = redactURL(u)
	}
	fmt.Fprintf(f, "embed.Policy{api:%q model:%q endpoints:%q vector_dim:%d output_dim:%d}", p.API, p.Model, eps, p.VectorDim, p.OutputDim)
}

// String is Format's %v.
func (p Policy) String() string { return fmt.Sprint(p) }

// reservedBodyKeys are the keys an extra body may not set because the
// client sets them itself (embed_input.RESERVED_BODY_KEYS). Python refuses
// them when the setting or spec is validated; a hand-built Policy is
// refused when the request is built, never sent as a duplicate JSON key.
var reservedBodyKeys = []string{"model", "input"}

// checkBody refuses the reserved keys in the fields a call sends, and an
// "encoding_format" other than "float" (the client decodes float lists
// only; "base64" would turn every answer into a decode error).
func checkBody(fields []orderedField) error {
	for _, f := range fields {
		for _, k := range reservedBodyKeys {
			if f.key == k {
				return configErr(fmt.Sprintf("embedding extra body may not set %s: the embedding client sets `model` and `input` itself", pyRepr(k)))
			}
		}
		if f.key == "encoding_format" {
			if v, ok := f.val.(string); !ok || v != "float" {
				return configErr("embedding extra body may set encoding_format only to \"float\" (the client decodes float lists)")
			}
		}
	}
	return nil
}

// backendRefusals are make_embedder's (embedders.py:355-370): checked when
// the embedder is built, as in Python.
func (p *Policy) backendRefusals() error {
	switch p.API {
	case APISidecar:
	case APIOpenAI:
		if p.Model == "" {
			return configErr("embedding api 'openai' requires --embedding-model (e.g. Salesforce/SFR-Embedding-Mistral for vLLM)")
		}
	default:
		return configErr(fmt.Sprintf("unknown embedding api: %s (use 'sidecar' or 'openai')", pyRepr(p.API)))
	}
	return nil
}

func copyMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func canonicalOps(ops []string) []string {
	seen := map[string]bool{}
	for _, op := range ops {
		seen[strings.TrimSpace(op)] = true
	}
	out := []string{}
	for _, op := range []string{OpStripWhitespace, OpUppercase} {
		if seen[op] {
			out = append(out, op)
		}
	}
	return out
}

// Prefix is EmbedInputPolicy.prefix.
func (p *Policy) Prefix(role Role) string {
	if role == RoleQuery {
		return p.QueryPrefix
	}
	return p.PassagePrefix
}

// Prepared is EmbedInputPolicy.prepared for one text: normalised, then
// prefixed (the prefix itself is never normalised).
func (p *Policy) Prepared(text string, role Role) string {
	return p.Prefix(role) + NormalizeText(text, p.Normalize)
}

// BodyFor is EmbedInputPolicy.body_for followed by what the client does
// with it (embedders.OpenAIEmbedder.embed, 102-107): the extra fields a
// call in `role` sends, in Python's key order — the extra body's keys, then
// the query extra body's keys that the extra body does not have; a key in
// both takes the query extra body's value at the extra body's position.
func (p *Policy) BodyFor(role Role) []orderedField {
	fields := mapFields(p.ExtraBody)
	if role != RoleQuery || len(p.QueryExtraBody) == 0 {
		return fields
	}
	pos := make(map[string]int, len(fields))
	for i, f := range fields {
		pos[f.key] = i
	}
	for _, f := range mapFields(p.QueryExtraBody) {
		if i, ok := pos[f.key]; ok {
			fields[i].val = f.val
		} else {
			fields = append(fields, f)
		}
	}
	return fields
}

func mapFields(m map[string]any) []orderedField {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sortStrings(keys)
	out := make([]orderedField, len(keys))
	for i, k := range keys {
		out[i] = orderedField{k, m[k]}
	}
	return out
}

// Measure is EmbedInputPolicy.measure: non-whitespace characters of the
// normalised text plus those of the role's prefix.
func (p *Policy) Measure(text string, role Role) int {
	return CountChars(p.Prefix(role)) + CountChars(NormalizeText(text, p.Normalize))
}

// OverLimit is EmbedInputPolicy.over_limit: the measured length and true
// when the guard is on and the text exceeds it.
func (p *Policy) OverLimit(text string, role Role) (int, bool) {
	if p.MaxChars <= 0 {
		return 0, false
	}
	n := p.Measure(text, role)
	return n, n > p.MaxChars
}

// Finish is EmbedInputPolicy.finish followed by the dimension check: the
// vector cut to OutputDim and re-normalised when that is set, and then
// exactly VectorDim components long when VectorDim is known. Never pads,
// never truncates beyond the output-dimension rule.
func (p *Policy) Finish(v []float64) ([]float64, error) {
	if p.OutputDim > 0 {
		out, err := SliceAndNormalize(v, p.OutputDim)
		if err != nil {
			return nil, err
		}
		v = out
	}
	if p.VectorDim > 0 && len(v) != p.VectorDim {
		return nil, &DimensionError{Got: len(v), Want: p.VectorDim}
	}
	return v, nil
}

// SliceAndNormalize is embed_input.slice_and_normalize: the first n
// components scaled to unit length, in Python's arithmetic order (a
// sequential float64 sum of squares from 0, math.sqrt, one division per
// component; the sum is Python 3.12's compensated one), so the result is
// bit-identical. A vector shorter than n is a
// *DimensionError (OutputDim set); an all-zero head stays zero.
func SliceAndNormalize(v []float64, n int) ([]float64, error) {
	if len(v) < n {
		return nil, &DimensionError{Got: len(v), Want: n, OutputDim: true}
	}
	head := make([]float64, n)
	copy(head, v[:n])
	norm := math.Sqrt(pySumSquares(head))
	if norm == 0 {
		return head, nil
	}
	for i := range head {
		head[i] /= norm
	}
	return head, nil
}

// pySumSquares is Python 3.12's sum(x * x for x in head): builtin sum over
// floats uses Neumaier's compensated summation (bltinmodule.c,
// builtin_sum_impl, since CPython 3.12), adding the compensation once at
// the end when it is non-zero and finite. A plain loop differs in the last
// bit for long vectors, which changes the normalised components.
func pySumSquares(head []float64) float64 {
	if len(head) == 0 {
		return 0
	}
	// sum() starts from int 0; 0 + x0 is exactly x0 for a non-negative x0.
	f := head[0] * head[0]
	c := 0.0
	for _, v := range head[1:] {
		x := v * v
		t := f + x
		if math.Abs(f) >= math.Abs(x) {
			c += (f - t) + x
		} else {
			c += (x - t) + f
		}
		f = t
	}
	if c != 0 && !math.IsInf(c, 0) && !math.IsNaN(c) {
		f += c
	}
	return f
}

// NormalizeText is embed_input.normalize_text: strip_whitespace removes
// EVERY whitespace character (Python's str.isspace), then uppercase applies
// Python's full case mapping (str.upper: "ß" -> "SS").
func NormalizeText(text string, ops []string) string {
	var strip, upper bool
	for _, op := range ops {
		switch op {
		case OpStripWhitespace:
			strip = true
		case OpUppercase:
			upper = true
		}
	}
	if strip {
		text = strings.Map(func(r rune) rune {
			if pyIsSpace(r) {
				return -1
			}
			return r
		}, text)
	}
	if upper {
		var b strings.Builder
		b.Grow(len(text))
		for _, r := range text {
			if s, ok := pyUpperSpecial[r]; ok {
				b.WriteString(s)
			} else {
				b.WriteRune(unicode.ToUpper(r))
			}
		}
		text = b.String()
	}
	return text
}

// CountChars is embed_input.count_chars: the non-whitespace characters.
func CountChars(s string) int {
	n := 0
	for _, r := range s {
		if !pyIsSpace(r) {
			n++
		}
	}
	return n
}

// pyIsSpace is Python's str.isspace for one code point: Go's unicode.IsSpace
// plus U+001C..U+001F (bidi class B/S), which Python counts and Go does not.
func pyIsSpace(r rune) bool {
	return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f)
}
