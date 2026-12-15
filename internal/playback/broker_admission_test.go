package playback

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/sessions"
)

func TestLegacyPlexAndBrokerShareAdmission(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configure harnessOpt
	}{
		{"server", func(h *harness, _ *Options) { h.cfg.Server.MaxStreams = 1 }},
		{"viewer", func(h *harness, _ *Options) { h.cfg.Server.DefaultStreamLimit = 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			h := newHarness(t, []*fakeRelease{mkv("A", 10000, time.Minute)}, []string{"A"}, tc.configure)
			active := func(_ context.Context, id int64) (*core.Viewer, error) {
				if id == friend.ID {
					v := *friend
					return &v, nil
				}
				if id == owner.ID {
					v := *owner
					return &v, nil
				}
				return nil, core.ErrUnauthorized
			}
			events := sessions.NewEventBus(nil, active)
			defer events.Close()
			b, err := sessions.NewBroker(sessions.BrokerDeps{SurfacePolicy: brokerTestPolicy, Lookup: func(ctx context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
				return h.catalog.Get(ctx, k)
			}, Playback: h.m, Transcoder: h.tr, Progress: h.state, ActiveViewer: active, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true }, BitrateLimit: func(*core.Viewer) int { return 0 }, OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {}, Events: events, Now: h.clock.Now})
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close(ctx)
			legacyCaps := defaultCaps("plex-device")
			legacyCaps.Protocol = "plex"
			legacyCaps.AwaitAdmissionIndex = true
			legacyCaps.DeferSourceCodecValidation = true
			legacy, err := h.m.Prepare(ctx, friend, movieKey, legacyCaps)
			if err != nil {
				t.Fatal(err)
			}
			device := core.Device{ID: "jf-device"}
			req := frontend.PlanRequest{Viewer: friend, Device: device, Protocol: "jellyfin", Item: movie2, Caps: defaultCaps("jf-device"), Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: true, DirectStream: true}}}
			if _, err := b.Plan(ctx, req); !errors.Is(err, core.ErrStreamLimit) {
				t.Fatalf("Plex did not consume broker slot: %v", err)
			}
			h.m.Stop(legacy.ID)
			plan, err := b.Plan(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			session, err := b.Open(ctx, frontend.OpenRequest{Viewer: friend, Device: device, Protocol: "jellyfin", PlanID: plan.ID})
			if err != nil {
				t.Fatal(err)
			}
			rows := h.m.Sessions()
			if len(rows) != 1 || rows[0].Client.Protocol != "jellyfin" {
				t.Fatalf("broker activity rows: %+v", rows)
			}
			if _, err := h.m.Prepare(ctx, friend, movie3, defaultCaps("another-plex")); !errors.Is(err, core.ErrStreamLimit) {
				t.Fatalf("broker did not consume Plex slot: %v", err)
			}
			if err := b.Stop(ctx, frontend.SessionAccess{Viewer: friend, Device: device, Protocol: "jellyfin"}, session.ID); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestBrokerScopeCannotShareOrStopCollidingPlexSource(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, []*fakeRelease{mkv("A", 10000, time.Minute)}, []string{"A"})
	caps := defaultCaps("8:jellyfincolliding-device")
	caps.Protocol = "plex"
	caps.AwaitAdmissionIndex = true
	caps.DeferSourceCodecValidation = true
	plex, err := h.m.Prepare(ctx, friend, movieKey, caps)
	if err != nil {
		t.Fatal(err)
	}
	other := caps
	other.Protocol = "jellyfin"
	broker, err := h.m.PrepareSurface(ctx, friend, movieKey, other, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if plex.ID == broker.ID {
		t.Fatal("colliding legacy and broker identities shared a source")
	}
	again, err := h.m.PrepareSurface(ctx, friend, movieKey, other, "", false)
	if err != nil || again.ID != broker.ID {
		t.Fatalf("broker scope did not reuse its source: %v", err)
	}
	h.m.Stop(broker.ID)
	if _, ok := h.m.Session(plex.ID); !ok {
		t.Fatal("stopping broker source stopped Plex")
	}
	if got, ok := h.m.SessionFor(friend.ID, caps.ClientID, movieKey); !ok || got.ID != plex.ID {
		t.Fatal("legacy lookup lost Plex source")
	}
	h.m.Stop(plex.ID)
}

func TestCollidingScopesEachConsumeStreamLimit(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, []*fakeRelease{mkv("A", 10000, time.Minute)}, []string{"A"}, func(h *harness, _ *Options) { h.cfg.Server.MaxStreams = 1 })
	caps := defaultCaps("8:jellyfincolliding-device")
	caps.Protocol = "plex"
	caps.AwaitAdmissionIndex = true
	caps.DeferSourceCodecValidation = true
	plex, err := h.m.Prepare(ctx, friend, movieKey, caps)
	if err != nil {
		t.Fatal(err)
	}
	other := caps
	other.Protocol = "jellyfin"
	if _, err := h.m.PrepareSurface(ctx, friend, movieKey, other, "", false); !errors.Is(err, core.ErrStreamLimit) {
		t.Fatalf("collision bypassed limit: %v", err)
	}
	h.m.Stop(plex.ID)
}

