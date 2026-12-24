package vector

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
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
	// red); "green" when absent, as collection_health defaults.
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

type envelope struct {
	Result json.RawMessage `json:"result"`
}

func decodeResult(raw []byte, dst any) error {
	var env envelope
	if err := unmarshalNumber(raw, &env); err != nil {
		return err
	}
	if len(env.Result) == 0 || bytes.Equal(env.Result, []byte("null")) {
		return errors.New("reply has no result")
	}
	return unmarshalNumber(env.Result, dst)
}

func unmarshalNumber(raw []byte, dst any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err := d.Decode(dst); err != nil {
		return err
	}
	return nil
}

type wirePoint struct {
	ID      json.RawMessage `json:"id"`
	Score   json.Number     `json:"score"`
	Payload map[string]any  `json:"payload"`
	// vector (unnamed list, named map, or null) is not requested and is
	// ignored when present.
}

func decodeSearch(raw []byte) ([]ScoredChunk, error) {
	var res struct {
		Points *[]wirePoint `json:"points"`
	}
	if err := decodeResult(raw, &res); err != nil {
		return nil, err
	}
	if res.Points == nil {
		return nil, errors.New("reply has no points")
	}
	out := make([]ScoredChunk, 0, len(*res.Points))
	for _, p := range *res.Points {
		id, err := pointIDText(p.ID)
		if err != nil {
			return nil, err
		}
		score, err := strconv.ParseFloat(string(p.Score), 64)
		if err != nil {
			return nil, errors.New("point has no numeric score")
		}
		ch, err := chunkFromPayload(p.Payload, id)
		if err != nil {
			return nil, err
		}
		out = append(out, ScoredChunk{Chunk: ch, Score: score, PointID: id})
	}
	return out, nil
}

func decodeRetrieve(raw []byte) ([]Chunk, error) {
	var res []wirePoint
	if err := decodeResult(raw, &res); err != nil {
		return nil, err
	}
	out := make([]Chunk, 0, len(res))
	for _, p := range res {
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

func decodeCount(raw []byte) (int64, error) {
	var res struct {
		Count *json.Number `json:"count"`
	}
	if err := decodeResult(raw, &res); err != nil {
		return 0, err
	}
	if res.Count == nil {
		return 0, errors.New("reply has no count")
	}
	return strconv.ParseInt(string(*res.Count), 10, 64)
}

func decodeInfo(raw []byte) (CollectionInfo, error) {
	var res struct {
		Status          any         `json:"status"`
		OptimizerStatus any         `json:"optimizer_status"`
		Segments        json.Number `json:"segments_count"`
		Points          json.Number `json:"points_count"`
		Indexed         json.Number `json:"indexed_vectors_count"`
		Config          struct {
			Params struct {
				Vectors json.RawMessage `json:"vectors"`
			} `json:"params"`
		} `json:"config"`
	}
	if err := decodeResult(raw, &res); err != nil {
		return CollectionInfo{}, err
	}
	info := CollectionInfo{Status: "green", OptimizerOK: true}
	if s, ok := res.Status.(string); ok {
		info.Status = strings.ToLower(s)
	}
	if m, ok := res.OptimizerStatus.(map[string]any); ok {
		info.OptimizerOK = !pyTruthy(m["error"])
	}
	info.SegmentsCount = numOrZero(res.Segments)
	info.PointsCount = numOrZero(res.Points)
	info.IndexedVectorsCount = numOrZero(res.Indexed)
	info.VectorSize, info.VectorDatatype = vectorsConfig(res.Config.Params.Vectors)
	return info, nil
}

func numOrZero(n json.Number) int64 {
	i, err := strconv.ParseInt(string(n), 10, 64)
	if err != nil {
		return 0
	}
	return i
}

type vectorParams struct {
	Size     *json.Number `json:"size"`
	Datatype *string      `json:"datatype"`
}

// vectorsConfig is _existing_vector_size and _existing_vector_datatype: an
// unnamed {size, datatype}, or a named map read only when it has exactly one
// entry.
func vectorsConfig(raw json.RawMessage) (*int64, string) {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, ""
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		return nil, ""
	}
	var vp vectorParams
	if _, unnamed := probe["size"]; unnamed {
		if json.Unmarshal(raw, &vp) != nil {
			return nil, ""
		}
	} else {
		if len(probe) != 1 {
			return nil, ""
		}
		for _, v := range probe {
			if json.Unmarshal(v, &vp) != nil {
				return nil, ""
			}
		}
	}
	if vp.Size == nil {
		return nil, ""
	}
	n, err := strconv.ParseInt(string(*vp.Size), 10, 64)
	if err != nil {
		return nil, ""
	}
	dt := "float32"
	if vp.Datatype != nil {
		dt = strings.ToLower(*vp.Datatype)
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
