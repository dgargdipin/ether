package sessions

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type fallbackTestSource struct {
	releaseID string
	revision  string
}

func (s fallbackTestSource) ReadAt([]byte, int64) (int, error) { return 0, io.EOF }
func (s fallbackTestSource) Size() int64                       { return 1024 }
func (s fallbackTestSource) Name() string                      { return "Movie.2025.1080p.mkv" }
func (s fallbackTestSource) ReleaseID() string                 { return s.releaseID }
func (s fallbackTestSource) Close() error                      { return nil }
func (s fallbackTestSource) SourceRevision() string            { return s.revision }

// fakeFallbackDistributed models clusterplayback.Runtime's DistributedHLS +
// distributedLocalFallback contract, including post-reserve failures where
// Allocated(id) remains true (fence still retiring in DB) while
// OwnsPublicSession(id) flips false after AbandonForLocalFallback(id).
type fakeFallbackDistributed struct {
	mu           sync.Mutex
	supports     bool
	checkErr     error
	startErr     error
	returnNil    bool
	reserveOnErr bool // simulate post-reserve ErrPending where DB fence stays allocated

	allocated    map[string]bool
	abandoned    map[string]bool
	abandonedIDs []string
	stoppedIDs   []string
	startCalls   int
	checkCalls   int
}

func newFakeFallbackDistributed() *fakeFallbackDistributed {
	return &fakeFallbackDistributed{
		supports:  true,
		allocated: map[string]bool{},
		abandoned: map[string]bool{},
	}
}

func (d *fakeFallbackDistributed) Supports(core.HLSRequest) bool { return d.supports }

func (d *fakeFallbackDistributed) CheckDistributedHLSSource(int64, string, string, core.HLSRequest) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.checkCalls++
	return d.checkErr
}

func (d *fakeFallbackDistributed) Allocated(id string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.allocated[id]
}

func (d *fakeFallbackDistributed) OwnsPublicSession(id string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.abandoned[id] {
		return false
	}
	return d.allocated[id]
}

func (d *fakeFallbackDistributed) AbandonForLocalFallback(id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.abandoned[id] = true
	d.abandonedIDs = append(d.abandonedIDs, id)
}

func (d *fakeFallbackDistributed) StartDistributedHLS(_ context.Context, _ int64, _, _ string, q core.HLSRequest) (core.HLSSession, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.startCalls++
	if d.reserveOnErr {
		d.allocated[q.SessionID] = true
	}
	if d.returnNil {
		return nil, nil
	}
	return nil, d.startErr
}

func (d *fakeFallbackDistributed) Session(id string) (core.HLSSession, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.abandoned[id] || !d.allocated[id] {
		return nil, false
	}
	return nil, false
}

func (d *fakeFallbackDistributed) Stop(id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stoppedIDs = append(d.stoppedIDs, id)
	delete(d.allocated, id)
}

// specialistStubTranscoder mirrors clusterplayback.Runtime.DecisionTranscoder():
// non-nil for planning decisions, but cannot start local HLS encoders.
type specialistStubTranscoder struct {
	startCalls int
}

func (specialistStubTranscoder) Probe(context.Context, string) (*core.MediaInfo, error) {
	return nil, core.ErrNotAvailable
}
func (specialistStubTranscoder) Decide(_ core.MediaInfo, _ core.ClientCaps, opts core.DecideOptions) core.Decision {
	if opts.DirectPlay {
		return core.Decision{Kind: core.DecisionDirectPlay, Container: "mp4", VideoCopy: true, AudioCopy: true}
	}
	return core.Decision{Kind: core.DecisionRemux, Container: "mpegts", VideoCopy: true, AudioCopy: true}
}
func (s *specialistStubTranscoder) StartHLS(context.Context, core.HLSRequest) (core.HLSSession, error) {
	s.startCalls++
	return nil, core.ErrNotAvailable
}
func (specialistStubTranscoder) Session(string) (core.HLSSession, bool) { return nil, false }
func (specialistStubTranscoder) Stop(string)                            {}
func (specialistStubTranscoder) HWAccel() core.HWAccel                  { return core.HWAccel{} }
func (specialistStubTranscoder) CanTranscodeLocally() bool              { return false }

