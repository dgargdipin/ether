package playback

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type stallFailoverHLS struct{ *fixedFormatHLS }

func (*stallFailoverHLS) SwapWouldCopyVideo(core.MediaInfo) bool { return false }

type stallFailoverResolver struct {
	core.Resolver
	requests chan core.ResolveRequest
}

func (r *stallFailoverResolver) Resolve(ctx context.Context, req core.ResolveRequest) (*core.Resolution, error) {
	r.requests <- req
	return r.Resolver.Resolve(ctx, req)
}

func TestRepeatedRemuxStallsRecoverWithoutSlowReadSamples(t *testing.T) {
	const dur = 100 * time.Second
	uhd := mkv("UHD", 400_000_000, dur)
	uhd.Height, uhd.Codec = 2160, "hevc"
	incompatible := mkv("DV5", 300_000_000, dur)
	incompatible.HDR = true
	low := mkv("LOW", 100_000_000, dur)
	h := newHarness(t, []*fakeRelease{uhd, incompatible, low}, []string{"UHD", "DV5", "LOW"}, func(_ *harness, o *Options) {
		speedOpts(o)
		o.MaxDownFailovers = 1
	})
	ps := h.prepare(owner, movieKey, "repeated-stalls")
	s := h.m.lookup(ps.ID)
	hls := &stallFailoverHLS{&fixedFormatHLS{fakeHLS: h.tr.addHLS(ps.ID)}}
	h.m.deps.HLSLookup = func(string) (core.HLSSession, bool) { return hls, true }
	h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true})

	resolver := &stallFailoverResolver{Resolver: h.m.deps.Resolver, requests: make(chan core.ResolveRequest, 8)}
	h.m.deps.Resolver = resolver
	events := make(chan string, 8)
	defer h.m.Subscribe(func(ev Event) {
		if ev.Kind == "downfailover" || ev.Kind == "error" {
			events <- ev.Kind
		}
	})()

	// A speed-only attempt already exhausted its budget and excluded LOW.
	h.m.noteFailedDownFailover(s, []string{"LOW"})
	for i := 1; i <= 3; i++ {
		h.clock.Advance(12 * time.Second)
		now := h.clock.Now()
		s.mu.Lock()
		s.exp.events++
		s.mu.Unlock()
		h.m.checkSpeed(s, now)
		if i < 3 && s.current().backgroundFailover.Load() {
			t.Fatalf("scheduled a swap after only %d stalls", i)
		}
	}
	if !s.current().backgroundFailover.Load() && s.current().releaseID() == "UHD" {
		t.Fatal("three stalls did not schedule recovery")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	select {
	case event := <-events:
		if event != "downfailover" {
			t.Fatalf("recovery emitted %q", event)
		}
	case <-ctx.Done():
		t.Fatal("no recovery event")
	}
	select {
	case req := <-resolver.requests:
		if req.RecoveryMaxHeight != 1080 || req.PreferredOnly {
			t.Fatalf("fresh recovery query: maxHeight=%d preferredOnly=%v", req.RecoveryMaxHeight, req.PreferredOnly)
		}
	default:
		t.Fatal("recovery made no lower-height discovery request")
	}
	st, ok := h.m.Session(ps.ID)
	if !ok || st.Resolution.Release.ID != "LOW" || st.DownFailovers != 1 {
		t.Fatalf("expected lower-bitrate recovery, got %+v", st)
	}
	if h.resolver.isBad("DV5") || h.resolver.isBad("UHD") {
		t.Fatal("session-specific recovery marked a release bad")
	}
}
