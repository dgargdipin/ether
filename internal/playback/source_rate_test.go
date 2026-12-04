package playback

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestPlaybackPeakRate(t *testing.T) {
	info := core.MediaInfo{Duration: 100 * time.Second, BitrateKbps: 16_000}
	const size = 100_000_000
	if got := playbackPeakRate(info, size, nil); got != 2_000_000 {
		t.Fatalf("probed bitrate floor = %d", got)
	}
	points := []IndexPoint{
		{Offset: 1_000, Time: 0},
		{Offset: 10_000_000, Time: 5 * time.Second},
		{Offset: 50_000_000, Time: 15 * time.Second},
		{Offset: 100_000_001, Time: 25 * time.Second}, // outside the file
	}
	if got := playbackPeakRate(info, size, points); got != 4_000_000 {
		t.Fatalf("peak floor = %d", got)
	}
	info.Estimated = true
	if got := playbackPeakRate(info, size, nil); got != 1_000_000 {
		t.Fatalf("size/runtime floor = %d", got)
	}
}