func newFallbackTestBroker(t *testing.T, tc core.Transcoder, remote DistributedHLS, pb core.Playback) *Broker {
	t.Helper()
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	bus := NewEventBus(nil, active)
	t.Cleanup(bus.Close)
	broker, err := NewBroker(BrokerDeps{
		SurfacePolicy:  testSessionPolicy,
		Playback:       pb,
		Transcoder:     tc,
		DistributedHLS: remote,
		Progress:       &fakeProgress{},
		ActiveViewer:   active,
		Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
			return &core.Title{Key: k}, nil
		},
		CanPlay:      func(*core.Viewer, bool, time.Time) bool { return true },
		BitrateLimit: func(*core.Viewer) int { return 0 },
		OnTimeline:   func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		Events:       bus,
	})
	if err != nil {
		t.Fatal(err)
	}
	return broker
}

func TestStartStreamDistributedFallbackFullServer(t *testing.T) {
	errNoTarget := errors.New("no eligible remote target")
	errCapacity := errors.New("worker capacity full")
	errUnavailable := errors.New("target unavailable")
	errUnsupported := errors.New("worker unsupported")
	errDenied := errors.New("remote admission denied")
	errPending := errors.New("remote start pending")
	errSourceCheck := errors.New("remote source check failed")

	cases := []struct {
		name          string
		checkErr      error
		startErr      error
		returnNil     bool
		reserveOnErr  bool
		wantAbandoned bool
	}{
		{name: "no eligible target", startErr: errNoTarget, wantAbandoned: true},
		{name: "worker capacity full", startErr: errCapacity, wantAbandoned: true},
		{name: "target unavailable", startErr: errUnavailable, wantAbandoned: true},
		{name: "unsupported by worker", startErr: errUnsupported, wantAbandoned: true},
		{name: "denied", startErr: errDenied, wantAbandoned: true},
		{name: "post-reserve pending", startErr: errPending, reserveOnErr: true, wantAbandoned: true},
		{name: "nil remote session", returnNil: true, wantAbandoned: true},
		{name: "source check error", checkErr: errSourceCheck, wantAbandoned: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			pb := &leasePlayback{fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4}}
			local := &leaseRecordingTranscoder{fakeMediaTranscoder: &fakeMediaTranscoder{sessions: map[string]*fakeMediaSession{}}}
			remote := newFakeFallbackDistributed()
			remote.checkErr = tc.checkErr
			remote.startErr = tc.startErr
			remote.returnNil = tc.returnNil
			remote.reserveOnErr = tc.reserveOnErr

			broker := newFallbackTestBroker(t, local, remote, pb)
			viewer := &core.Viewer{ID: 7}
			dev := core.Device{ID: "apple-tv"}
			plan, err := broker.Plan(ctx, frontend.PlanRequest{
				Viewer: viewer, Device: dev, Protocol: "jellyfin", Item: core.MovieKey(10),
				Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: true, DirectStream: true}},
			})
			if err != nil {
				t.Fatalf("Plan: %v", err)
			}
			sess, err := broker.Open(ctx, frontend.OpenRequest{Viewer: viewer, Device: dev, Protocol: "jellyfin", PlanID: plan.ID})
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			// Ensure source has a non-empty revision so distributed path is attempted.
			for _, ps := range pb.sessions {
				ps.Source = fallbackTestSource{releaseID: "rel-1", revision: "rev-1"}
			}

			access := frontend.SessionAccess{Viewer: viewer, Device: dev, Protocol: "jellyfin"}
			mediaPath, err := broker.StartStream(ctx, access, sess.ID, frontend.StreamRequest{Format: frontend.StreamHLS})
			if err != nil {
				t.Fatalf("StartStream should have fallen back locally, got error: %v", err)
			}
			if !strings.HasSuffix(mediaPath, "/master.m3u8") {
				t.Fatalf("unexpected mediaPath %q", mediaPath)
			}
			if _, ok := local.sessions[sess.ID]; !ok {
				t.Fatalf("expected local transcoder to own session %q", sess.ID)
			}
			if local.last.InputLease == nil {
				t.Fatal("expected local fallback start to mint an EncoderInputLease")
			}
			if tc.wantAbandoned {
				if len(remote.abandonedIDs) != 1 || remote.abandonedIDs[0] != sess.ID {
					t.Fatalf("expected AbandonForLocalFallback(%q), got %v", sess.ID, remote.abandonedIDs)
				}
			} else if len(remote.abandonedIDs) != 0 {
				t.Fatalf("unexpected AbandonForLocalFallback calls: %v", remote.abandonedIDs)
			}
			if tc.reserveOnErr && !remote.Allocated(sess.ID) {
				t.Fatal("expected post-reserve Allocated(id) to remain true while fence retires")
			}
			if remote.OwnsPublicSession(sess.ID) {
				t.Fatal("expected OwnsPublicSession(id) to be false after local fallback")
			}

			// Verify media delivery routes cleanly to the local transcoder.
			base := strings.TrimSuffix(mediaPath, "master.m3u8") + "base/"
			w := httptest.NewRecorder()
			broker.ServeMedia(w, httptest.NewRequest(http.MethodGet, base+"00000.ts", nil))
			if w.Code != http.StatusOK || w.Body.String() != "segment-0" {
				t.Fatalf("segment serve after local fallback: code=%d body=%q", w.Code, w.Body.String())
			}

			// Stopping the session stops the local transcoder without trying to stop an unowned remote session.
			if err := broker.Stop(ctx, access, sess.ID); err != nil {
				t.Fatalf("Stop: %v", err)
			}
			if _, ok := local.sessions[sess.ID]; ok {
				t.Fatal("expected local session to be stopped")
			}
			if len(remote.stoppedIDs) != 0 {
				t.Fatalf("expected no remote Stop after AbandonForLocalFallback, got %v", remote.stoppedIDs)
			}
		})
	}
}

