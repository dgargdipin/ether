package app

import (
	"runtime"
	"testing"
	"time"
)

func runtimeFact(attrs []any, key string) any {
	for i := 0; i+1 < len(attrs); i += 2 {
		if attrs[i] == key {
			return attrs[i+1]
		}
	}
	return nil
}

// Slow and unavailable request lines carry the runtime's view: a forced GC
// shows in the next sample, and one read serves lines within a second.
func TestRuntimeFactsSampleWindows(t *testing.T) {
	var f runtimeFacts
	start := time.Unix(1_000_000, 0)
	first := f.read(start)
	if n, _ := runtimeFact(first, "go_goroutines").(uint64); n == 0 {
		t.Fatalf("goroutines missing: %v", first)
	}
	if w := runtimeFact(first, "go_window"); w != time.Duration(0) {
		t.Fatalf("first sample window = %v", w)
	}
	runtime.GC()
	if again := f.read(start.Add(runtimeSampleEvery / 2)); &again[0] != &first[0] {
		t.Fatal("a second read within the interval sampled again")
	}
	next := f.read(start.Add(2 * runtimeSampleEvery))
	if n, _ := runtimeFact(next, "go_gc_pauses").(uint64); n == 0 {
		t.Fatalf("forced GC not counted: %v", next)
	}
	if d, _ := runtimeFact(next, "go_gc_pause_max").(time.Duration); d <= 0 {
		t.Fatalf("pause length missing: %v", next)
	}
	if runtimeFact(next, "go_cpu_busy") == nil || runtimeFact(next, "go_sched_latency_p99") == nil || runtimeFact(next, "go_window") != 2*runtimeSampleEvery {
		t.Fatalf("window facts missing: %v", next)
	}
}
