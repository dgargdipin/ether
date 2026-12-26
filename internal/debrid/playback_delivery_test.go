package debrid

import (
	"testing"
	"time"
)

func TestPlaybackDeliveryCountsOverlappingRangesOnce(t *testing.T) {
	var meter playbackDelivery
	start := time.Unix(100, 0)
	meter.begin(start)
	meter.begin(start.Add(time.Second))
	meter.received(4 << 20)
	meter.end(start.Add(2 * time.Second))
	meter.received(2 << 20)
	s := meter.snapshot(start.Add(3 * time.Second))
	if s.Busy != 3*time.Second || s.Bytes != 6<<20 || s.Fetches != 2 || s.InFlight != 1 {
		t.Fatalf("active sample = %+v", s)
	}
	meter.end(start.Add(4 * time.Second))
	meter.begin(start.Add(10 * time.Second))
	s = meter.snapshot(start.Add(11 * time.Second))
	if s.Busy != 5*time.Second || s.Bytes != 6<<20 {
		t.Fatalf("sample after idle gap = %+v", s)
	}
}
