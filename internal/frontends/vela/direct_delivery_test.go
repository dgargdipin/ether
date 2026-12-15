package vela

import (
	"testing"
	"time"
)

func TestDirectStartupRateRequiresBufferingAndFreshMeasurements(t *testing.T) {
	now := time.Unix(1000, 0)
	d := directDeliveryWindow{
		buffering: now.Add(-time.Second),
		clientAt:  now,
		clientBps: 18_900_000,
	}
	if got := d.startupRate(now); got != 0 {
		t.Fatalf("first short stall: got %v, want no early handoff evidence", got)
	}
	d.stalls[1] = now.Add(-5 * time.Second)
	if got := d.startupRate(now); got != d.clientBps {
		t.Fatalf("repeated startup stall: got %v, want %v", got, d.clientBps)
	}
	d.clientAt = now.Add(-time.Minute)
	d.first, d.last, d.bytes, d.samples = now.Add(-4*time.Second), now, 8_000_000, 4
	if got := d.startupRate(now); got != 16_000_000 {
		t.Fatalf("fresh server samples: got %v, want 16000000", got)
	}
	d.buffering = time.Time{}
	if got := d.startupRate(now); got != 0 {
		t.Fatalf("playing: got %v, want no early handoff evidence", got)
	}
}
