package loadtool

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"
)

// Report is the JSON output. It never contains the key, only its fingerprint.
type Report struct {
	Tool             string        `json:"tool"`
	StartedAt        string        `json:"started_at"`
	URL              string        `json:"url"`
	Op               string        `json:"op"`
	Collection       string        `json:"collection,omitempty"`
	Rerank           string        `json:"rerank,omitempty"`
	Mode             Mode          `json:"mode"`
	QueryCount       int           `json:"query_count"`
	WarmupRequests   int           `json:"warmup_requests"`
	TimeoutSeconds   float64       `json:"timeout_seconds"`
	DurationSeconds  float64       `json:"duration_seconds_per_level"`
	RequestsPerLevel int           `json:"requests_per_level,omitempty"`
	KeyFingerprint   string        `json:"key_fingerprint,omitempty"`
	PercentileMethod string        `json:"percentile_method"`
	StageTimingsNote string        `json:"stage_timings_note"`
	Levels           []LevelResult `json:"levels"`
}

// WriteTable prints the short human table.
func WriteTable(w io.Writer, r *Report) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	lvl := "conc"
	if r.Mode == ModeOpen {
		lvl = "rate/s"
	}
	fmt.Fprintf(tw, "%s\treqs\tok\terr\tp50ms\tp95ms\tp99ms\tmaxms\tok/s\terrors\n", lvl)
	for _, l := range r.Levels {
		var classes []string
		for k, v := range l.ErrorsByClass {
			classes = append(classes, fmt.Sprintf("%s=%d", k, v))
		}
		sort.Strings(classes)
		fmt.Fprintf(tw, "%g\t%d\t%d\t%d\t%.1f\t%.1f\t%.1f\t%.1f\t%.2f\t%s\n", l.Level, l.Requests,
			l.OK, l.Errors, l.Latency.P50, l.Latency.P95, l.Latency.P99, l.Latency.Max,
			l.Throughput, strings.Join(classes, ","))
	}
	tw.Flush()
	fmt.Fprintf(w, "percentiles: %s\n", r.PercentileMethod)
}