func TestStartStreamDistributedFallbackCanceledContextDoesNotFallBack(t *testing.T) {
	ctx := context.Background()
	pb := &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4}
	local := &fakeMediaTranscoder{sessions: map[string]*fakeMediaSession{}}
	remote := newFakeFallbackDistributed()
	remote.startErr = errors.New("worker unreachable")

	broker := newFallbackTestBroker(t, local, remote, pb)
	viewer := &core.Viewer{ID: 7}
	dev := core.Device{ID: "apple-tv"}
	plan, err := broker.Plan(ctx, frontend.PlanRequest{
		Viewer: viewer, Device: dev, Protocol: "jellyfin", Item: core.MovieKey(11),
		Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: true, DirectStream: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	sess, err := broker.Open(ctx, frontend.OpenRequest{Viewer: viewer, Device: dev, Protocol: "jellyfin", PlanID: plan.ID})
	if err != nil {
		t.Fatal(err)
	}

	// Cancel context during remote.StartDistributedHLS to ensure canceled caller does not trigger local fallback.
	reqCtx, cancel := context.WithCancel(ctx)
	cancelRemote := &cancelOnStartDistributed{
		fakeFallbackDistributed: remote,
		onStart:                 cancel,
	}
	broker.deps.DistributedHLS = cancelRemote

	access := frontend.SessionAccess{Viewer: viewer, Device: dev, Protocol: "jellyfin"}
	if _, err := broker.StartStream(reqCtx, access, sess.ID, frontend.StreamRequest{Format: frontend.StreamHLS}); err == nil {
		t.Fatal("expected canceled StartStream to fail instead of falling back locally")
	}
	if len(local.sessions) != 0 {
		t.Fatalf("expected no local session on canceled context, got %d", len(local.sessions))
	}
	if len(remote.abandonedIDs) != 0 {
		t.Fatalf("expected no AbandonForLocalFallback on canceled context, got %v", remote.abandonedIDs)
	}
}

type cancelOnStartDistributed struct {
	*fakeFallbackDistributed
	onStart func()
}

func (c *cancelOnStartDistributed) StartDistributedHLS(ctx context.Context, viewerID int64, playID, rev string, q core.HLSRequest) (core.HLSSession, error) {
	if c.onStart != nil {
		c.onStart()
	}
	return c.fakeFallbackDistributed.StartDistributedHLS(ctx, viewerID, playID, rev, q)
}

func TestStartStreamDistributedFallbackSpecialistStubNoFallback(t *testing.T) {
	ctx := context.Background()
	pb := &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4}
	stub := &specialistStubTranscoder{}
	errRemote := errors.New("no eligible remote worker")
	remote := newFakeFallbackDistributed()
	remote.startErr = errRemote

	broker := newFallbackTestBroker(t, stub, remote, pb)
	viewer := &core.Viewer{ID: 3}
	dev := core.Device{ID: "tv"}
	plan, err := broker.Plan(ctx, frontend.PlanRequest{
		Viewer: viewer, Device: dev, Protocol: "jellyfin", Item: core.MovieKey(12),
		Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: true, DirectStream: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	sess, err := broker.Open(ctx, frontend.OpenRequest{Viewer: viewer, Device: dev, Protocol: "jellyfin", PlanID: plan.ID})
	if err != nil {
		t.Fatal(err)
	}
	access := frontend.SessionAccess{Viewer: viewer, Device: dev, Protocol: "jellyfin"}
	_, err = broker.StartStream(ctx, access, sess.ID, frontend.StreamRequest{Format: frontend.StreamHLS})
	if !errors.Is(err, errRemote) {
		t.Fatalf("specialist server must preserve distributed error %v, got %v", errRemote, err)
	}
	if stub.startCalls != 0 {
		t.Fatalf("specialist decision stub must not be asked to StartHLS, got %d calls", stub.startCalls)
	}
	if len(remote.abandonedIDs) != 0 {
		t.Fatalf("specialist server must not call AbandonForLocalFallback, got %v", remote.abandonedIDs)
	}
}

func openPlexFallbackFixture(t *testing.T, broker *Broker, pb *leasePlayback, viewer *core.Viewer, publicID, revision string) *core.PlaySession {
	t.Helper()
	ctx := context.Background()
	ps, err := pb.Prepare(ctx, viewer, core.MovieKey(21), core.ClientCaps{ClientID: "plex-tv"})
	if err != nil {
		t.Fatal(err)
	}
	ps.Source = fallbackTestSource{releaseID: "rel-plex", revision: revision}
	adapterCtx := WithPlanAdmission(ctx, func(context.Context) (PlanAdmission, error) {
		return PlanAdmission{
			Source:  ps,
			Media:   ps.Info,
			Caps:    core.ClientCaps{ClientID: "plex-tv"},
			Options: core.DecideOptions{DirectPlay: true, DirectStream: true},
		}, nil
	})
	dev := core.Device{ID: "plex-tv"}
	plan, err := broker.Plan(adapterCtx, frontend.PlanRequest{
		Viewer: viewer, Device: dev, Protocol: "plex", Item: core.MovieKey(21),
		Caps:   core.ClientCaps{ClientID: "plex-tv"},
		Intent: frontend.PlayIntent{ClientSessionID: publicID, Options: core.DecideOptions{DirectPlay: true, DirectStream: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := broker.Open(adapterCtx, frontend.OpenRequest{Viewer: viewer, Device: dev, Protocol: "plex", PlanID: plan.ID}); err != nil {
		t.Fatal(err)
	}
	return ps
}

func TestStartSegmentedHLSPlexDistributedFallbackFullServer(t *testing.T) {
	errPending := errors.New("remote start pending")
	errNoWorker := errors.New("no remote worker")

	cases := []struct {
		name          string
		revision      string
		startErr      error
		returnNil     bool
		reserveOnErr  bool
		wantAbandoned bool
	}{
		{name: "empty source revision", revision: "", wantAbandoned: false},
		{name: "remote start error", revision: "rev-1", startErr: errNoWorker, wantAbandoned: true},
		{name: "post-reserve pending error", revision: "rev-1", startErr: errPending, reserveOnErr: true, wantAbandoned: true},
		{name: "nil remote session", revision: "rev-1", returnNil: true, wantAbandoned: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			pb := &leasePlayback{fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4}}
			local := &leaseRecordingTranscoder{fakeMediaTranscoder: &fakeMediaTranscoder{sessions: map[string]*fakeMediaSession{}}}
			remote := newFakeFallbackDistributed()
			remote.startErr = tc.startErr
			remote.returnNil = tc.returnNil
			remote.reserveOnErr = tc.reserveOnErr

			broker := newFallbackTestBroker(t, local, remote, pb)
			viewer := &core.Viewer{ID: 4}
			publicID := "plex-fallback-1"
			ps := openPlexFallbackFixture(t, broker, pb, viewer, publicID, tc.revision)

			q := core.HLSRequest{
				SessionID: publicID,
				ReleaseID: ps.SourceReleaseID(),
				Info:      ps.Info,
				Decision:  core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true, Container: "mpegts"},
			}
			hs, err := broker.StartSegmentedHLS(ctx, viewer, ps.ID, publicID, q)
			if err != nil || hs == nil {
				t.Fatalf("StartSegmentedHLS should fall back locally: hs=%v err=%v", hs, err)
			}
			if local.last.InputLease == nil {
				t.Fatal("Plex local fallback must mint EncoderInputLease")
			}
			if tc.wantAbandoned {
				if len(remote.abandonedIDs) != 1 || remote.abandonedIDs[0] != publicID {
					t.Fatalf("expected AbandonForLocalFallback(%q), got %v", publicID, remote.abandonedIDs)
				}
			} else if len(remote.abandonedIDs) != 0 {
				t.Fatalf("unexpected AbandonForLocalFallback calls: %v", remote.abandonedIDs)
			}
			if broker.PlexHLSDistributed(publicID) {
				t.Fatal("PlexHLSDistributed must be false after local fallback")
			}
			got, ok := broker.SegmentedHLSSession(publicID)
			if !ok || got != hs {
				t.Fatalf("SegmentedHLSSession must resolve local session: ok=%v got=%v want=%v", ok, got, hs)
			}
			broker.StopSegmentedHLS(publicID)
			if _, ok := local.sessions[publicID]; ok {
				t.Fatal("StopSegmentedHLS must stop local fallback session")
			}
			if len(remote.stoppedIDs) != 0 {
				t.Fatalf("StopSegmentedHLS must not call remote.Stop on abandoned session, got %v", remote.stoppedIDs)
			}
		})
	}
}

func TestStartSegmentedHLSPlexDistributedFallbackSpecialistNoFallback(t *testing.T) {
	errNoWorker := errors.New("no eligible remote target")

	for _, kind := range []string{"nil-transcoder", "decision-stub"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			pb := &leasePlayback{fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4}}
			var tc core.Transcoder
			var stub *specialistStubTranscoder
			if kind == "decision-stub" {
				stub = &specialistStubTranscoder{}
				tc = stub
			}
			remote := newFakeFallbackDistributed()
			remote.startErr = errNoWorker

			broker := newFallbackTestBroker(t, tc, remote, pb)
			viewer := &core.Viewer{ID: 5}
			publicID := "plex-spec-1"
			ps := openPlexFallbackFixture(t, broker, pb, viewer, publicID, "rev-spec")

			q := core.HLSRequest{
				SessionID: publicID,
				ReleaseID: ps.SourceReleaseID(),
				Info:      ps.Info,
				Decision:  core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true, Container: "mpegts"},
			}
			hs, err := broker.StartSegmentedHLS(ctx, viewer, ps.ID, publicID, q)
			if !errors.Is(err, errNoWorker) || hs != nil {
				t.Fatalf("specialist StartSegmentedHLS must return remote error %v, got hs=%v err=%v", errNoWorker, hs, err)
			}
			if len(remote.abandonedIDs) != 0 {
				t.Fatalf("specialist must not abandon remote ownership, got %v", remote.abandonedIDs)
			}
			if stub != nil && stub.startCalls != 0 {
				t.Fatalf("specialist decision stub must not be asked to StartHLS, got %d", stub.startCalls)
			}

			// Empty source revision on specialist server still returns ErrSourceChanged without fallback.
			ps.Source = fallbackTestSource{releaseID: "rel-plex", revision: ""}
			if _, err := broker.StartSegmentedHLS(ctx, viewer, ps.ID, publicID, q); !errors.Is(err, core.ErrSourceChanged) {
				t.Fatalf("specialist empty revision must return ErrSourceChanged, got %v", err)
			}
		})
	}
}