func TestRemoteAdmissionCountsCollidingScopesSeparately(t *testing.T) {
	legacy := identity{userID: 7, clientID: "8:jellyfindevice", key: movieKey}
	broker := legacy
	broker.surface = "jellyfin"
	legacyRow := unitRow{id: "legacy", user: legacy.userID, client: clusterClientID(legacy), kind: unitSession}
	brokerRow := unitRow{id: "broker", user: broker.userID, client: clusterClientID(broker), kind: unitSession}
	if user, total := remoteCounts([]unitRow{legacyRow}, broker); user != 1 || total != 1 {
		t.Fatalf("broker omitted Plex unit: %d %d", user, total)
	}
	if user, total := remoteCounts([]unitRow{brokerRow}, legacy); user != 1 || total != 1 {
		t.Fatalf("Plex omitted broker unit: %d %d", user, total)
	}
	if pendingID("node", legacy) == pendingID("node", broker) {
		t.Fatal("scope reservations collided")
	}
}

func TestSurfacePlansDoNotReplaceOtherPreparedSources(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, []*fakeRelease{mkv("A", 10000, time.Minute), mkv("B", 10000, time.Minute)}, []string{"A", "B"})
	caps := defaultCaps("same-device")
	caps.Protocol = "jellyfin"
	first, err := h.m.PrepareSurface(ctx, friend, movieKey, caps, "A", true)
	if err != nil {
		t.Fatal(err)
	}
	second, err := h.m.PrepareSurface(ctx, friend, movieKey, caps, "B", true)
	if err != nil {
		t.Fatal(err)
	}
	third, err := h.m.PrepareSurface(ctx, friend, movie2, caps, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if first.ID == second.ID || first.ID == third.ID {
		t.Fatal("different plans shared one source")
	}
	for _, id := range []string{first.ID, second.ID, third.ID} {
		if _, ok := h.m.Session(id); !ok {
			t.Fatalf("planning retired source %s", id)
		}
	}
	h.m.Stop(first.ID)
	h.m.Stop(second.ID)
	h.m.Stop(third.ID)
}

