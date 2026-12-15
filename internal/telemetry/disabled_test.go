package telemetry

import (
	"context"
	"testing"
)

// These tests and benchmarks hold the cost of instrumentation when telemetry
// is off: hot paths call Enabled and skip all span and metric work, and Bulk
// spans never touch the tracer. Run the benchmarks with
//
//	go test -run '^$' -bench Disabled -benchmem ./internal/telemetry/
//
// to see the per-call cost; the tests fail if any of it allocates.

func TestDisabledHotPathDoesNotAllocate(t *testing.T) {
	defer SetEnabledForTest(false)()
	ctx := context.Background()
	if n := testing.AllocsPerRun(1000, func() {
		if Enabled() {
			t.Fatal("Enabled() = true with telemetry off")
		}
	}); n != 0 {
		t.Fatalf("Enabled allocates %.1f times per call", n)
	}
	if n := testing.AllocsPerRun(1000, func() {
		_, span := Start(ctx, Bulk, "bulk")
		span.End()
	}); n != 0 {
		t.Fatalf("a Bulk span allocates %.1f times per call", n)
	}
}

func BenchmarkDisabledEnabledCheck(b *testing.B) {
	defer SetEnabledForTest(false)()
	b.ReportAllocs()
	n := 0
	for b.Loop() {
		if Enabled() {
			n++
		}
	}
	if n != 0 {
		b.Fatal("Enabled() = true with telemetry off")
	}
}

func BenchmarkDisabledBulkSpan(b *testing.B) {
	defer SetEnabledForTest(false)()
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		_, span := Start(ctx, Bulk, "bulk")
		span.End()
	}
}
