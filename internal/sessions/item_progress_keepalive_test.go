package sessions

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// progressKeepOutput is an HLS output that records the playback states reported
// to it; nothing else on it is used.
type progressKeepOutput struct {
	core.HLSSession
	mu     sync.Mutex
	states []string
}

func (o *progressKeepOutput) PlaybackState(state string) {
	o.mu.Lock()
	o.states = append(o.states, state)
	o.mu.Unlock()
}

type progressKeepTranscoder struct {
	fakeBrokerTranscoder
	mu      sync.Mutex
	asked   []string
	outputs map[string]*progressKeepOutput
}

func (t *progressKeepTranscoder) Session(id string) (core.HLSSession, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.asked = append(t.asked, id)
	if t.outputs[id] == nil {
		t.outputs[id] = &progressKeepOutput{}
	}
	return t.outputs[id], true
}

type progressKeepPlayback struct {
	livenessFakePlayback
	touched []string
}

func (p *progressKeepPlayback) Touch(id string) {
	p.mu.Lock()
	p.touched = append(p.touched, id)
	p.mu.Unlock()
}

// Jellyfin Web reports progress without a PlaySessionId, so it arrives at
// ReportItemProgress. Playing and paused reports there must keep the open
// session's output active as Report does, or a player that buffered ahead
// (or paused) past the idle timeout has its stream closed and its next
// segment request answered 404.
func TestReportItemProgressKeepsOpenSessionActive(t *testing.T) {
	ctx := context.Background()
	p := &progressKeepPlayback{livenessFakePlayback: livenessFakePlayback{
		fakePlayback: fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4},
		active:       map[string]bool{},
		stopped:      map[string]bool{},
	}}
	tr := &progressKeepTranscoder{outputs: map[string]*progressKeepOutput{}}
	active := func(_ context.Context, id int64) (*core.Viewer, error) {
		return &core.Viewer{ID: id, IsOwner: true}, nil
	}
	events := NewEventBus(nil, active)
	defer events.Close()
	b, err := NewBroker(BrokerDeps{SurfacePolicy: testSessionPolicy,
		Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
			return &core.Title{Key: k}, nil
		},
		Playback:     p,
		Transcoder:   tr,
		Progress:     &fakeProgress{},
		ActiveViewer: active,
		CanPlay:      func(*core.Viewer, bool, time.Time) bool { return true },
		BitrateLimit: func(*core.Viewer) int { return 0 },
		OnTimeline:   func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		Events:       events,
	})
	if err != nil {
		t.Fatal(err)
	}
	viewer := &core.Viewer{ID: 1, IsOwner: true}
	dev := core.Device{ID: "jellyfin-web"}
	access := frontend.SessionAccess{Viewer: viewer, Device: dev, Protocol: "jellyfin", Owner: true}
	plan, err := b.Plan(ctx, frontend.PlanRequest{Viewer: viewer, Device: dev, Protocol: "jellyfin", Item: core.MovieKey(42),
		Caps: core.ClientCaps{ClientID: "jellyfin-web"}, Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: true}}})
	if err != nil {
		t.Fatal(err)
	}
	opened, err := b.Open(ctx, frontend.OpenRequest{Viewer: viewer, Device: dev, Protocol: "jellyfin", PlanID: plan.ID})
	if err != nil {
		t.Fatal(err)
	}
	tr.mu.Lock()
	tr.asked = nil
	tr.mu.Unlock()

	for _, state := range []string{"playing", "paused"} {
		if err := b.ReportItemProgress(ctx, access, core.MovieKey(42), frontend.Timeline{Position: time.Minute, Duration: time.Hour, State: state}); err != nil {
			t.Fatal(err)
		}
	}
	out := tr.outputs[opened.ID]
	if out == nil {
		t.Fatalf("the open session's output was never told about the reports (asked %v)", tr.asked)
	}
	if len(out.states) != 2 || out.states[0] != "playing" || out.states[1] != "paused" {
		t.Fatalf("output states = %v, want [playing paused]", out.states)
	}
	if len(p.touched) < 2 {
		t.Fatalf("playback session touched %d times, want 2", len(p.touched))
	}

	// Another title, or another device, keeps nothing alive.
	tr.mu.Lock()
	tr.asked = nil
	tr.mu.Unlock()
	if err := b.ReportItemProgress(ctx, access, core.MovieKey(43), frontend.Timeline{Position: time.Minute, Duration: time.Hour, State: "playing"}); err != nil {
		t.Fatal(err)
	}
	other := frontend.SessionAccess{Viewer: viewer, Device: core.Device{ID: "phone"}, Protocol: "jellyfin", Owner: true}
	if err := b.ReportItemProgress(ctx, other, core.MovieKey(42), frontend.Timeline{Position: time.Minute, Duration: time.Hour, State: "playing"}); err != nil {
		t.Fatal(err)
	}
	if len(tr.asked) != 0 {
		t.Fatalf("an unrelated report touched outputs %v", tr.asked)
	}
}

