package transcode

import (
	"testing"
	"time"
)

func TestPublishedKbpsFollowsRecentMedia(t *testing.T) {
	s := &continuousSegmentIndex{}
	s.notePublishedLocked(1_000_000, 4*time.Second)
	if got := s.PublishedKbps(); got != 0 {
		t.Fatalf("one segment reported %d kbps", got)
	}
	s.notePublishedLocked(1_000_000, 4*time.Second)
	if got := s.PublishedKbps(); got != 2000 {
		t.Fatalf("steady media = %d kbps, want 2000", got)
	}
	for range 8 { // 32 s at a higher rate replaces the older media
		s.notePublishedLocked(4_000_000, 4*time.Second)
	}
	if got := s.PublishedKbps(); got != 8000 || len(s.published) != 8 {
		t.Fatalf("recent media = %d kbps over %d segments, want 8000 over 8", got, len(s.published))
	}
}