type deferredLeaseSourcePlayback struct {
	*fakePlayback
	mu          sync.Mutex
	leaseHeld   bool
	retireCalls int
	outcome     *stubSourceRetirement
}

type stubSourceRetirement struct {
	done chan struct{}
	once sync.Once
}

func (r *stubSourceRetirement) Done() <-chan struct{} { return r.done }
func (r *stubSourceRetirement) Err() error            { return nil }
func (r *stubSourceRetirement) close()                { r.once.Do(func() { close(r.done) }) }

func (p *deferredLeaseSourcePlayback) SourceRetirement(string) (core.SourceRetirement, bool) {
	return p.outcome, true
}
func (p *deferredLeaseSourcePlayback) PrepareSurfaceSource(context.Context, *core.User, core.RatingKey, core.ClientCaps, string, bool) (*core.PlaySession, core.SourceRetirement, error) {
	return nil, nil, core.ErrNotAvailable
}
func (p *deferredLeaseSourcePlayback) RetireSource(id string, _ core.SourceRetirement) error {
	p.mu.Lock()
	p.retireCalls++
	held := p.leaseHeld
	p.mu.Unlock()
	if held {
		return core.ErrNotAvailable
	}
	p.Stop(id)
	p.outcome.close()
	return nil
}

type asyncRetireDistributed struct {
	*fakeFallbackDistributed
	encDone chan struct{}
	onStop  func()
}

