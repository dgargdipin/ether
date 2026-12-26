package sessions

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/handles/capability"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPlexBrokerAdoptsSameReleaseAcrossNodes(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	hub := clusterbus.NewHub()
	viewer := &core.Viewer{ID: 7}
	device := core.Device{ID: "living-room"}
	item := core.MovieKey(42)
	caps := core.ClientCaps{ClientID: device.ID, Protocol: "plex"}
	active := func(_ context.Context, id int64) (*core.Viewer, error) {
		return &core.Viewer{ID: id}, nil
	}
	const encoderID = "client-encoder-id"
	const releaseID = "shared-release"
	const revision = "same-file-revision"

	newBroker := func(node, playID string) (*Broker, *fakePlayback) {
		t.Helper()
		// The payload can match on both nodes. Each playback manager owns
		// its own preparation and allocates a local playback session ID.
		source := &core.PlaySession{
			ID: playID, UserID: viewer.ID, ClientID: device.ID, Client: caps, Key: item,
			Source:     fallbackTestSource{releaseID: releaseID, revision: revision},
			Resolution: &core.Resolution{Title: item, Release: core.Release{ID: releaseID}, HealthVerified: true},
			StartedAt:  time.Now(),
			Info: core.MediaInfo{
				Container: "mkv", Duration: time.Hour,
				Streams: []core.StreamInfo{{Type: "video", Codec: "h264"}, {Type: "audio", Codec: "aac"}},
			},
		}
		playback := &fakePlayback{sessions: map[string]*core.PlaySession{playID: source}, limit: 1}
		bus := hub.Node(node)
		events := NewEventBus(bus, active)
		t.Cleanup(events.Close)
		b, err := NewBroker(BrokerDeps{
			SurfacePolicy: testSessionPolicy, DB: db, Cluster: bus, Events: events,
			Playback: playback, Transcoder: remuxBrokerTranscoder{}, Progress: &fakeProgress{}, ActiveViewer: active,
			CanPlay:      func(*core.Viewer, bool, time.Time) bool { return true },
			BitrateLimit: func(*core.Viewer) int { return 0 },
			OnTimeline:   func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
			Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
				return &core.Title{Key: k, Type: core.TypeMovie}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { b.Close(ctx) })
		return b, playback
	}
	a, aPlayback := newBroker("decision-node", "decision-play")
	b, bPlayback := newBroker("start-node", "start-play")
	open := func(broker *Broker, playback *fakePlayback, wantPlayID string) frontend.Session {
		t.Helper()
		adapterCtx := WithPlanAdmission(ctx, func(ctx context.Context) (PlanAdmission, error) {
			ps, err := playback.Prepare(ctx, viewer, item, caps)
			return PlanAdmission{Source: ps, Protocol: core.ProtocolHLS}, err
		})
		plan, err := broker.Plan(adapterCtx, frontend.PlanRequest{
			Viewer: viewer, Device: device, Protocol: "plex", Item: item, Caps: caps,
			Intent: frontend.PlayIntent{
				ClientSessionID: encoderID, PlaybackID: "player",
				Options: core.DecideOptions{DirectStream: true},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if plan.ETag != revision {
			t.Fatalf("plan source revision = %q, want %q", plan.ETag, revision)
		}
		req := frontend.OpenRequest{Viewer: viewer, Device: device, Protocol: "plex", PlanID: plan.ID}
		opened, err := broker.Open(adapterCtx, req)
		if err != nil {
			t.Fatalf("open with source %s: %v", wantPlayID, err)
		}
		if id, ok := broker.PlexSessionSource(opened.ID); opened.ID != encoderID || !ok || id != wantPlayID {
			t.Fatalf("encoder = %q, source = %q (found %t), want %q and %q", opened.ID, id, ok, encoderID, wantPlayID)
		}
		if _, err := broker.Open(adapterCtx, req); !errors.Is(err, core.ErrUnauthorized) {
			t.Fatalf("consumed plan replay = %v, want unauthorized", err)
		}
		return opened
	}
	row := func(wantNode string) int64 {
		t.Helper()
		var node string
		var key int64
		if err := db.QueryRowContext(ctx, `SELECT node_id, session_key FROM plex_sessions WHERE id=? AND active=1`, encoderID).Scan(&node, &key); err != nil || node != wantNode {
			t.Fatalf("active row owner = %q, want %q (error %v)", node, wantNode, err)
		}
		return key
	}
	claims := func(want int) {
		t.Helper()
		var count int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM capability_claims WHERE namespace=? AND purpose=?`,
			brokerTransferNamespace, capability.RetirementOwnerClaim).Scan(&count); err != nil || count != want {
			t.Fatalf("retirement claims = %d, want %d (error %v)", count, want, err)
		}
	}

	decision := open(a, aPlayback, "decision-play")
	key := row("decision-node")
	if repeated := open(a, aPlayback, "decision-play"); repeated.MediaPath != decision.MediaPath {
		t.Fatal("a second local plan replaced the existing grant")
	}
	claims(1)

	start := open(b, bPlayback, "start-play")
	if start.MediaPath == decision.MediaPath {
		t.Fatal("the new broker reused the other broker's media grant")
	}
	if got := row("start-node"); got != key {
		t.Fatalf("peer adoption changed session key from %d to %d", key, got)
	}
	a.Close(ctx)
	if _, ok := aPlayback.Session("decision-play"); ok {
		t.Fatal("former broker left its source open")
	}
	row("start-node")
	claims(1)
	if _, ok := bPlayback.Session("start-play"); !ok {
		t.Fatal("former broker retired the adopted source")
	}

	access := frontend.SessionAccess{Viewer: viewer, Device: device, Protocol: "plex"}
	if err := b.Stop(ctx, access, encoderID); err != nil {
		t.Fatal(err)
	}
	if _, ok := bPlayback.Session("start-play"); ok {
		t.Fatal("Stop left the adopted source open")
	}
	if owned, err := b.cluster.store.ownsExternal(ctx, encoderID); err != nil || owned {
		t.Fatalf("stopped row still active = %t (error %v)", owned, err)
	}
	claims(0)
}
