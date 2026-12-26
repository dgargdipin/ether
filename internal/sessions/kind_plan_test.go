package sessions

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// kindPlayback extends fakePlayback with the plugin kind entry points so a
// plugin key can be planned through the real Broker.Plan path.
type kindPlayback struct {
	fakePlayback
	info     core.MediaInfo
	prepared int
	inspect  func(context.Context)
}

func (k *kindPlayback) PrepareKind(ctx context.Context, u *core.User, in core.KindInput, c core.ClientCaps) (*core.PlaySession, error) {
	if k.inspect != nil {
		k.inspect(ctx)
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, p := range k.sessions {
		if p.UserID == u.ID && p.ClientID == c.ClientID && p.Key == in.Title.Key {
			return p, nil
		}
	}
	k.prepared++
	id := fmt.Sprintf("kind-source-%d", k.prepared)
	p := &core.PlaySession{
		ID: id, UserID: u.ID, ClientID: c.ClientID, Key: in.Title.Key,
		Info:       k.info,
		Resolution: &core.Resolution{Release: core.Release{ID: "kind:" + in.SourceID, Name: in.Title.Title, Protocol: core.ProtocolHTTP}},
	}
	k.sessions[id] = p
	return p, nil
}

func (k *kindPlayback) SessionForKind(user int64, client string, key core.RatingKey) (*core.PlaySession, bool) {
	return k.SessionFor(user, client, key)
}

// A plugin key planned through the real Broker.Plan entry point is transcoded
// when the client caps reject the source codec and direct-plays when they fit,
// exactly like a catalogue title (spec §15.1).
func TestPlanKindDecidesTranscodeOrDirect(t *testing.T) {
	ctx := context.Background()
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	key := core.PluginKey(7)
	source := func(ctx context.Context, _ *core.Viewer, k core.RatingKey) (*core.KindInput, error) {
		return &core.KindInput{
			Title:    &core.Title{Key: k, Type: core.TypeMovie, Title: "Plugin Leaf"},
			SourceID: "leaf-1",
			Open:     func(context.Context) (core.MediaSource, error) { return nil, core.ErrNotAvailable },
		}, nil
	}
	newBroker := func(info core.MediaInfo) (*Broker, *kindPlayback) {
		playback := &kindPlayback{fakePlayback: fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4}, info: info}
		events := NewEventBus(nil, active)
		t.Cleanup(events.Close)
		b, err := NewBroker(BrokerDeps{SurfacePolicy: testSessionPolicy,
			Events: events, Playback: playback, Transcoder: profileTranscoder{}, Progress: &fakeProgress{},
			ActiveViewer: active, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true },
			BitrateLimit: func(*core.Viewer) int { return 0 },
			OnTimeline:   func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
			KindSource:   source,
			Lookup: func(context.Context, *core.Viewer, core.Device, core.RatingKey) (*core.Title, error) {
				return nil, core.ErrNotFound
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { b.Close(ctx) })
		return b, playback
	}
	// Caps that accept h264/mkv only.
	caps := core.ClientCaps{Product: "Plex", ClientID: "c1", MaxHeight: 1080,
		VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac", "eac3"}, Containers: []string{"mkv", "mp4"}}

	// Source is HEVC in mkv: the client caps reject the codec, so the plan
	// must transcode.
	hevc := core.MediaInfo{Container: "mkv", Duration: 100 * time.Second, Size: 100 << 20,
		Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "hevc", Width: 1920, Height: 1080},
			{Index: 1, Type: "audio", Codec: "eac3", Channels: 6},
		}}
	b, playback := newBroker(hevc)
	allow := true
	plan, err := b.Plan(ctx, frontend.PlanRequest{Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "d"}, Protocol: "plex", Item: key, Caps: caps, Intent: frontend.PlayIntent{AllowTranscoding: &allow, Options: core.DecideOptions{DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1}}})
	if err != nil {
		t.Fatalf("Plan (hevc): %v", err)
	}
	if plan.Decision.Kind == core.DecisionDirectPlay {
		t.Fatalf("hevc plan decision = directplay, want a transcode/remux; plan=%+v", plan)
	}
	if playback.prepared != 1 {
		t.Fatalf("kind prepares = %d, want 1", playback.prepared)
	}

	// Source is H.264 in mkv: the client direct-plays it.
	h264 := core.MediaInfo{Container: "mkv", Duration: 100 * time.Second, Size: 100 << 20,
		Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080},
			{Index: 1, Type: "audio", Codec: "eac3", Channels: 6},
		}}
	b2, _ := newBroker(h264)
	plan2, err := b2.Plan(ctx, frontend.PlanRequest{Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "d"}, Protocol: "plex", Item: key, Caps: caps, Intent: frontend.PlayIntent{AllowTranscoding: &allow, Options: core.DecideOptions{DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1}}})
	if err != nil {
		t.Fatalf("Plan (h264): %v", err)
	}
	if plan2.Decision.Kind != core.DecisionDirectPlay {
		t.Fatalf("h264 plan decision = %q, want directplay", plan2.Decision.Kind)
	}
}

