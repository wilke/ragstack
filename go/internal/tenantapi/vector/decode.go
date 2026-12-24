package vector

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/ragstack/ragstack/internal/tenantapi/filters"
)

// PointID is _point_id: uuid5(NAMESPACE_URL, f"{tenant}:{chunk_id}"), the
// name UTF-8 encoded, as the canonical lower-case string.
func PointID(chunkID, tenant string) string {
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte(tenant+":"+chunkID)).String()
}

// Chunk is a point's payload as _chunk_from_payload rebuilds it: the
// reserved fields (filters.IsPayloadReserved) in their own fields, the rest
// as Metadata (numbers as json.Number; never nil).
type Chunk struct {
	ID        string
	DocID     string
	Content   string
	StartChar int64
	EndChar   int64
	Metadata  map[string]any
}

// ScoredChunk is one search hit.
type ScoredChunk struct {
	Chunk   Chunk
	Score   float64
	PointID string // the point id as Qdrant returned it (uuid or integer text)
}

// CollectionInfo is collection_health plus the vectors config.
type CollectionInfo struct {
	// Status is Qdrant's collection status, lower-case (green, yellow, grey,
	// red). Required in the reply (Go refuses a reply without it; Python's
	// getattr default "green" is unreachable through the pydantic model).
	Status string
	// OptimizerOK is false when optimizer_status carries an error.
	OptimizerOK         bool
	SegmentsCount       int64
	PointsCount         int64
	IndexedVectorsCount int64
	// VectorSize is _existing_vector_size: the unnamed vector's size, or the
	// only named vector's; nil when unreadable or several are named.
	VectorSize *int64
	// VectorDatatype is _existing_vector_datatype: "float32" when the config
	// has no datatype (Qdrant's default), lower-case otherwise; "" when
	// unreadable (same rule as VectorSize).
	VectorDatatype string
}

// The reply decoders are strict where encoding/json is lenient: object keys
// match case-sensitively ("result", "points", "count", ...; encoding/json
// would take "Result"), a number field refuses a quoted number (json.Number
// would take "0.5"), and the reply must be exactly one JSON value (trailing
// data is refused).

// unmarshalNumber decodes exactly one JSON value into dst, numbers as
// json.Number, and refuses trailing data.
func unmarshalNumber(raw []byte, dst any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err := d.Decode(dst); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("trailing data after the JSON value")
	}
	return nil
}

// object decodes raw as a JSON object with exact (case-sensitive) keys.
func object(raw []byte) (map[string]json.RawMessage, error) {
	if !isKind(raw, '{') {
		return nil, errors.New("not a JSON object")
	}
	var m map[string]json.RawMessage
	if err := unmarshalNumber(raw, &m); err != nil {
		return nil, err
	}
	return m, nil
}

// isKind reports whether raw's first non-blank byte is c.
func isKind(raw []byte, c byte) bool {
	t := bytes.TrimLeft(raw, " \t\r\n")
	return len(t) > 0 && t[0] == c
}

func isNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// number is a JSON number literal (never a quoted one).
func number(raw json.RawMessage) (json.Number, error) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || !(t[0] == '-' || (t[0] >= '0' && t[0] <= '9')) {
		return "", errors.New("not a JSON number")
	}
	var n json.Number
	if err := unmarshalNumber(t, &n); err != nil {
		return "", err
	}
	return n, nil
}

// nonNegInt is a JSON integer literal >= 0.
func nonNegInt(raw json.RawMessage) (int64, error) {
	n, err := number(raw)
	if err != nil {
		return 0, err
	}
	i, err := strconv.ParseInt(string(n), 10, 64)
	if err != nil || i < 0 {
		return 0, errors.New("not a non-negative integer")
	}
	return i, nil
}

func decodeResult(raw []byte) (json.RawMessage, error) {
	env, err := object(raw)
	if err != nil {
		return nil, err
	}
	res, ok := env["result"]
	if !ok || isNull(res) {
		return nil, errors.New("reply has no result")
	}
	return res, nil
}

