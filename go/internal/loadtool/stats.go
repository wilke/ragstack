package loadtool

import (
	"math"
	"sort"
	"time"
)

// PercentileMethod documents how Percentile picks a sample.
const PercentileMethod = "nearest-rank on the sorted latencies of successful requests: the ceil(p/100*n)-th smallest sample; no interpolation"

// Percentile returns the nearest-rank percentile (0 < p <= 100) of sorted
// ascending samples. It returns 0 for an empty slice.
func Percentile(sorted []time.Duration, p float64) time.Duration {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	rank := int(math.Ceil(p / 100 * float64(n)))
	if rank < 1 {
		rank = 1
	}
	if rank > n {
		rank = n
	}
	return sorted[rank-1]
}

// Sample is the outcome of one request.
type Sample struct {
	Latency  time.Duration
	Class    string // "ok" or an error class
	Degraded bool
	Stages   map[string]float64 // Server-Timing durations, ms
}

// LatencyStats are in milliseconds.
type LatencyStats struct {
	P50  float64 `json:"p50_ms"`
	P95  float64 `json:"p95_ms"`
	P99  float64 `json:"p99_ms"`
	Max  float64 `json:"max_ms"`
	Mean float64 `json:"mean_ms"`
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

// Summarize computes latency statistics over the successful samples.
func Summarize(samples []Sample) (LatencyStats, int) {
	var lat []time.Duration
	var sum time.Duration
	for _, s := range samples {
		if s.Class == ClassOK {
			lat = append(lat, s.Latency)
			sum += s.Latency
		}
	}
	if len(lat) == 0 {
		return LatencyStats{}, 0
	}
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	return LatencyStats{
		P50: ms(Percentile(lat, 50)), P95: ms(Percentile(lat, 95)),
		P99: ms(Percentile(lat, 99)), Max: ms(lat[len(lat)-1]),
		Mean: ms(sum) / float64(len(lat)),
	}, len(lat)
}

// StageMeans averages Server-Timing stage durations over samples that carry them.
func StageMeans(samples []Sample) map[string]float64 {
	sum := map[string]float64{}
	cnt := map[string]int{}
	for _, s := range samples {
		for k, v := range s.Stages {
			sum[k] += v
			cnt[k]++
		}
	}
	if len(sum) == 0 {
		return nil
	}
	out := map[string]float64{}
	for k, v := range sum {
		out[k] = v / float64(cnt[k])
	}
	return out
}