// The active viewing and the cold plan share an owner gate. A plugin resolve
// can block on upstream work while the viewer reports and stops that viewing.
func TestPlanKindResolveDoesNotBlockTimelineOrStop(t *testing.T) {
	ctx := t.Context()
	viewer := &core.Viewer{ID: 1}
	device := core.Device{ID: "player"}
	access := frontend.SessionAccess{Viewer: viewer, Device: device, Protocol: "jellyfin"}
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	events := NewEventBus(nil, active)
	defer events.Close()

	resolving := make(chan struct{})
	release := make(chan struct{})
	b, err := NewBroker(BrokerDeps{
		SurfacePolicy: testSessionPolicy,
		Events:        events,
		Playback:      &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4},
		Transcoder:    fakeBrokerTranscoder{},
		Progress:      &fakeProgress{},
		ActiveViewer:  active,
		CanPlay:       func(*core.Viewer, bool, time.Time) bool { return true },
		BitrateLimit:  func(*core.Viewer) int { return 0 },
		OnTimeline:    func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
			return &core.Title{Key: key}, nil
		},
		KindSource: func(_ context.Context, _ *core.Viewer, key core.RatingKey) (*core.KindInput, error) {
			return &core.KindInput{
				Title: &core.Title{Key: key, Type: core.TypeMovie, Title: "Cold plugin item"},
				AwaitSource: func(ctx context.Context) (context.Context, error) {
					close(resolving)
					select {
					case <-release:
						return ctx, core.ErrNotAvailable
					case <-ctx.Done():
						return ctx, ctx.Err()
					}
				},
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(ctx)

	req := frontend.PlanRequest{Viewer: viewer, Device: device, Protocol: access.Protocol, Item: core.MovieKey(1),
		Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: true}}}
	plan, err := b.Plan(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	playing, err := b.Open(ctx, frontend.OpenRequest{Viewer: viewer, Device: device, Protocol: access.Protocol, PlanID: plan.ID})
	if err != nil {
		t.Fatal(err)
	}

	coldCtx, cancelCold := context.WithCancel(ctx)
	coldDone := make(chan error, 1)
	req.Item = core.PluginKey(7)
	go func() {
		defer close(coldDone)
		_, err := b.Plan(coldCtx, req)
		coldDone <- err
	}()
	defer func() {
		cancelCold()
		<-coldDone
	}()

	// The deadline only bounds a deadlock. The assertion is that both controls
	// finish while the resolver is still blocked on release.
	controlCtx, cancelControls := context.WithTimeout(ctx, 5*time.Second)
	defer cancelControls()
	select {
	case <-resolving:
	case <-controlCtx.Done():
		t.Fatal("cold plan did not enter source resolution")
	}
	if err := b.Report(controlCtx, access, playing.ID, frontend.Timeline{State: "paused", Position: time.Minute, Duration: time.Hour}); err != nil {
		t.Fatalf("timeline during cold resolve: %v", err)
	}
	if err := b.Stop(controlCtx, access, playing.ID); err != nil {
		t.Fatalf("stop during cold resolve: %v", err)
	}
	close(release)
	if err := <-coldDone; !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("cold plan after releasing resolve: %v", err)
	}
}

func TestVelaKindPlanPassesAudioDeliveryDecisionToSourceOpen(t *testing.T) {
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	events := NewEventBus(nil, active)
	t.Cleanup(events.Close)
	info := core.MediaInfo{
		Container: "flac", Duration: time.Minute, Size: 10 << 20,
		Streams: []core.StreamInfo{{Type: "audio", Codec: "flac", Channels: 2, SampleRate: 96000, BitDepth: 24}},
	}
	pb := &kindPlayback{
		fakePlayback: fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4},
		info:         info,
	}
	var openedWithDecision core.DecisionKind
	pb.inspect = func(ctx context.Context) {
		decision, ok := core.PlaybackSourceDecision(ctx)
		if ok && decision.Decide != nil {
			openedWithDecision = decision.Decide(info, &core.Resolution{
				Release: core.Release{Protocol: core.ProtocolHTTP},
			}).Kind
		}
	}
	b, err := NewBroker(BrokerDeps{
		SurfacePolicy: testSessionPolicy, Events: events, Playback: pb, Transcoder: profileTranscoder{},
		Progress: &fakeProgress{}, ActiveViewer: active, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true },
		BitrateLimit: func(*core.Viewer) int { return 0 },
		OnTimeline:   func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		KindSource: func(_ context.Context, _ *core.Viewer, key core.RatingKey) (*core.KindInput, error) {
			return &core.KindInput{
				Title: &core.Title{Key: key, Type: core.TypeMovie, MediaClass: core.MediaClassMusic, Title: "Plugin audio"},
				Open:  func(context.Context) (core.MediaSource, error) { return nil, core.ErrNotAvailable },
			}, nil
		},
		Lookup: func(context.Context, *core.Viewer, core.Device, core.RatingKey) (*core.Title, error) {
			return nil, core.ErrNotFound
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close(context.Background()) })

	plan, err := b.Plan(t.Context(), frontend.PlanRequest{
		Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "vela"}, Protocol: "vela", Item: core.PluginKey(7),
		Caps: core.ClientCaps{
			ClientID: "vela", Product: "Vela Web", Containers: []string{"flac"}, AudioCodecs: []string{"flac"},
			Profiles: &core.ClientCapabilityProfiles{
				DirectPlay: []core.ClientDirectPlayProfile{{MediaType: "audio", Containers: []string{"flac"}, AudioCodecs: []string{"flac"}}},
			},
		},
		Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: true, AudioStream: -1, SubtitleStream: -1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if openedWithDecision != core.DecisionDirectPlay || plan.Decision.Kind != openedWithDecision {
		t.Fatalf("source-open decision = %q, plan decision = %q, want direct play", openedWithDecision, plan.Decision.Kind)
	}
}
