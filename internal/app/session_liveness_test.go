package app

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/sessions"
)

type restartTranscoder struct{ activityTranscoder }

func (restartTranscoder) Decide(_ core.MediaInfo, _ core.ClientCaps, opts core.DecideOptions) core.Decision {
	if opts.DirectPlay {
		return core.Decision{Kind: core.DecisionDirectPlay, VideoCopy: true, AudioCopy: true}
	}
	return core.Decision{Kind: core.DecisionRemux, Container: "mp4", VideoCopy: true, AudioCodec: "aac", AudioChannels: 2}
}

func TestOwnerActivityRetiresAbandonedPlexWebStarts(t *testing.T) {
	ctx := t.Context()
	viewer := &core.Viewer{ID: 2}
	device := core.Device{ID: "chrome", Product: "Plex Web", Platform: "Chrome"}
	item := core.MovieKey(42)
	caps := core.ClientCaps{ClientID: device.ID, Protocol: "plex"}
	p := &activityPlayback{entries: map[string]*core.PlaySession{}}
	activeViewer := func(context.Context, int64) (*core.Viewer, error) { return viewer, nil }
	events := sessions.NewEventBus(nil, activeViewer)
	defer events.Close()
	broker, err := sessions.NewBroker(sessions.BrokerDeps{
		SurfacePolicy: sessionPolicy,
		Lookup: func(context.Context, *core.Viewer, core.Device, core.RatingKey) (*core.Title, error) {
			return &core.Title{Key: item}, nil
		},
		Playback: p, Transcoder: restartTranscoder{}, Progress: activityProgress{}, ActiveViewer: activeViewer, Events: events,
		CanPlay: func(*core.Viewer, bool, time.Time) bool { return true }, BitrateLimit: func(*core.Viewer) int { return 0 },
		OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Close(context.Background())

	open := func(source *core.PlaySession, id, player string, opts core.DecideOptions) core.Decision {
		t.Helper()
		plan, err := broker.Plan(sessions.WithPlanAdmission(ctx, func(context.Context) (sessions.PlanAdmission, error) {
			return sessions.PlanAdmission{Source: source, Caps: caps, Options: opts}, nil
		}), frontend.PlanRequest{Viewer: viewer, Device: device, Item: item, Protocol: "plex", Caps: caps,
			Intent: frontend.PlayIntent{ClientSessionID: id, PlaybackID: player, Options: opts}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := broker.Open(ctx, frontend.OpenRequest{Viewer: viewer, Device: device, Protocol: "plex", PlanID: plan.ID}); err != nil {
			t.Fatal(err)
		}
		return plan.Decision
	}

	// Two direct-play attempts supplied bytes before the browser backed out.
	// Neither reported playing or still had a broker binding when it restarted.
	old := make([]string, 0, 2)
	for _, release := range []string{"flux", "playweb"} {
		source, err := p.Prepare(ctx, viewer, item, caps)
		if err != nil {
			t.Fatal(err)
		}
		source.Resolution = &core.Resolution{Release: core.Release{ID: release}}
		source.BytesServed = 4096
		source.Liveness, source.ViewerState = core.SessionLivenessPaused, "paused"
		old = append(old, source.ID)
	}
	owner := ownerPlayback{Playback: p}
	if rows := ownerSessionStatuses(owner.Sessions(context.Background())); len(rows) != 2 {
		t.Fatalf("before restart got %d Activity rows, want 2", len(rows))
	}

	source, err := p.Prepare(ctx, viewer, item, caps)
	if err != nil {
		t.Fatal(err)
	}
	source.Liveness, source.ViewerState = core.SessionLivenessPaused, "paused"
	d := open(source, "audio-restart", "plex-web-player", core.DecideOptions{Protocol: "hls"})
	if d.Kind != core.DecisionRemux || !d.VideoCopy || d.AudioCodec != "aac" {
		t.Fatalf("want audio-only conversion, got %+v", d)
	}
	rows := ownerSessionStatuses(owner.Sessions(context.Background()))
	if len(rows) != 1 || rows[0].ID != source.ID {
		t.Fatalf("after restart got %d Activity rows, want only %s", len(rows), source.ID)
	}
	for _, id := range old {
		if _, ok := p.Session(id); ok {
			t.Errorf("abandoned attempt %s was not ended", id)
		}
	}

	// Once the replacement reports playback, a different player on the
	// same device must be able to open the title without ending it.
	access := frontend.SessionAccess{Viewer: viewer, Device: device, Protocol: "plex"}
	timeline := frontend.Timeline{State: "playing", PlaybackID: "plex-web-player", Position: time.Minute, Duration: time.Hour}
	if err := broker.Report(ctx, access, "audio-restart", timeline); err != nil {
		t.Fatal(err)
	}
	tab, err := p.Prepare(ctx, viewer, item, caps)
	if err != nil {
		t.Fatal(err)
	}
	tab.Liveness = core.SessionLivenessPlaying
	open(tab, "second-tab", "second-player", core.DecideOptions{DirectPlay: true})
	second := timeline
	second.PlaybackID = "second-player"
	if err := broker.Report(ctx, access, "second-tab", second); err != nil {
		t.Fatal(err)
	}
	if err := broker.Report(ctx, access, "audio-restart", timeline); err != nil {
		t.Fatal(err)
	}
	if rows := ownerSessionStatuses(owner.Sessions(context.Background())); len(rows) != 2 {
		t.Fatalf("got %d Activity rows for two independent players, want 2", len(rows))
	}
}

func TestOverviewActivityAndRestartGateShareLivenessRule(t *testing.T) {
	const title = 42
	caps := core.ClientCaps{Protocol: "plex"}
	p := &activityPlayback{entries: map[string]*core.PlaySession{
		"playing":     {ID: "playing", Liveness: core.SessionLivenessPlaying, UserID: 1, ClientID: "tv", Client: caps, Key: title},
		"paused":      {ID: "paused", Liveness: core.SessionLivenessPaused, ViewerState: "paused"},
		"starting":    {ID: "starting", Liveness: core.SessionLivenessStarting},
		"idle":        {ID: "idle", Liveness: core.SessionLivenessIdle},
		"stopped":     {ID: "stopped", Liveness: core.SessionLivenessStopped, ViewerState: "stopped"},
		"prepared":    {ID: "prepared", PreparedOnly: true, Liveness: core.SessionLivenessStarting, UserID: 1, ClientID: "other-tv", Client: caps, Key: title},
		"replacement": {ID: "replacement", PreparedOnly: true, Liveness: core.SessionLivenessStarting, UserID: 1, ClientID: "tv", Client: caps, Key: title},
		"disc":        {ID: "disc", PreparedOnly: true, Liveness: core.SessionLivenessStarting, UserID: 1, ClientID: "tv", Client: caps, Key: title, IndependentRead: true},
	}}
	a := &App{brokerPlayback: p}
	owner := ownerPlayback{Playback: p, app: a}

	// Overview and Activity share the owner status projection.
	visible := ownerSessionStatuses(owner.Sessions(context.Background()))
	if len(visible) != 5 {
		t.Fatalf("visible sessions = %d, want playing, paused, and three starts", len(visible))
	}
	seen := map[string]core.SessionLivenessState{}
	for _, s := range visible {
		seen[s.ID] = s.Liveness
	}
	if seen["playing"] != core.SessionLivenessPlaying || seen["paused"] != core.SessionLivenessPaused ||
		seen["prepared"] != core.SessionLivenessStarting || seen["disc"] != core.SessionLivenessStarting ||
		seen["replacement"] != "" {
		t.Fatalf("unexpected visible set: %+v", seen)
	}

	// Restart/update gate counts ONLY actively playing streams (excludes paused, starting, idle, stopped, prepared).
	if got := a.activeSessionCount(); got != 1 {
		t.Fatalf("activeSessionCount = %d, want 1", got)
	}
	st := a.restartStatus()
	if st.Active != 1 {
		t.Fatalf("restartStatus.Active = %d, want 1", st.Active)
	}
	activeList, ok := st.Sessions.([]*core.PlaySession)
	if !ok || len(activeList) != 1 || activeList[0].ID != "playing" {
		t.Fatalf("restartStatus.Sessions = %+v, want only playing", st.Sessions)
	}

	// When the only playing stream pauses, restart gate immediately drops to 0 while Activity still shows it Paused.
	p.entries["playing"].Liveness = core.SessionLivenessPaused
	p.entries["playing"].ViewerState = "paused"
	if got := a.activeSessionCount(); got != 0 {
		t.Fatalf("activeSessionCount with only paused streams = %d, want 0", got)
	}
	if got := len(ownerSessionStatuses(owner.Sessions(context.Background()))); got != 5 {
		t.Fatalf("paused streams should remain visible in Activity/Overview, got %d", got)
	}

	delete(p.entries, "playing")
	for _, s := range ownerSessionStatuses(owner.Sessions(context.Background())) {
		if s.ID == "replacement" {
			return
		}
	}
	t.Fatal("replacement should be visible when it is the only remaining source for the TV")
}