func TestPrepareVersionSwitchReusesActiveSource(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, []*fakeRelease{mkv("A", 10000, time.Minute), mkv("B", 10000, time.Minute)}, []string{"A", "B"}, func(h *harness, _ *Options) {
		h.cfg.Server.DefaultStreamLimit = 1
		h.cfg.Server.MaxStreams = 1
	})
	caps := defaultCaps("version-switch")
	caps.Protocol = "vela"
	active, err := h.m.PrepareSurface(ctx, friend, movieKey, caps, "A", true)
	if err != nil || !h.m.MarkSurfaceOpened(active.ID) {
		t.Fatalf("open active source: %v", err)
	}
	auto, err := h.m.PrepareVersionSwitch(ctx, 0, friend, movieKey, caps, "", false, active.ID)
	if err != nil || auto.ID != active.ID || len(h.m.Sessions()) != 1 {
		t.Fatalf("same-release Auto: %+v, %v (sessions=%d)", auto, err, len(h.m.Sessions()))
	}
	other, err := h.m.PrepareVersionSwitch(ctx, 0, friend, movieKey, caps, "B", true, active.ID)
	if err != nil || other.ID == active.ID || other.SourceReleaseID() != "B" {
		t.Fatalf("different release: %+v, %v", other, err)
	}

	// A retry may know more about the release after a search refresh.
	retryCtx := core.WithExactReleaseChoice(ctx, other.Resolution.Release)
	for range 3 {
		retry, err := h.m.PrepareVersionSwitch(retryCtx, 0, friend, movieKey, caps, "B", true, active.ID)
		if err != nil || retry.ID != other.ID || h.m.SessionActive(other.ID) || len(h.m.ActivitySessions()) != 2 {
			t.Fatalf("retry opened another source or held capacity: %+v, %v", retry, err)
		}
	}
	release, err := h.m.ReserveVersionSwitch(ctx, other.ID, active.ID)
	if err != nil {
		t.Fatalf("reserve handover at the stream limit: %v", err)
	}
	defer release()
	if !h.m.MarkSurfaceOpened(other.ID) || !h.m.SessionActive(other.ID) {
		t.Fatal("admitted switch did not become active")
	}
}

// A playback request without a selected version must resolve the real source;
// an estimate is only suitable for browse and cannot describe its bytes.
func TestColdHandlelessBrokerPlaybackUsesOpenedSource(t *testing.T) {
	ctx := context.Background()
	release := &fakeRelease{ID: "cold", Name: "cold.mp4", Size: 15360, Duration: time.Minute}
	h := newHarness(t, []*fakeRelease{release}, []string{"cold"})
	active := func(_ context.Context, id int64) (*core.Viewer, error) {
		if id != friend.ID {
			return nil, core.ErrUnauthorized
		}
		v := *friend
		return &v, nil
	}
	events := sessions.NewEventBus(nil, active)
	defer events.Close()
	b, err := sessions.NewBroker(sessions.BrokerDeps{SurfacePolicy: brokerTestPolicy, Lookup: func(ctx context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
		return h.catalog.Get(ctx, k)
	}, Playback: h.m, Transcoder: h.tr, Progress: h.state, ActiveViewer: active, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true }, BitrateLimit: func(*core.Viewer) int { return 0 }, OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {}, Events: events, Now: h.clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(ctx)
	device := core.Device{ID: "cold-device"}
	req := frontend.PlanRequest{Viewer: friend, Device: device, Protocol: "jellyfin", Item: movieKey, Caps: defaultCaps(device.ID), Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: true, DirectStream: true}}}
	if h.engine.openCount() != 0 {
		t.Fatal("fixture must begin cold")
	}
	plan, err := b.Plan(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Estimated || plan.Media.Estimated || plan.Media.Container != "mp4" || plan.Media.Size != release.Size || h.engine.openCount() != 1 {
		t.Fatalf("plan does not describe opened source: %+v opens=%d", plan, h.engine.openCount())
	}
	if !plan.DirectPlay && !plan.DirectStream && !plan.Transcoding {
		t.Fatalf("no playable alternative: %+v", plan)
	}
	session, err := b.Open(ctx, frontend.OpenRequest{Viewer: friend, Device: device, Protocol: req.Protocol, PlanID: plan.ID})
	if err != nil || session.ID == "" {
		t.Fatalf("open: %+v %v", session, err)
	}
	path, err := b.StartStream(ctx, frontend.SessionAccess{Viewer: friend, Device: device, Protocol: req.Protocol}, session.ID, frontend.StreamRequest{Format: frontend.StreamDirect})
	if err != nil || path == "" {
		t.Fatalf("stream: %q %v", path, err)
	}
	if err := b.Stop(ctx, frontend.SessionAccess{Viewer: friend, Device: device, Protocol: req.Protocol}, session.ID); err != nil {
		t.Fatal(err)
	}
}

func TestWebDAVAdmissionCountsFilesOnOneMount(t *testing.T) {
	testRangeAdmissionCountsFiles(t, "webdav", false)
}

