package usenet

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/telemetry"
)

// With telemetry off, a body fetch's span hooks must reduce to one Enabled
// check: no span, no attributes, no allocation.

func TestTelemetryOffBodySpanDoesNotAllocate(t *testing.T) {
	defer telemetry.SetEnabledForTest(false)()
	ctx := context.Background()
	wire := newBodyWire(&Conn{wire: new(atomic.Int64)})
	errFetch := errors.New("fetch failed")
	if n := testing.AllocsPerRun(1000, func() {
		span := beginBodySpan(ctx, nil, core.PriorityLive, false)
		if span != nil {
			t.Fatal("telemetry off opened a body span")
		}
		span.end(ctx, &wire, nil, 0, errFetch)
	}); n != 0 {
		t.Fatalf("telemetry-off body span hooks allocate %.1f times per fetch", n)
	}
}

func BenchmarkTelemetryOffBodySpan(b *testing.B) {
	defer telemetry.SetEnabledForTest(false)()
	ctx := context.Background()
	wire := newBodyWire(&Conn{wire: new(atomic.Int64)})
	b.ReportAllocs()
	for b.Loop() {
		span := beginBodySpan(ctx, nil, core.PriorityLive, false)
		span.end(ctx, &wire, nil, 0, nil)
	}
}