func (d *asyncRetireDistributed) EncoderRetirement(id string) (core.EncoderRetirement, bool) {
	if !d.OwnsPublicSession(id) {
		return nil, false
	}
	return asyncEncoderToken{done: d.encDone}, true
}

func (d *asyncRetireDistributed) Stop(id string) {
	d.fakeFallbackDistributed.Stop(id)
	if d.onStop != nil {
		d.onStop()
	}
}

type asyncEncoderToken struct {
	done chan struct{}
}

func (t asyncEncoderToken) EncoderDone() <-chan struct{} { return t.done }
func (t asyncEncoderToken) EncoderErr() error {
	select {
	case <-t.done:
		return nil
	default:
		return core.ErrEncoderPending
	}
}

func TestRetireBackendsRetriesSourceAfterEncoderDrain(t *testing.T) {
	ctx := context.Background()
	srcOutcome := &stubSourceRetirement{done: make(chan struct{})}
	pb := &deferredLeaseSourcePlayback{
		fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4},
		leaseHeld:    true,
		outcome:      srcOutcome,
	}
	encDone := make(chan struct{})
	remote := &asyncRetireDistributed{
		fakeFallbackDistributed: newFakeFallbackDistributed(),
		encDone:                 encDone,
		onStop: func() {
			go func() {
				time.Sleep(15 * time.Millisecond)
				pb.mu.Lock()
				pb.leaseHeld = false
				pb.mu.Unlock()
				close(encDone)
			}()
		},
	}
	local := &fakeMediaTranscoder{sessions: map[string]*fakeMediaSession{}}
	broker := newFallbackTestBroker(t, local, remote, pb)

	pb.sessions["play-1"] = &core.PlaySession{ID: "play-1", UserID: 9}
	remote.allocated["sess-1"] = true

	s := &brokerSession{
		public:      frontend.Session{ID: "sess-1", ViewerID: 9},
		playID:      "play-1",
		distributed: true,
	}
	if err := broker.retireBackends(ctx, s, true); err != nil {
		t.Fatalf("retireBackends should defer source retirement while encoder drains, got %v", err)
	}

	select {
	case <-srcOutcome.Done():
	case <-time.After(time.Second):
		t.Fatal("expected deferred RetireSource to run after EncoderDone and stop playback source")
	}
	pb.mu.Lock()
	retireCalls := pb.retireCalls
	_, stillOpen := pb.sessions["play-1"]
	pb.mu.Unlock()
	if retireCalls < 2 {
		t.Fatalf("expected initial ErrNotAvailable plus post-drain retry, got %d RetireSource calls", retireCalls)
	}
	if stillOpen {
		t.Fatal("expected playback session to be stopped after deferred source retirement")
	}
}
