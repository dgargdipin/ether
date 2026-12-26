package app

import (
	"math"
	"runtime/metrics"
	"sync"
	"time"
)

// runtimeFacts adds the Go runtime's view of the process to slow and
// unavailable request lines, so a field log shows what a request with no
// database time was waiting for (#1566: /identity took 4.8 s with no queries):
//
//   - GC: pauses since the previous sample, their longest, and GC's CPU share.
//   - CPU: how busy the process kept the CPUs Go may use.
//   - Scheduling: p99 of the time runnable goroutines waited to run.
//   - Memory: total runtime memory against the memory limit.
//
// High scheduling latency while the process's CPU is mostly idle and GC is
// quiet points outside Ether: other work on the host, or paging.
//
// One metrics.Read serves every line logged within runtimeSampleEvery.
type runtimeFacts struct {
	mu      sync.Mutex
	at      time.Time
	samples []metrics.Sample
	attrs   []any
}

const runtimeSampleEvery = time.Second

var runtimeFactNames = []string{
	"/sched/goroutines:goroutines",
	"/sched/goroutines/runnable:goroutines",
	"/sched/latencies:seconds",
	"/sched/pauses/total/gc:seconds",
	"/cpu/classes/total:cpu-seconds",
	"/cpu/classes/idle:cpu-seconds",
	"/cpu/classes/gc/total:cpu-seconds",
	"/memory/classes/total:bytes",
	"/gc/gomemlimit:bytes",
}

func (f *runtimeFacts) read(now time.Time) []any {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.attrs != nil && now.Sub(f.at) < runtimeSampleEvery {
		return f.attrs
	}
	cur := make([]metrics.Sample, len(runtimeFactNames))
	for i, name := range runtimeFactNames {
		cur[i].Name = name
	}
	metrics.Read(cur)
	prev := f.samples
	window := time.Duration(0)
	if prev != nil {
		window = now.Sub(f.at)
	}
	attrs := []any{
		"go_goroutines", runtimeUint(cur[0]),
		"go_runnable", runtimeUint(cur[1]),
	}
	var latency, pauses *metrics.Float64Histogram
	if prev != nil {
		latency, pauses = runtimeHistogramDelta(prev[2], cur[2]), runtimeHistogramDelta(prev[3], cur[3])
	}
	p99, _ := runtimeHistogramQuantile(latency, 0.99)
	count, longest := runtimeHistogramQuantile(pauses, 1)
	attrs = append(attrs,
		"go_sched_latency_p99", p99,
		"go_gc_pauses", count,
		"go_gc_pause_max", longest,
	)
	if prev != nil {
		total := runtimeFloat(cur[4]) - runtimeFloat(prev[4])
		if total > 0 {
			busy := 1 - (runtimeFloat(cur[5])-runtimeFloat(prev[5]))/total
			gc := (runtimeFloat(cur[6]) - runtimeFloat(prev[6])) / total
			attrs = append(attrs, "go_cpu_busy", runtimeShare(busy), "go_gc_cpu", runtimeShare(gc))
		}
	}
	attrs = append(attrs,
		"go_memory", runtimeUint(cur[7]),
		"go_memory_limit", runtimeUint(cur[8]),
		"go_window", window.Round(time.Millisecond),
	)
	f.at, f.samples, f.attrs = now, cur, attrs
	return attrs
}

func runtimeUint(s metrics.Sample) uint64 {
	if s.Value.Kind() == metrics.KindUint64 {
		return s.Value.Uint64()
	}
	return 0
}

func runtimeFloat(s metrics.Sample) float64 {
	if s.Value.Kind() == metrics.KindFloat64 {
		return s.Value.Float64()
	}
	return 0
}

func runtimeShare(v float64) float64 {
	return math.Round(min(max(v, 0), 1)*100) / 100
}

// runtimeHistogramDelta is what a cumulative histogram gained between samples.
func runtimeHistogramDelta(prev, cur metrics.Sample) *metrics.Float64Histogram {
	if prev.Value.Kind() != metrics.KindFloat64Histogram || cur.Value.Kind() != metrics.KindFloat64Histogram {
		return nil
	}
	p, c := prev.Value.Float64Histogram(), cur.Value.Float64Histogram()
	if len(p.Counts) != len(c.Counts) {
		return nil
	}
	out := &metrics.Float64Histogram{Buckets: c.Buckets, Counts: make([]uint64, len(c.Counts))}
	for i := range c.Counts {
		out.Counts[i] = c.Counts[i] - p.Counts[i]
	}
	return out
}

// runtimeHistogramQuantile returns the sample count and the upper bound of the
// bucket holding quantile q (q=1 is the longest sample), rounded up to the
// microsecond.
func runtimeHistogramQuantile(h *metrics.Float64Histogram, q float64) (uint64, time.Duration) {
	if h == nil {
		return 0, 0
	}
	var total uint64
	for _, n := range h.Counts {
		total += n
	}
	if total == 0 {
		return 0, 0
	}
	want := uint64(math.Ceil(q * float64(total)))
	var seen uint64
	for i, n := range h.Counts {
		seen += n
		if seen >= want {
			bound := h.Buckets[i+1]
			if math.IsInf(bound, 1) {
				bound = h.Buckets[i]
			}
			// Round up to the microsecond: the bound stays an upper bound, and
			// a counted sample below 1 µs (a pause Windows' coarse clock
			// timed as 0, say) reads 1µs, never 0.
			return total, time.Duration(math.Ceil(bound*1e6)) * time.Microsecond
		}
	}
	return total, 0
}