// Jellyfin Desktop reports progress without a PlaySessionId too. Its
// playing report must start the automatic subtitle work, as a report that
// names the session does, or a viewer who wants English subtitles gets none.
func TestReportItemProgressStartsAutomaticSubtitles(t *testing.T) {
	ctx := context.Background()
	p := &timelinePlayback{progressKeepPlayback: &progressKeepPlayback{livenessFakePlayback: livenessFakePlayback{
		fakePlayback: fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4},
		active:       map[string]bool{},
		stopped:      map[string]bool{},
	}}}
	tr := &progressKeepTranscoder{outputs: map[string]*progressKeepOutput{}}
	active := func(_ context.Context, id int64) (*core.Viewer, error) {
		return &core.Viewer{ID: id, IsOwner: true}, nil
	}
	events := NewEventBus(nil, active)
	defer events.Close()
	started := make(chan PlayingSubtitleSession, 4)
	b, err := NewBroker(BrokerDeps{SurfacePolicy: testSessionPolicy,
		Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
			return &core.Title{Key: k}, nil
		},
		Playback:     p,
		Transcoder:   tr,
		Progress:     &fakeProgress{},
		ActiveViewer: active,
		CanPlay:      func(*core.Viewer, bool, time.Time) bool { return true },
		BitrateLimit: func(*core.Viewer) int { return 0 },
		OnTimeline:   func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		OnActualPlaying: func(_ context.Context, _ *Broker, s PlayingSubtitleSession) {
			started <- s
		},
		Events: events,
	})
	if err != nil {
		t.Fatal(err)
	}
	viewer := &core.Viewer{ID: 1, IsOwner: true}
	dev := core.Device{ID: "jellyfin-desktop"}
	access := frontend.SessionAccess{Viewer: viewer, Device: dev, Protocol: "jellyfin", Owner: true}
	plan, err := b.Plan(ctx, frontend.PlanRequest{Viewer: viewer, Device: dev, Protocol: "jellyfin", Item: core.MovieKey(42),
		Caps: core.ClientCaps{ClientID: "jellyfin-desktop"}, Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: true}}})
	if err != nil {
		t.Fatal(err)
	}
	opened, err := b.Open(ctx, frontend.OpenRequest{Viewer: viewer, Device: dev, Protocol: "jellyfin", PlanID: plan.ID})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close(ctx) })
	const replacedID = "replaced-session"
	b.mu.Lock()
	live := b.sessions[opened.ID]
	previousHandle := "e1000000-0000-4000-8000-000000000001"
	live.versionHandle = "e1000000-0000-4000-8000-000000000002"
	b.owners.BindFor("broker", viewer.ID, live.clientID, live.public.Item, replacedID, "old-source", true, time.Now())
	b.owners.BindFor("broker", viewer.ID, live.clientID, live.public.Item, live.playbackID, live.playID, true, time.Now())
	b.mu.Unlock()
	p.mu.Lock()
	for _, ps := range p.sessions {
		ps.Source = &revisionSource{Reader: bytes.NewReader(nil), id: "release-1", name: "movie.mp4", size: 1 << 30}
	}
	p.mu.Unlock()
	report := func(playbackID, handle string, defaultSource bool) {
		t.Helper()
		if err := b.ReportItemProgress(ctx, access, core.MovieKey(42), frontend.Timeline{
			Position: time.Minute, Duration: time.Hour, State: "playing",
			PlaybackID: playbackID, MediaSourceHandle: handle, DefaultSource: defaultSource,
		}); err != nil {
			t.Fatal(err)
		}
	}
	assertNoWork := func() {
		t.Helper()
		b.mu.Lock()
		epoch := b.sessions[opened.ID].autoSubtitleEpoch
		b.mu.Unlock()
		if epoch != 0 {
			t.Fatal("automatic subtitle work queued without a report for the current started source")
		}
	}
	report("", "", false)
	assertNoWork()
	if _, err := b.StartStream(ctx, access, opened.ID, frontend.StreamRequest{Format: frontend.StreamDirect}); err != nil {
		t.Fatal(err)
	}
	report(replacedID, "", false)
	assertNoWork()
	report("", previousHandle, false)
	assertNoWork()
	report("", "", true)
	assertNoWork()
	if err := b.ReportItemProgress(ctx, access, core.MovieKey(42), frontend.Timeline{Position: time.Minute, Duration: time.Hour, State: "playing"}); err != nil {
		t.Fatal(err)
	}
	select {
	case s := <-started:
		if s.ID != opened.ID || s.Item != core.MovieKey(42) {
			t.Fatalf("automatic subtitles started for %s/%v, want %s/42", s.ID, s.Item, opened.ID)
		}
	case <-time.After(5 * time.Second):
		_, cerr := b.CurrentSubtitleSession(ctx, access, opened.ID)
		b.mu.Lock()
		cur := b.sessions[opened.ID]
		var diag string
		if cur != nil {
			diag = fmt.Sprintf("identity=%v queued=%v epoch=%d running=%d", cur.autoSubtitleIdentity != nil, cur.autoSubtitleQueued, cur.autoSubtitleEpoch, b.autoSubtitleRunning)
		}
		b.mu.Unlock()
		var states []string
		for _, ps := range p.Sessions() {
			states = append(states, ps.ID+":"+ps.ViewerState+":"+core.SourceRevision(ps))
		}
		t.Fatalf("a playing report without a PlaySessionId never started the automatic subtitle work (current: %v; %s; sources %v)", cerr, diag, states)
	}
}

// timelinePlayback records the client's timeline state on its sessions, as
// the playback manager does.
type timelinePlayback struct {
	*progressKeepPlayback
}

func (p *timelinePlayback) PlaybackProgress(user int64, _ string, key core.RatingKey, _ time.Duration, state string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, ps := range p.sessions {
		if ps.UserID == user && ps.Key == key {
			ps.ViewerState = state
		}
	}
}