type wirePoint struct {
	ID      json.RawMessage
	Score   float64
	Payload map[string]any
	// vector (unnamed list, named map, or null) is not requested and is
	// ignored when present.
}

// decodePoint reads one point object; withScore requires a numeric score.
func decodePoint(raw json.RawMessage, withScore bool) (wirePoint, error) {
	m, err := object(raw)
	if err != nil {
		return wirePoint{}, errors.New("point is not an object")
	}
	p := wirePoint{ID: m["id"]}
	if withScore {
		sc, ok := m["score"]
		if !ok {
			return wirePoint{}, errors.New("point has no numeric score")
		}
		n, err := number(sc)
		if err != nil {
			return wirePoint{}, errors.New("point has no numeric score")
		}
		if p.Score, err = strconv.ParseFloat(string(n), 64); err != nil {
			return wirePoint{}, errors.New("point has no numeric score")
		}
	}
	if pl, ok := m["payload"]; ok && !isNull(pl) {
		if !isKind(pl, '{') {
			return wirePoint{}, errors.New("point payload is not an object")
		}
		if err := unmarshalNumber(pl, &p.Payload); err != nil {
			return wirePoint{}, err
		}
	}
	return p, nil
}

func decodePoints(raw json.RawMessage, withScore bool) ([]wirePoint, error) {
	if !isKind(raw, '[') {
		return nil, errors.New("points is not a list")
	}
	var items []json.RawMessage
	if err := unmarshalNumber(raw, &items); err != nil {
		return nil, err
	}
	out := make([]wirePoint, 0, len(items))
	for _, it := range items {
		p, err := decodePoint(it, withScore)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

func decodeSearch(raw []byte) ([]ScoredChunk, error) {
	resRaw, err := decodeResult(raw)
	if err != nil {
		return nil, err
	}
	res, err := object(resRaw)
	if err != nil {
		return nil, err
	}
	ptsRaw, ok := res["points"]
	if !ok || isNull(ptsRaw) {
		return nil, errors.New("reply has no points")
	}
	pts, err := decodePoints(ptsRaw, true)
	if err != nil {
		return nil, err
	}
	out := make([]ScoredChunk, 0, len(pts))
	for _, p := range pts {
		id, err := pointIDText(p.ID)
		if err != nil {
			return nil, err
		}
		ch, err := chunkFromPayload(p.Payload, id)
		if err != nil {
			return nil, err
		}
		out = append(out, ScoredChunk{Chunk: ch, Score: p.Score, PointID: id})
	}
	return out, nil
}

func decodeRetrieve(raw []byte) ([]Chunk, error) {
	resRaw, err := decodeResult(raw)
	if err != nil {
		return nil, err
	}
	pts, err := decodePoints(resRaw, false)
	if err != nil {
		return nil, err
	}
	out := make([]Chunk, 0, len(pts))
	for _, p := range pts {
		id, err := pointIDText(p.ID)
		if err != nil {
			return nil, err
		}
		ch, err := chunkFromPayload(p.Payload, id)
		if err != nil {
			return nil, err
		}
		out = append(out, ch)
	}
	return out, nil
}

// decodeCount reads result.count: a JSON integer >= 0 (not quoted).
func decodeCount(raw []byte) (int64, error) {
	resRaw, err := decodeResult(raw)
	if err != nil {
		return 0, err
	}
	res, err := object(resRaw)
	if err != nil {
		return 0, err
	}
	c, ok := res["count"]
	if !ok {
		return 0, errors.New("reply has no count")
	}
	return nonNegInt(c)
}

// decodeInfo is collection_health over the CollectionInfo model. The fields
// it reports are required, not defaulted: status (a string),
// optimizer_status (present), segments_count (an integer >= 0), and the
// keys points_count and indexed_vectors_count, which Qdrant's model makes
// nullable (null is 0, as Python's `or 0`). The vectors config stays
// optional (VectorSize nil when unreadable).
func decodeInfo(raw []byte) (CollectionInfo, error) {
	resRaw, err := decodeResult(raw)
	if err != nil {
		return CollectionInfo{}, err
	}
	res, err := object(resRaw)
	if err != nil {
		return CollectionInfo{}, err
	}
	var info CollectionInfo
	st, ok := res["status"]
	if !ok {
		return CollectionInfo{}, errors.New("reply has no status")
	}
	var status string
	if !isKind(st, '"') || unmarshalNumber(st, &status) != nil {
		return CollectionInfo{}, errors.New("status is not a string")
	}
	info.Status = strings.ToLower(status)
	opt, ok := res["optimizer_status"]
	if !ok || isNull(opt) {
		return CollectionInfo{}, errors.New("reply has no optimizer_status")
	}
	info.OptimizerOK = true
	if isKind(opt, '{') {
		var m map[string]any
		if err := unmarshalNumber(opt, &m); err != nil {
			return CollectionInfo{}, err
		}
		info.OptimizerOK = !pyTruthy(m["error"])
	}
	seg, ok := res["segments_count"]
	if !ok {
		return CollectionInfo{}, errors.New("reply has no segments_count")
	}
	if info.SegmentsCount, err = nonNegInt(seg); err != nil {
		return CollectionInfo{}, fmt.Errorf("segments_count: %w", err)
	}
	for _, f := range []struct {
		key string
		dst *int64
	}{{"points_count", &info.PointsCount}, {"indexed_vectors_count", &info.IndexedVectorsCount}} {
		v, ok := res[f.key]
		if !ok {
			return CollectionInfo{}, errors.New("reply has no " + f.key)
		}
		if isNull(v) {
			continue
		}
		if *f.dst, err = nonNegInt(v); err != nil {
			return CollectionInfo{}, fmt.Errorf("%s: %w", f.key, err)
		}
	}
	info.VectorSize, info.VectorDatatype = vectorsConfig(configVectors(res["config"]))
	return info, nil
}

// configVectors is config.params.vectors, case-sensitively; nil when absent.
func configVectors(cfg json.RawMessage) json.RawMessage {
	c, err := object(cfg)
	if err != nil {
		return nil
	}
	p, err := object(c["params"])
	if err != nil {
		return nil
	}
	return p["vectors"]
}

// vectorsConfig is _existing_vector_size and _existing_vector_datatype: an
// unnamed {size, datatype}, or a named map read only when it has exactly one
// entry. Keys are case-sensitive and size must be a JSON integer.
func vectorsConfig(raw json.RawMessage) (*int64, string) {
	probe, err := object(raw)
	if err != nil {
		return nil, ""
	}
	vp := probe
	if _, unnamed := probe["size"]; !unnamed {
		if len(probe) != 1 {
			return nil, ""
		}
		for _, v := range probe {
			if vp, err = object(v); err != nil {
				return nil, ""
			}
		}
	}
	sz, ok := vp["size"]
	if !ok {
		return nil, ""
	}
	n, err := nonNegInt(sz)
	if err != nil {
		return nil, ""
	}
	dt := "float32"
	if d, ok := vp["datatype"]; ok && !isNull(d) {
		var s string
		if !isKind(d, '"') || unmarshalNumber(d, &s) != nil {
			return nil, ""
		}
		dt = strings.ToLower(s)
	}
	return &n, dt
}

func pointIDText(raw json.RawMessage) (string, error) {
	var v any
	if err := unmarshalNumber(raw, &v); err != nil {
		return "", errors.New("point has no id")
	}
	switch t := v.(type) {
	case string:
		return t, nil
	case json.Number:
		return t.String(), nil
	}
	return "", errors.New("point id is neither a uuid nor an integer")
}

// chunkFromPayload is _chunk_from_payload. A missing payload is {}; the id
// falls back to the point id; str() and int(x or 0) are Python's.
func chunkFromPayload(payload map[string]any, fallbackID string) (Chunk, error) {
	meta := make(map[string]any, len(payload))
	for k, v := range payload {
		if !filters.IsPayloadReserved(k) {
			meta[k] = v
		}
	}
	ch := Chunk{ID: fallbackID, Metadata: meta}
	if v, ok := payload["chunk_id"]; ok {
		ch.ID = pyStr(v)
	}
	if v, ok := payload["doc_id"]; ok {
		ch.DocID = pyStr(v)
	}
	if v, ok := payload["content"]; ok {
		ch.Content = pyStr(v)
	}
	var err error
	if ch.StartChar, err = pyIntOrZero(payload["start_char"]); err != nil {
		return Chunk{}, fmt.Errorf("payload start_char: %w", err)
	}
	if ch.EndChar, err = pyIntOrZero(payload["end_char"]); err != nil {
		return Chunk{}, fmt.Errorf("payload end_char: %w", err)
	}
	return ch, nil
}

// pyStr is Python's str() of a decoded JSON value, for the scalar cases a
// payload carries (containers fall back to compact JSON, where Python would
// print a repr).
func pyStr(v any) string {
	switch t := v.(type) {
	case nil:
		return "None"
	case string:
		return t
	case bool:
		if t {
			return "True"
		}
		return "False"
	case json.Number:
		s := t.String()
		if !strings.ContainsAny(s, ".eE") {
			return s
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return s
		}
		return pyFloatRepr(f)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// pyFloatRepr is Python's repr(float).
func pyFloatRepr(f float64) string {
	switch {
	case math.IsNaN(f):
		return "nan"
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	}
	s := strconv.FormatFloat(f, 'e', -1, 64)
	mant, expText, _ := strings.Cut(s, "e")
	exp, _ := strconv.Atoi(expText)
	if exp < -4 || exp >= 16 {
		sign := "+"
		if exp < 0 {
			sign, exp = "-", -exp
		}
		return fmt.Sprintf("%se%s%02d", mant, sign, exp)
	}
	r := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.ContainsAny(r, ".") {
		r += ".0"
	}
	return r
}

// errNotInt is int()'s ValueError / TypeError.
var errNotInt = errors.New("not convertible to an integer")

// pyIntOrZero is int(v or 0): falsy → 0, bool → 0/1, int → itself, float →
// truncated, a str of an integer (surrounding blanks allowed) → that
// integer; anything else is int()'s error.
func pyIntOrZero(v any) (int64, error) {
	switch t := v.(type) {
	case nil:
		return 0, nil
	case bool:
		if t {
			return 1, nil
		}
		return 0, nil
	case string:
		if t == "" {
			return 0, nil
		}
		// Python's int() also takes digit underscores ("1_000"); no writer
		// stores those, and they are refused here.
		i, err := strconv.ParseInt(strings.TrimSpace(t), 10, 64)
		if err != nil {
			return 0, errNotInt
		}
		return i, nil
	case json.Number:
		s := t.String()
		if !strings.ContainsAny(s, ".eE") {
			i, err := strconv.ParseInt(s, 10, 64)
			if err != nil {
				return 0, errNotInt
			}
			return i, nil
		}
		f, ok := new(big.Float).SetString(s)
		if !ok || f.IsInf() {
			return 0, errNotInt
		}
		i, _ := f.Int(nil)
		if !i.IsInt64() {
			return 0, errNotInt
		}
		return i.Int64(), nil
	}
	return 0, errNotInt
}

func pyTruthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case string:
		return t != ""
	case json.Number:
		f, err := strconv.ParseFloat(t.String(), 64)
		return err != nil || f != 0
	case []any:
		return len(t) > 0
	case map[string]any:
		return len(t) > 0
	}
	return true
}
