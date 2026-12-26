package sessions

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestNarrowsStartedDelivery(t *testing.T) {
	info := core.MediaInfo{BitrateKbps: 6000, Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1920, Height: 800}}}
	directPlay := core.Decision{Kind: core.DecisionDirectPlay}
	directStream := core.Decision{Kind: core.DecisionRemux, VideoCopy: true}
	encoded := core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264", MaxHeight: 720, BitrateKbps: 4000}
	both := core.DecideOptions{DirectPlay: true, DirectStream: true, MaxBitrateKbps: 259800}
	unlimited := core.DecideOptions{DirectPlay: true, DirectStream: true}
	tests := []struct {
		name string
		prev core.DecideOptions
		next core.DecideOptions
		d    core.Decision
		info core.MediaInfo
		want bool
	}{
		// A Plex decision call offers direct play; the start request for the
		// direct-stream answer drops it, under a cap that moved slightly.
		{"start follows direct stream decision", both, core.DecideOptions{DirectStream: true, MaxBitrateKbps: 257567}, directStream, info, false},
		{"direct play dropped after direct play", both, core.DecideOptions{DirectStream: true, MaxBitrateKbps: 259800}, directPlay, info, true},
		{"direct stream dropped after stream-direct delivery", core.DecideOptions{DirectStream: true}, core.DecideOptions{}, directPlay, info, true},
		{"direct stream dropped after direct stream", both, core.DecideOptions{MaxBitrateKbps: 259800}, directStream, info, true},
		{"direct stream dropped after encode", both, core.DecideOptions{MaxBitrateKbps: 259800}, encoded, info, false},
		{"bitrate below copied source", both, core.DecideOptions{DirectPlay: true, DirectStream: true, MaxBitrateKbps: 5000}, directStream, info, true},
		{"bitrate below encode", both, core.DecideOptions{DirectPlay: true, DirectStream: true, MaxBitrateKbps: 3000}, encoded, info, true},
		{"bitrate above encode", both, core.DecideOptions{DirectPlay: true, DirectStream: true, MaxBitrateKbps: 5000}, encoded, info, false},
		{"minor bitrate jitter on encode", core.DecideOptions{DirectPlay: true, DirectStream: true, MaxBitrateKbps: 4000}, core.DecideOptions{DirectStream: true, MaxBitrateKbps: 3900}, encoded, info, false},
		{"multi-audio remux uses decision bitrate not container aggregate", core.DecideOptions{DirectPlay: true, DirectStream: true, MaxBitrateKbps: 40000}, core.DecideOptions{DirectStream: true, MaxBitrateKbps: 38000},
			core.Decision{Kind: core.DecisionRemux, VideoCopy: true, BitrateKbps: 30640},
			core.MediaInfo{BitrateKbps: 50000, Streams: info.Streams}, false},
		{"missing container bitrate falls back to file size and duration", unlimited, core.DecideOptions{DirectPlay: true, DirectStream: true, MaxBitrateKbps: 4000}, directPlay,
			core.MediaInfo{Size: 9_000_000_000, Duration: 2 * time.Hour, Streams: info.Streams}, true},
		{"unlimited to high bitrate cap above source", unlimited, core.DecideOptions{DirectPlay: true, DirectStream: true, MaxBitrateKbps: 20000}, directStream, info, false},
		{"height below copied source", both, core.DecideOptions{DirectPlay: true, DirectStream: true, MaxBitrateKbps: 259800, MaxHeight: 720}, directStream, info, true},
		{"height above copied source", both, core.DecideOptions{DirectPlay: true, DirectStream: true, MaxBitrateKbps: 259800, MaxHeight: 1080}, directStream, info, false},
		{"height below encode", both, core.DecideOptions{DirectPlay: true, DirectStream: true, MaxBitrateKbps: 259800, MaxHeight: 480}, encoded, info, true},
		{"height above encode", both, core.DecideOptions{DirectPlay: true, DirectStream: true, MaxBitrateKbps: 259800, MaxHeight: 720}, encoded, info, false},
		{"unchanged", both, both, directStream, info, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := narrowsStartedDelivery(tt.prev, tt.next, tt.d, tt.info); got != tt.want {
				t.Fatalf("narrowsStartedDelivery = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNoteClientStartupRetryServerUploadBudgetAndDeliveryDecision(t *testing.T) {
	ctx := t.Context()
	viewer := &core.Viewer{ID: 7}
	device := core.Device{ID: "tv-1"}
	item := core.MovieKey(42)
	info := core.MediaInfo{BitrateKbps: 10000, Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1920, Height: 1080}}}

	newBroker := func(ps *core.PlaySession, protocol frontend.Protocol, opts core.DecideOptions, dec core.Decision, caps core.ClientCaps) *Broker {
		binding := &brokerSession{
			public:   frontend.Session{ID: "sess-1", Protocol: protocol, Item: item, ViewerID: viewer.ID, Device: device, StartedAt: time.Now()},
			playID:   ps.ID,
			caps:     caps,
			opts:     opts,
			decision: dec,
		}
		return &Broker{
			deps:     BrokerDeps{Now: time.Now, Playback: &fakePlayback{sessions: map[string]*core.PlaySession{ps.ID: ps}}},
			sessions: map[string]*brokerSession{binding.public.ID: binding},
		}
	}

	t.Run("server upload budget drop on encode is not a client retry", func(t *testing.T) {
		ps := &core.PlaySession{ID: "play-1", Key: item, BytesServed: 1024, Experience: &core.PlayExperience{Requested: true}, Info: info}
		prevCaps := core.ClientCaps{Remote: true, UploadBudgetCapKbps: 8000}
		b := newBroker(ps, "plex", core.DecideOptions{DirectPlay: true, DirectStream: true, MaxBitrateKbps: 8000},
			core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264", MaxHeight: 1080, BitrateKbps: 8000}, prevCaps)

		req := frontend.PlanRequest{
			Protocol: "plex", Viewer: viewer, Item: item, Device: device,
			Caps:   core.ClientCaps{Remote: true, UploadBudgetCapKbps: 6000},
			Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectStream: true, MaxBitrateKbps: 6000}},
		}
		b.noteClientStartupRetry(req, ps, "sess-1")
		b.saveStartupRetryFailure(ctx, b.sessions["sess-1"])
		if got := b.startupVideoFailuresForVersion(ctx, deviceKey{viewer: viewer.ID, protocol: "plex", device: device.ID}, startupFailurePrefix(ps), ""); len(got) != 0 {
			t.Fatalf("upload budget drop recorded failure: %v", got)
		}

		// A client-requested drop below the upload budget still counts.
		req.Caps.UploadBudgetCapKbps = 0
		req.Intent.Options.MaxBitrateKbps = 4000
		b.noteClientStartupRetry(req, ps, "sess-1")
		b.saveStartupRetryFailure(ctx, b.sessions["sess-1"])
		if got := b.startupVideoFailuresForVersion(ctx, deviceKey{viewer: viewer.ID, protocol: "plex", device: device.ID}, startupFailurePrefix(ps), ""); got[startupAVCEncode] != 1080 {
			t.Fatalf("client bitrate drop missed failure: %v", got)
		}
	})

	t.Run("dropping direct play still counts even while upload budget moved", func(t *testing.T) {
		ps := &core.PlaySession{ID: "play-2", Key: item, BytesServed: 1024, Experience: &core.PlayExperience{Requested: true}, Info: info}
		prevCaps := core.ClientCaps{Remote: true, UploadBudgetCapKbps: 12000}
		b := newBroker(ps, "plex", core.DecideOptions{DirectPlay: true, DirectStream: true, MaxBitrateKbps: 12000},
			core.Decision{Kind: core.DecisionDirectPlay, VideoCopy: true, BitrateKbps: 10000}, prevCaps)

		req := frontend.PlanRequest{
			Protocol: "plex", Viewer: viewer, Item: item, Device: device,
			Caps:   core.ClientCaps{Remote: true, UploadBudgetCapKbps: 11000},
			Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: false, DirectStream: true, MaxBitrateKbps: 11000}},
		}
		b.noteClientStartupRetry(req, ps, "sess-1")
		b.saveStartupRetryFailure(ctx, b.sessions["sess-1"])
		if got := b.startupVideoFailuresForVersion(ctx, deviceKey{viewer: viewer.ID, protocol: "plex", device: device.ID}, startupFailurePrefix(ps), ""); got["h264"] != 1080 {
			t.Fatalf("direct play drop missed failure: %v", got)
		}
	})

	t.Run("uses DeliveryDecision when StreamDirect overrode a remux plan", func(t *testing.T) {
		delivered := core.Decision{Kind: core.DecisionDirectPlay, VideoCopy: true, AudioCopy: true}
		ps := &core.PlaySession{ID: "play-3", Key: item, BytesServed: 1024, Experience: &core.PlayExperience{Requested: true},
			Info: info, DeliveryDecision: &delivered}
		ps.Experience.RequestedAt = time.Now().Add(time.Hour)
		b := newBroker(ps, "jellyfin", core.DecideOptions{DirectPlay: true, DirectStream: true},
			core.Decision{Kind: core.DecisionRemux, VideoCopy: true}, core.ClientCaps{})

		req := frontend.PlanRequest{
			Protocol: "jellyfin", Viewer: viewer, Item: item, Device: device,
			Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: false, DirectStream: true}},
		}
		b.noteClientStartupRetry(req, ps, "sess-1")
		b.saveStartupRetryFailure(ctx, b.sessions["sess-1"])
		if got := b.startupVideoFailuresForVersion(ctx, deviceKey{viewer: viewer.ID, protocol: "jellyfin", device: device.ID}, startupFailurePrefix(ps), ""); got["h264"] != 1080 {
			t.Fatalf("StreamDirect fallback missed failure: %v", got)
		}
	})

	for _, tc := range []struct {
		name  string
		bytes int64
		media bool
		age   time.Duration
		retry bool
	}{
		{name: "narrower request before first byte", retry: true},
		{name: "narrower request after video delivery", bytes: 1024, media: true, retry: true},
		{name: "narrower request outside startup window", bytes: 1024, age: startupRetryWindow + time.Second, retry: true},
		{name: "stop without narrower retry", bytes: 1024},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ps := &core.PlaySession{ID: "play", Key: item, BytesServed: tc.bytes, StartupMediaServed: tc.media, Info: info,
				Experience: &core.PlayExperience{Requested: true, RequestedAt: time.Now().Add(time.Hour)}}
			b := newBroker(ps, "jellyfin", core.DecideOptions{DirectPlay: true, DirectStream: true},
				core.Decision{Kind: core.DecisionDirectPlay}, core.ClientCaps{})
			b.sessions["sess-1"].public.StartedAt = time.Now().Add(-tc.age)
			if tc.retry {
				req := frontend.PlanRequest{
					Protocol: "jellyfin", Viewer: viewer, Item: item, Device: device,
					Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectStream: true}},
				}
				b.noteClientStartupRetry(req, ps, "sess-1")
				b.saveStartupRetryFailure(ctx, b.sessions["sess-1"])
			} else {
				b.noteStartupVideoFailure(ctx, b.sessions["sess-1"])
			}
			if got := b.startupVideoFailuresForVersion(ctx, deviceKey{viewer: viewer.ID, protocol: "jellyfin", device: device.ID}, startupFailurePrefix(ps), ""); len(got) != 0 {
				t.Fatalf("unexpected remembered failure: %v", got)
			}
		})
	}

}
