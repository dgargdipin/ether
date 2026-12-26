package livetv

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// A low limit named after the tune, with no encoder left, takes a 4K channel to
// 1080p. The 4K picture itself is never squeezed into it.
func TestLateLowQualityTakesA4KChannelTo1080p(t *testing.T) {
	runner := &slotRunner{ContinuousRunner: &mvSeqRunner{segment: 2 * time.Second, readyIndex: true}}
	runner.free.Store(1)
	tr := &uhdTranscoder{plays: true}
	tr.hw, tr.cores, tr.measured, tr.runner = uhdHardware, 8, uhdMeasured(2.4), runner
	s := testService(t, Options{Transcoder: tr})
	c, err := s.SaveChannel(t.Context(), Channel{Name: "UHD", Number: "94", Kind: "virtual", OffAir: true, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	user := core.User{ID: 1, IsOwner: true}
	ss := &session{ctx: t.Context(), ready: true, info: SessionInfo{ID: "late", UserID: 1, Channel: c}, user: user, caps: core.ClientCaps{VideoCodecs: []string{"hevc", "h264"}}}
	if err := s.startBroadcast(t.Context(), ss); err != nil {
		t.Fatal(err)
	}
	b := ss.broadcast.broadcast
	if ss.broadcast.attached.own.height != 2160 {
		t.Fatalf("started at %dp", ss.broadcast.attached.own.height)
	}
	s.mu.Lock()
	s.sessions["late"] = ss
	s.mu.Unlock()
	if _, err := s.SessionWithQuality(t.Context(), "late", &user, frontend.LiveTVPlaybackQuality{MaxBitrateKbps: 2000, MaxHeight: 720}); err != nil {
		t.Fatal(err)
	}
	defer ss.broadcast.close()
	b.mu.Lock()
	defer b.mu.Unlock()
	if ss.broadcast.broadcast != b || len(b.renditions) != 1 {
		t.Fatalf("the channel started again or runs %d encoders", len(b.renditions))
	}
	for _, r := range b.renditions {
		if want := b.wantLocked(r, false); want.height != 1080 || want.kbps != 2000 {
			t.Fatalf("sends %dp at %d kbps, want 1080p at 2000", want.height, want.kbps)
		}
	}
}