func TestMediaBrowserStaticAdmissionCountsFiles(t *testing.T) {
	testRangeAdmissionCountsFiles(t, "jellyfin", true)
}

func testRangeAdmissionCountsFiles(t *testing.T, protocol core.Protocol, staticRead bool) {
	t.Helper()
	for _, limit := range []struct {
		name string
		set  func(*harness, *Options)
	}{
		{"viewer", func(h *harness, _ *Options) { h.cfg.Server.DefaultStreamLimit = 2 }},
		{"server", func(h *harness, _ *Options) { h.cfg.Server.MaxStreams = 2 }},
	} {
		t.Run(limit.name, func(t *testing.T) {
			ctx := context.Background()
			h := newHarness(t, []*fakeRelease{mkv("A", 10000, time.Minute)}, []string{"A"}, limit.set)
			caps := defaultCaps("mount")
			caps.Protocol, caps.StaticRead = protocol, staticRead
			first, err := h.m.PrepareSurface(ctx, friend, movieKey, caps, "", false)
			if err != nil {
				t.Fatal(err)
			}
			if !h.m.MarkSurfaceOpened(first.ID) {
				t.Fatal("first source did not open")
			}
			// A second file still resolving already holds its own slot.
			pending := h.m.prepareIdentity(friend.ID, movie2, caps, "", false, true)
			if err := h.m.reserve(ctx, friend, caps, pending); err != nil {
				t.Fatal(err)
			}
			if _, err := h.m.PrepareSurface(ctx, friend, movie3, caps, "", false); !errors.Is(err, core.ErrStreamLimit) {
				t.Fatalf("pending file did not consume a slot: %v", err)
			}
			h.m.mu.Lock()
			h.m.unreserveLocked(pending)
			h.m.mu.Unlock()
			second, err := h.m.PrepareSurface(ctx, friend, movie2, caps, "", false)
			if err != nil {
				t.Fatal(err)
			}
			if !h.m.MarkSurfaceOpened(second.ID) {
				t.Fatal("second source did not open")
			}
			if _, err := h.m.PrepareSurface(ctx, friend, movie3, caps, "", false); !errors.Is(err, core.ErrStreamLimit) {
				t.Fatalf("open file did not consume a slot: %v", err)
			}
			again, err := h.m.PrepareSurface(ctx, friend, movieKey, caps, "", false)
			if err != nil || again.ID != first.ID {
				t.Fatalf("same file did not reuse its slot at the limit: %v", err)
			}
			h.m.Stop(second.ID)
			if _, err := h.m.PrepareSurface(ctx, friend, movie3, caps, "", false); err != nil {
				t.Fatalf("closing a file did not release its slot: %v", err)
			}
		})
	}
}

func TestRemoteWebDAVMountKeepsAllFileSlots(t *testing.T) {
	mount := identity{userID: 7, surface: "webdav", clientID: "mount", key: movieKey}
	rows := []unitRow{
		{id: "file-a", user: mount.userID, client: clusterClientID(mount), kind: unitSession},
		{id: "file-b", user: mount.userID, client: clusterClientID(mount), kind: unitPending},
	}
	if user, total := remoteCounts(rows, mount); user != 2 || total != 2 {
		t.Fatalf("remote WebDAV mount counted %d viewer slots and %d server slots", user, total)
	}
}

func TestRemoteStaticReadsCountAlongsidePlayer(t *testing.T) {
	player := identity{userID: 7, surface: "jellyfin", clientID: "device", key: movieKey}
	raw := player
	raw.staticRead = true
	rows := []unitRow{
		{id: "player", user: player.userID, client: clusterClientID(player), kind: unitSession},
		{id: "file", user: raw.userID, client: clusterClientID(raw), kind: unitSession},
	}
	if user, total := remoteCounts(rows, raw); user != 2 || total != 2 {
		t.Fatalf("raw read saw %d viewer slots and %d server slots", user, total)
	}
	if user, total := remoteCounts(rows, player); user != 0 || total != 0 {
		t.Fatalf("handoff should replace both remote slots, saw %d viewer and %d server slots", user, total)
	}
}
