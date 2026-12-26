package playback

import (
	"context"
	"testing"
)

func TestEncoderWarmBufferSharesAndReleasesBytes(t *testing.T) {
	m := new(Manager)
	s := new(session)
	g := &generation{sess: s}
	w := &s.warm
	w.gen = g
	part := &warmPart{off: 6, end: 10, ctx: context.Background(), done: make(chan struct{})}
	w.parts = append(w.parts, part)
	buf, release := m.warmBuffer(w, 4)
	if buf == nil {
		t.Fatal("small warm reservation refused")
	}
	copy(buf, "copy")
	part.publish(buf, release)
	got := make([]byte, 4)
	if n, limit := g.openingRead(t.Context(), got, 5, true); n != 0 || limit != 1 {
		t.Fatalf("gap got %d bytes and limit %d", n, limit)
	}
	if n, _ := g.openingRead(t.Context(), got[:2], 6, true); n != 2 || w.bytes.Load() != 4 {
		t.Fatalf("first read got %d bytes with %d reserved", n, w.bytes.Load())
	}
	if n, _ := g.openingRead(t.Context(), got[2:], 8, true); n != 2 || string(got) != "copy" {
		t.Fatalf("second read got %d bytes, combined %q", n, got)
	}
	if w.bytes.Load() != 0 || m.warmBytes.Load() != 0 {
		t.Fatal("consuming the warm part did not release both reservations")
	}
	w.clearPartsFrom(0)
	if w.bytes.Load() != 0 || m.warmBytes.Load() != 0 {
		t.Fatal("cleanup released a consumed part twice")
	}
}

func TestEncoderWarmBufferEnforcesBothLimits(t *testing.T) {
	m := new(Manager)
	w := new(warmState)
	w.bytes.Store(warmMaxBytes)
	if buf, _ := m.warmBuffer(w, 1); buf != nil {
		t.Fatal("warm cache exceeded the session limit")
	}
	w.bytes.Store(0)
	m.warmBytes.Store(warmParallel * warmMaxBytes)
	if buf, _ := m.warmBuffer(w, 1); buf != nil || w.bytes.Load() != 0 {
		t.Fatal("warm cache exceeded the manager limit or leaked a session reservation")
	}
}
