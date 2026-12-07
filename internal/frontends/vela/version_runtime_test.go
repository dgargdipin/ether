package vela

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestVersionAndWatchRuntimeWire(t *testing.T) {
	const releaseDuration = 634 * time.Second
	title := frontend.Title{Runtime: 480 * time.Second}
	v := frontend.ReleaseVariant{
		Release: frontend.Release{ID: "verified"},
		Info:    frontend.MediaInfo{Duration: releaseDuration, Streams: []frontend.StreamInfo{{Type: "video", Codec: "h264"}}},
	}
	if got := formatVersionItem("id", v, "")["durationSeconds"]; got != releaseDuration.Seconds() {
		t.Fatalf("version durationSeconds = %v", got)
	}
	if got := watchWire(frontend.WatchStatus{Duration: releaseDuration})["durationSeconds"]; got != releaseDuration.Seconds() || got == title.Runtime.Seconds() {
		t.Fatalf("watch durationSeconds = %v", got)
	}
	v.Info.Estimated = true
	if _, ok := formatVersionItem("id", v, "")["durationSeconds"]; ok {
		t.Fatal("estimated duration was published")
	}
	if _, ok := watchWire(frontend.WatchStatus{})["durationSeconds"]; ok {
		t.Fatal("missing watch duration was published")
	}
}
