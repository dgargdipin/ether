package clusterplayback

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/nodewire"
	"github.com/braedonsaunders/ether/internal/placement"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/remotetranscode"
)

type fakeLocalFallbackSession struct {
	mu             sync.Mutex
	id             string
	done           chan struct{}
	once           sync.Once
	retired        bool
	closed         bool
	touched        int
	playbackStates []string
	delivered      bool
	lastAccess     time.Time
}

func newFakeLocalFallbackSession(id string) *fakeLocalFallbackSession {
	return &fakeLocalFallbackSession{
		id:         id,
		done:       make(chan struct{}),
		lastAccess: time.Now(),
	}
}

func (s *fakeLocalFallbackSession) ID() string { return s.id }

func (s *fakeLocalFallbackSession) ServePlaylist(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	s.lastAccess = time.Now()
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	_, _ = fmt.Fprintf(w, "#EXTM3U\n#LOCAL-FALLBACK:%s\n00000.ts\n", s.id)
}

func (s *fakeLocalFallbackSession) ServeSegment(w http.ResponseWriter, _ *http.Request, n int) {
	s.mu.Lock()
	s.lastAccess = time.Now()
	s.delivered = true
	s.mu.Unlock()
	w.Header().Set("Content-Type", "video/mp2t")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = fmt.Fprintf(w, "local-seg-%d", n)
}

func (s *fakeLocalFallbackSession) SwapInput(context.Context, string, core.MediaInfo, time.Duration) error {
	return nil
}

func (s *fakeLocalFallbackSession) LastAccess() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastAccess
}

func (s *fakeLocalFallbackSession) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return s.RetireEncoder()
}

func (s *fakeLocalFallbackSession) RetireEncoder() error {
	s.once.Do(func() {
		s.mu.Lock()
		s.retired = true
		s.mu.Unlock()
		close(s.done)
	})
	return nil
}

func (s *fakeLocalFallbackSession) EncoderRetirement() core.EncoderRetirement { return s }
func (s *fakeLocalFallbackSession) EncoderDone() <-chan struct{}              { return s.done }
func (s *fakeLocalFallbackSession) EncoderErr() error {
	select {
	case <-s.done:
		return nil
	default:
		return core.ErrEncoderPending
	}
}

func (s *fakeLocalFallbackSession) Touch() {
	s.mu.Lock()
	s.touched++
	s.lastAccess = time.Now()
	s.mu.Unlock()
}

func (s *fakeLocalFallbackSession) PlaybackState(state string) {
	s.mu.Lock()
	s.playbackStates = append(s.playbackStates, state)
	s.mu.Unlock()
}

func (s *fakeLocalFallbackSession) PlaybackDelivered() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.delivered
}

func (s *fakeLocalFallbackSession) isRetired() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.retired
}

func (s *fakeLocalFallbackSession) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

type fakeLocalRecoveryCall struct {
	playID string
	req    core.HLSRequest
}

type fakeLocalRecovery struct {
	mu           sync.Mutex
	calls        []fakeLocalRecoveryCall
	rejectResume bool
	startErr     error
	sessions     []*fakeLocalFallbackSession
}

func (f *fakeLocalRecovery) StartLocalRecovery(_ context.Context, playID string, q core.HLSRequest) (core.HLSSession, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fakeLocalRecoveryCall{playID: playID, req: cloneAdmissionRequest(q)})
	if f.startErr != nil {
		return nil, f.startErr
	}
	if f.rejectResume && q.Resume != nil {
		return nil, errors.New("fixed-grid resume unsupported")
	}
	s := newFakeLocalFallbackSession(q.SessionID)
	f.sessions = append(f.sessions, s)
	return s, nil
}

func (f *fakeLocalRecovery) snapshotCalls() []fakeLocalRecoveryCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeLocalRecoveryCall(nil), f.calls...)
}

func (f *fakeLocalRecovery) latestSession() *fakeLocalFallbackSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sessions) == 0 {
		return nil
	}
	return f.sessions[len(f.sessions)-1]
}

// goneToggleEncoder wraps recoveryTestEncoder so tests can simulate a preempted
// transcode.Session returning HTTP 410 ("session closed") before Tick probes.
type goneToggleEncoder struct {
	*recoveryTestEncoder
	gone atomic.Bool
}

type goneToggleSession struct {
	*recoveryTestSession
	gone *atomic.Bool
}

func (s *goneToggleSession) ServeSegment(w http.ResponseWriter, q *http.Request, n int) {
	if s.gone.Load() {
		http.Error(w, "session closed", http.StatusGone)
		return
	}
	s.recoveryTestSession.ServeSegment(w, q, n)
}

func (s *goneToggleSession) ServePlaylist(w http.ResponseWriter, q *http.Request) {
	if s.gone.Load() {
		http.Error(w, "session closed", http.StatusGone)
		return
	}
	s.recoveryTestSession.ServePlaylist(w, q)
}

func (e *goneToggleEncoder) StartHLSOwned(ctx context.Context, q core.HLSRequest) (core.HLSSession, core.EncoderRetirement, error) {
	hs, token, err := e.recoveryTestEncoder.StartHLSOwned(ctx, q)
	if err != nil || hs == nil {
		return hs, token, err
	}
	rts, ok := hs.(*recoveryTestSession)
	if !ok {
		return hs, token, nil
	}
	return &goneToggleSession{recoveryTestSession: rts, gone: &e.gone}, token, nil
}

type singleWorkerHarness struct {
	db            *placement.Service
	front         *Runtime
	worker        *Runtime
	workerEncoder *recoveryTestEncoder
	workerToggle  *goneToggleEncoder
	workerServer  *httptest.Server
	manager       *playback.Manager
	localRecovery *fakeLocalRecovery
	selfID        nodewire.Identity
	workerID      nodewire.Identity
	workerNewBoot nodewire.Identity
	data          []byte
	workerGone    *atomic.Bool
	nodeChangedMu sync.Mutex
	nodeChanges   []nodeChangeRecord
}

type nodeChangeRecord struct {
	playID    string
	sessionID string
	nodeID    string
}

func newSingleWorkerHarness(t *testing.T, withLocalRecovery bool) *singleWorkerHarness {
	t.Helper()
	data, err := os.ReadFile("../playbackbuffer/testdata/cpu.ts")
	if err != nil {
		t.Fatal(err)
	}
	db := openFixtureDB(t)
	v := NewVerifier()
	p, err := placement.New(db, placement.Options{
		MaxSessions: 16,
		MaxLease:    10 * time.Minute,
		LockTimeout: fixtureSQLBudget(),
	}, v)
	if err != nil {
		t.Fatal(err)
	}
	workerEnc := &recoveryTestEncoder{data: data}
	workerToggle := &goneToggleEncoder{recoveryTestEncoder: workerEnc}
	manager, err := playback.New(playback.Deps{
		Catalog:       fixtureCatalog{},
		Resolver:      fixtureResolver{},
		Engine:        fixtureEngine{},
		Transcoder:    &workerEnc.fixtureEncoder,
		SelectProfile: func(core.ClientCaps, *core.User, string) core.QualityProfile { return core.QualityProfile{} },
	}, config.Defaults(t.TempDir()), playback.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { manager.Close() })
	access, err := playback.NewSourceAccess(manager, 16, 16)
	if err != nil {
		t.Fatal(err)
	}

	selfID := nodewire.Identity{Cluster: "localfb", NodeID: "full-server", Boot: "full-boot"}
	workerID := nodewire.Identity{Cluster: "localfb", NodeID: "worker-a", Boot: "a-boot-1"}
	workerNewBoot := nodewire.Identity{Cluster: "localfb", NodeID: "worker-a", Boot: "a-boot-2"}
	guards := fixtureGuards(t, selfID, workerID, workerNewBoot)

	var workerGone atomic.Bool
	endpoints := map[nodewire.Identity]string{}
	member := func(_ context.Context, id nodewire.Identity, _ config.NodeRole) error {
		if id == workerID && workerGone.Load() {
			return nodewire.ErrDenied
		}
		return nil
	}

	h := &singleWorkerHarness{
		db:            p,
		workerEncoder: workerEnc,
		workerToggle:  workerToggle,
		manager:       manager,
		selfID:        selfID,
		workerID:      workerID,
		workerNewBoot: workerNewBoot,
		data:          data,
		workerGone:    &workerGone,
	}

	caps := remotetranscode.Supported()
	caps.AuthoredRamp = true
	base := Options{
		SurfacePolicy:       testSessionPolicy,
		WorkerCapabilities:  caps,
		RemoteCapabilities:  caps,
		Delivery:            testDeliveryPolicy(),
		DB:                  db,
		Placement:           p,
		Endpoint:            func(_ context.Context, id nodewire.Identity) (string, error) { return endpoints[id], nil },
		Eligible:            func(context.Context, nodewire.Identity, config.NodeRole) error { return nil },
		MemberRole:          member,
		Capacity:            16,
		ClockBoundKnown:     true,
		ClockSkew:           time.Millisecond,
		EncoderRPCDeadline:  50 * time.Millisecond,
		EncoderFailureGrace: time.Millisecond,
		EncoderSegmentWait:  time.Second,
		Decide:              func(core.MediaInfo, core.ClientCaps, core.DecideOptions) core.Decision { return core.Decision{} },
	}

	// Build worker runtime (single remote transcode worker).
	workerOpts := base
	workerOpts.Self = workerID
	workerOpts.Guard = guards[1]
	workerOpts.Encoder = workerToggle
	workerRT, err := NewRuntime(workerOpts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = workerRT.Close() })
	workerSrv := httptest.NewUnstartedServer(workerRT.Handler())
	workerSrv.TLS = guards[1].ServerTLS()
	workerSrv.Config.SetKeepAlivesEnabled(false)
	workerSrv.StartTLS()
	t.Cleanup(workerSrv.Close)
	endpoints[workerID] = workerSrv.URL

	// Build full-server / controller runtime (also hosts the local playback source).
	frontOpts := base
	frontOpts.Self = selfID
	frontOpts.Guard = guards[0]
	frontOpts.Roles = config.NodeRoles{config.RoleServer}
	frontOpts.Playback = manager
	frontOpts.SourceAccess = access
	frontOpts.SourcePolicy = func(context.Context, *core.Viewer, *core.PlaySession) error { return nil }
	frontOpts.ActiveViewer = func(context.Context, int64) (*core.Viewer, error) { return &core.Viewer{ID: 9}, nil }
	if withLocalRecovery {
		h.localRecovery = &fakeLocalRecovery{}
		frontOpts.LocalRecovery = h.localRecovery
		frontOpts.OnTranscodeNodeChanged = func(playID, sessionID, nodeID string) {
			h.nodeChangedMu.Lock()
			h.nodeChanges = append(h.nodeChanges, nodeChangeRecord{playID: playID, sessionID: sessionID, nodeID: nodeID})
			h.nodeChangedMu.Unlock()
		}
	}
	frontRT, err := NewRuntime(frontOpts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = frontRT.Close() })
	frontSrv := httptest.NewUnstartedServer(frontRT.Handler())
	frontSrv.TLS = guards[0].ServerTLS()
	frontSrv.StartTLS()
	t.Cleanup(frontSrv.Close)
	endpoints[selfID] = frontSrv.URL

	if err := v.Bind(frontRT); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	scope := workerID.NodeID + "/streams"
	if err := p.SetPool(ctx, scope, config.RoleTranscode, 1); err != nil {
		t.Fatal(err)
	}
	if err := p.SetTarget(ctx, placement.Target{NodeID: workerID.NodeID, Boot: workerID.Boot}, config.NodeRoles{config.RoleTranscode}, map[config.NodeRole][]string{config.RoleTranscode: {scope}}); err != nil {
		t.Fatal(err)
	}

	h.front = frontRT
	h.worker = workerRT
	h.workerServer = workerSrv
	return h
}

func (h *singleWorkerHarness) prepareLocalSource(t *testing.T, ctx context.Context) PreparedSource {
	t.Helper()
	prepared, err := h.front.PrepareSource(ctx, h.selfID, PrepareRequest{
		Operation: "prepare",
		Viewer:    9,
		Key:       core.MovieKey(1),
		Caps:      core.ClientCaps{ClientID: "localfb"},
		Protocol:  "hls",
	})
	if err != nil {
		t.Fatalf("PrepareSource: %v", err)
	}
	return prepared
}

func (h *singleWorkerHarness) snapshotNodeChanges() []nodeChangeRecord {
	h.nodeChangedMu.Lock()
	defer h.nodeChangedMu.Unlock()
	return append([]nodeChangeRecord(nil), h.nodeChanges...)
}

func TestBufferedWorkerLossFallsBackLocally(t *testing.T) {
	started := time.Now()
	h := newSingleWorkerHarness(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), fixtureExecutionBudget(started, 10*time.Second))
	defer cancel()

	prepared := h.prepareLocalSource(t, ctx)
	q := core.HLSRequest{
		SessionID:       "buf-local-1",
		Info:            core.MediaInfo{Duration: time.Minute, Container: "mkv", Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Height: 720}}},
		SegmentDuration: 4 * time.Second,
		Decision:        core.Decision{Kind: core.DecisionTranscode, VideoCopy: false, AudioCopy: true, Container: "mpegts", SubtitleStream: -1},
	}
	session, err := h.front.StartPreparedHLS(ctx, 9, prepared, q)
	if err != nil {
		t.Fatalf("StartPreparedHLS: %v", err)
	}

	// Deliver segments 0 and 1 from the remote worker so they are retained in playbackbuffer.
	for _, n := range []int{0, 1} {
		w := httptest.NewRecorder()
		session.ServeSegment(w, httptest.NewRequest(http.MethodGet, "https://public/seg", nil).WithContext(ctx), n)
		if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), h.data) {
			t.Fatalf("initial segment %d: code=%d len=%d", n, w.Code, w.Body.Len())
		}
	}
	snap, err := h.front.SnapshotOutput(q.SessionID)
	if err != nil || snap.Buffer.State.PublishedFloor != 1 {
		t.Fatalf("expected PublishedFloor=1, got %+v err=%v", snap, err)
	}

	// Kill the sole remote worker (no replacement remote worker exists).
	h.workerServer.Close()

	// Drive Tick until local recovery commits.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_ = h.front.Tick(ctx)
		if len(h.localRecovery.snapshotCalls()) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	calls := h.localRecovery.snapshotCalls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 StartLocalRecovery call, got %d", len(calls))
	}
	if calls[0].playID != prepared.PlayID {
		t.Fatalf("StartLocalRecovery playID=%q, want %q", calls[0].playID, prepared.PlayID)
	}
	if calls[0].req.Resume == nil || calls[0].req.Resume.FirstSegment != 2 {
		t.Fatalf("expected Resume.FirstSegment=2, got %+v", calls[0].req.Resume)
	}

	// Historical segments 0 and 1 must still serve exact original buffered bytes (not local encoder).
	for _, n := range []int{0, 1} {
		w := httptest.NewRecorder()
		session.ServeSegment(w, httptest.NewRequest(http.MethodGet, "https://public/seg", nil).WithContext(ctx), n)
		if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), h.data) {
			t.Fatalf("historical segment %d after local fallback: code=%d body=%q", n, w.Code, w.Body.String())
		}
	}

	// Subsequent segments 2 and 3 must serve from the local fallback session.
	for _, n := range []int{2, 3} {
		w := httptest.NewRecorder()
		session.ServeSegment(w, httptest.NewRequest(http.MethodGet, "https://public/seg", nil).WithContext(ctx), n)
		want := fmt.Sprintf("local-seg-%d", n)
		if w.Code != http.StatusOK || w.Body.String() != want {
			t.Fatalf("post-fallback segment %d: code=%d body=%q want %q", n, w.Code, w.Body.String(), want)
		}
	}

	// Playlist and controls must delegate to local fallback.
	pw := httptest.NewRecorder()
	session.ServePlaylist(pw, httptest.NewRequest(http.MethodGet, "https://public/index.m3u8", nil).WithContext(ctx))
	if pw.Code != http.StatusOK || !strings.Contains(pw.Body.String(), "#LOCAL-FALLBACK:"+q.SessionID) {
		t.Fatalf("playlist after local fallback: code=%d body=%q", pw.Code, pw.Body.String())
	}
	if ctrl, ok := session.(interface {
		Touch()
		PlaybackState(string)
		PlaybackDelivered() bool
	}); ok {
		ctrl.Touch()
		ctrl.PlaybackState("playing")
		if !ctrl.PlaybackDelivered() {
			t.Fatal("expected PlaybackDelivered() == true on local fallback session")
		}
	}

	// Source PlayID must NOT have been retired while local fallback is running!
	if _, ok := h.manager.Session(prepared.PlayID); !ok {
		t.Fatalf("playback PlayID %q was prematurely retired during active local fallback", prepared.PlayID)
	}

	// OnTranscodeNodeChanged must have notified remote worker on start, then self NodeID on local recovery.
	changes := h.snapshotNodeChanges()
	if len(changes) != 2 ||
		changes[0].playID != prepared.PlayID || changes[0].sessionID != q.SessionID || changes[0].nodeID != h.workerID.NodeID ||
		changes[1].playID != prepared.PlayID || changes[1].sessionID != q.SessionID || changes[1].nodeID != h.selfID.NodeID {
		t.Fatalf("unexpected OnTranscodeNodeChanged notifications: %+v", changes)
	}

	// RecoveryEvents must record status="recovered" with ReplacementNodeID == self.NodeID.
	events, err := h.front.RecoveryEvents(ctx, 10)
	if err != nil {
		t.Fatalf("RecoveryEvents: %v", err)
	}
	foundEvent := false
	for _, ev := range events {
		if ev.SessionID == q.SessionID && ev.Status == "recovered" && ev.FailedNodeID == h.workerID.NodeID && ev.ReplacementNodeID == h.selfID.NodeID {
			foundEvent = true
			break
		}
	}
	if !foundEvent {
		t.Fatalf("expected local recovery event for %q -> %q, got %+v", h.workerID.NodeID, h.selfID.NodeID, events)
	}

	// Simulate worker reboot (dead old boot) and verify Tick retires the old placement fence
	// WITHOUT killing the active local fallback session or PlayID.
	h.workerGone.Store(true)
	scope := h.workerID.NodeID + "/streams"
	if err := h.db.SetTarget(ctx, placement.Target{NodeID: h.workerNewBoot.NodeID, Boot: h.workerNewBoot.Boot}, config.NodeRoles{config.RoleTranscode}, map[config.NodeRole][]string{config.RoleTranscode: {scope}}); err != nil {
		t.Fatal(err)
	}
	_ = h.front.Tick(ctx)
	rec, lookupErr := h.db.Lookup(ctx, q.SessionID)
	if lookupErr == nil && !rec.Retired {
		t.Fatalf("expected old remote placement fence to be retired after dead worker boot, got %+v", rec)
	}
	if _, ok := h.manager.Session(prepared.PlayID); !ok {
		t.Fatalf("dead-boot placement retirement must not kill live local fallback PlayID %q", prepared.PlayID)
	}

	// Stop must retire/close the local fallback session cleanly.
	localSess := h.localRecovery.latestSession()
	h.front.Stop(q.SessionID)
	_ = h.front.Tick(ctx)
	if !localSess.isRetired() || !localSess.isClosed() {
		t.Fatal("expected local fallback session to be both retired and closed on Stop")
	}
	if _, ok := h.front.Session(q.SessionID); ok {
		t.Fatal("expected Session(id) to return false after Stop")
	}
}

func TestBufferedWorkerLossLocalRecoveryRetriesWithoutResume(t *testing.T) {
	started := time.Now()
	h := newSingleWorkerHarness(t, true)
	h.localRecovery.rejectResume = true
	ctx, cancel := context.WithTimeout(context.Background(), fixtureExecutionBudget(started, 10*time.Second))
	defer cancel()

	prepared := h.prepareLocalSource(t, ctx)
	q := core.HLSRequest{
		SessionID:       "buf-local-retry",
		Info:            core.MediaInfo{Duration: time.Minute, Container: "mkv", Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Height: 720}}},
		SegmentDuration: 4 * time.Second,
		Decision:        core.Decision{Kind: core.DecisionTranscode, VideoCopy: false, AudioCopy: true, Container: "mpegts", SubtitleStream: -1},
	}
	session, err := h.front.StartPreparedHLS(ctx, 9, prepared, q)
	if err != nil {
		t.Fatalf("StartPreparedHLS: %v", err)
	}
	w := httptest.NewRecorder()
	session.ServeSegment(w, httptest.NewRequest(http.MethodGet, "https://public/seg", nil).WithContext(ctx), 0)
	if w.Code != http.StatusOK {
		t.Fatalf("segment 0: code=%d", w.Code)
	}

	h.workerServer.Close()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_ = h.front.Tick(ctx)
		if len(h.localRecovery.snapshotCalls()) >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	calls := h.localRecovery.snapshotCalls()
	if len(calls) != 2 {
		t.Fatalf("expected 2 StartLocalRecovery calls (fixed-grid resume then seek-on-demand), got %d", len(calls))
	}
	if calls[0].req.Resume == nil || calls[1].req.Resume != nil {
		t.Fatalf("expected first call with Resume != nil and retry with Resume == nil, got %+v then %+v", calls[0].req.Resume, calls[1].req.Resume)
	}
	w2 := httptest.NewRecorder()
	session.ServeSegment(w2, httptest.NewRequest(http.MethodGet, "https://public/seg", nil).WithContext(ctx), 1)
	if w2.Code != http.StatusOK || w2.Body.String() != "local-seg-1" {
		t.Fatalf("segment 1 after retry takeover: code=%d body=%q", w2.Code, w2.Body.String())
	}
}

func TestUnbufferedWorkerLossTickAndOnDemandLocalRecovery(t *testing.T) {
	for _, mode := range []string{"tick-probe", "on-demand-502", "on-demand-409", "on-demand-410"} {
		t.Run(mode, func(t *testing.T) {
			started := time.Now()
			h := newSingleWorkerHarness(t, true)
			ctx, cancel := context.WithTimeout(context.Background(), fixtureExecutionBudget(started, 10*time.Second))
			defer cancel()

			prepared := h.prepareLocalSource(t, ctx)
			// fMP4 container bypasses playbackbuffer, producing an unbuffered controlledSession.
			q := core.HLSRequest{
				SessionID:       "unbuf-" + mode,
				Info:            core.MediaInfo{Duration: time.Minute, Container: "mkv", Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Height: 720}}},
				SegmentDuration: 4 * time.Second,
				Decision:        core.Decision{Kind: core.DecisionTranscode, VideoCopy: false, AudioCopy: true, Container: "fmp4", SubtitleStream: -1},
			}
			session, err := h.front.StartPreparedHLS(ctx, 9, prepared, q)
			if err != nil {
				t.Fatalf("StartPreparedHLS: %v", err)
			}
			if _, ok := session.(*controlledSession); !ok {
				t.Fatalf("expected unbuffered fMP4 session to be *controlledSession, got %T", session)
			}

			// Verify initial remote delivery works before worker loss.
			w0 := httptest.NewRecorder()
			session.ServeSegment(w0, httptest.NewRequest(http.MethodGet, "https://public/seg0.m4s", nil).WithContext(ctx), 0)
			if w0.Code != http.StatusOK || !bytes.Equal(w0.Body.Bytes(), h.data) {
				t.Fatalf("initial remote segment 0: code=%d len=%d", w0.Code, w0.Body.Len())
			}

			switch mode {
			case "tick-probe":
				h.workerServer.Close()
				deadline := time.Now().Add(2 * time.Second)
				for time.Now().Before(deadline) {
					_ = h.front.Tick(ctx)
					if len(h.localRecovery.snapshotCalls()) > 0 {
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
				if len(h.localRecovery.snapshotCalls()) != 1 {
					t.Fatalf("expected Tick to trigger 1 unbuffered local recovery, got %d", len(h.localRecovery.snapshotCalls()))
				}
			case "on-demand-502":
				// Kill remote worker without running Tick; viewer segment fetch must trigger on-demand recovery.
				h.workerServer.Close()
			case "on-demand-409":
				// Stop remote worker's encoder so worker responds 409 Conflict ("execution unavailable").
				h.workerEncoder.Stop(q.SessionID)
			case "on-demand-410":
				// Simulate preempted worker returning HTTP 410 Gone ("session closed") before Tick.
				h.workerToggle.gone.Store(true)
			}

			// Viewer fetches segment 2: must succeed with HTTP 200 from local fallback, never 410!
			w2 := httptest.NewRecorder()
			session.ServeSegment(w2, httptest.NewRequest(http.MethodGet, "https://public/seg2.m4s", nil).WithContext(ctx), 2)
			if w2.Code != http.StatusOK || w2.Body.String() != "local-seg-2" {
				t.Fatalf("%s: segment 2 after worker loss: code=%d body=%q", mode, w2.Code, w2.Body.String())
			}

			// Playlist also delegates cleanly to local fallback.
			pw := httptest.NewRecorder()
			session.ServePlaylist(pw, httptest.NewRequest(http.MethodGet, "https://public/index.m3u8", nil).WithContext(ctx))
			if pw.Code != http.StatusOK || !strings.Contains(pw.Body.String(), "#LOCAL-FALLBACK:"+q.SessionID) {
				t.Fatalf("%s: playlist after recovery: code=%d body=%q", mode, pw.Code, pw.Body.String())
			}

			calls := h.localRecovery.snapshotCalls()
			if len(calls) != 1 || calls[0].req.Resume != nil {
				t.Fatalf("%s: expected single StartLocalRecovery with Resume == nil, got %+v", mode, calls)
			}
			changes := h.snapshotNodeChanges()
			if len(changes) != 2 || changes[0].nodeID != h.workerID.NodeID || changes[1].nodeID != h.selfID.NodeID {
				t.Fatalf("%s: expected OnTranscodeNodeChanged [%q -> %q], got %+v", mode, h.workerID.NodeID, h.selfID.NodeID, changes)
			}
			if _, ok := h.manager.Session(prepared.PlayID); !ok {
				t.Fatalf("%s: PlayID %q must remain active during local fallback", mode, prepared.PlayID)
			}

			// Clean shutdown.
			localSess := h.localRecovery.latestSession()
			h.front.Stop(q.SessionID)
			_ = h.front.Tick(ctx)
			if !localSess.isRetired() || !localSess.isClosed() {
				t.Fatalf("%s: expected local fallback session to be retired and closed on Stop", mode)
			}
		})
	}
}

func TestBufferedPreempted410TriggersImmediateLocalRecovery(t *testing.T) {
	started := time.Now()
	h := newSingleWorkerHarness(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), fixtureExecutionBudget(started, 10*time.Second))
	defer cancel()

	prepared := h.prepareLocalSource(t, ctx)
	q := core.HLSRequest{
		SessionID:       "buf-preempt-410",
		Info:            core.MediaInfo{Duration: time.Minute, Container: "mkv", Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Height: 720}}},
		SegmentDuration: 4 * time.Second,
		Decision:        core.Decision{Kind: core.DecisionTranscode, VideoCopy: false, AudioCopy: true, Container: "mpegts", SubtitleStream: -1},
	}
	session, err := h.front.StartPreparedHLS(ctx, 9, prepared, q)
	if err != nil {
		t.Fatalf("StartPreparedHLS: %v", err)
	}

	w0 := httptest.NewRecorder()
	session.ServeSegment(w0, httptest.NewRequest(http.MethodGet, "https://public/seg0.ts", nil).WithContext(ctx), 0)
	if w0.Code != http.StatusOK || !bytes.Equal(w0.Body.Bytes(), h.data) {
		t.Fatalf("initial segment 0: code=%d len=%d", w0.Code, w0.Body.Len())
	}

	// Simulate worker preemption closing the remote session (410 "session closed")
	// WITHOUT calling Tick on the controller.
	h.workerToggle.gone.Store(true)

	w1 := httptest.NewRecorder()
	session.ServeSegment(w1, httptest.NewRequest(http.MethodGet, "https://public/seg1.ts", nil).WithContext(ctx), 1)
	if w1.Code != http.StatusOK || w1.Body.String() != "local-seg-1" {
		t.Fatalf("expected segment 1 to recover locally with 200 OK (never 410), got code=%d body=%q", w1.Code, w1.Body.String())
	}
	calls := h.localRecovery.snapshotCalls()
	if len(calls) != 1 || calls[0].req.Resume == nil || calls[0].req.Resume.FirstSegment != 1 {
		t.Fatalf("expected 1 local recovery call resuming at segment 1, got %+v", calls)
	}
}

func TestWorkerPreemptionNotifyTriggersImmediateControllerRecovery(t *testing.T) {
	started := time.Now()
	h := newSingleWorkerHarness(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), fixtureExecutionBudget(started, 10*time.Second))
	defer cancel()

	prepared := h.prepareLocalSource(t, ctx)
	q := core.HLSRequest{
		SessionID:       "buf-preempt-notify",
		Info:            core.MediaInfo{Duration: time.Minute, Container: "mkv", Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Height: 720}}},
		SegmentDuration: 4 * time.Second,
		Decision:        core.Decision{Kind: core.DecisionTranscode, VideoCopy: false, AudioCopy: true, Container: "mpegts", SubtitleStream: -1},
	}
	session, err := h.front.StartPreparedHLS(ctx, 9, prepared, q)
	if err != nil {
		t.Fatalf("StartPreparedHLS: %v", err)
	}

	w0 := httptest.NewRecorder()
	session.ServeSegment(w0, httptest.NewRequest(http.MethodGet, "https://public/seg0.ts", nil).WithContext(ctx), 0)
	if w0.Code != http.StatusOK {
		t.Fatalf("initial segment 0: code=%d", w0.Code)
	}

	// Verify an unauthorized peer (different boot) cannot trigger preemption recovery.
	h.front.mu.Lock()
	rt := h.front.executions[q.SessionID].route
	h.front.mu.Unlock()
	if _, err := h.front.handleEncoderPreempted(ctx, h.workerNewBoot, rt); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied from unauthorized peer, got %v", err)
	}
	if len(h.localRecovery.snapshotCalls()) != 0 {
		t.Fatal("unauthorized preemption notice must not trigger recovery")
	}

	// Worker notifies controller immediately on preemption (no Tick call).
	h.workerToggle.gone.Store(true)
	h.worker.NotifyEncoderPreempted(q.SessionID)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(h.localRecovery.snapshotCalls()) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(h.localRecovery.snapshotCalls()) != 1 {
		t.Fatalf("expected immediate recovery from worker preemption notification, got %d calls", len(h.localRecovery.snapshotCalls()))
	}

	// Segment 1 serves directly from local fallback without hitting the preempted worker.
	w1 := httptest.NewRecorder()
	session.ServeSegment(w1, httptest.NewRequest(http.MethodGet, "https://public/seg1.ts", nil).WithContext(ctx), 1)
	if w1.Code != http.StatusOK || w1.Body.String() != "local-seg-1" {
		t.Fatalf("segment 1 after preemption notify: code=%d body=%q", w1.Code, w1.Body.String())
	}
}

func TestLocalFallbackNeutralStateAndStopAfterCoordinatorExpiry(t *testing.T) {
	started := time.Now()
	h := newSingleWorkerHarness(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), fixtureExecutionBudget(started, 10*time.Second))
	defer cancel()

	prepared := h.prepareLocalSource(t, ctx)
	q := core.HLSRequest{
		SessionID:       "local-fb-neutral",
		Info:            core.MediaInfo{Duration: time.Minute, Container: "mkv", Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Height: 720}}},
		SegmentDuration: 4 * time.Second,
		Decision:        core.Decision{Kind: core.DecisionTranscode, VideoCopy: false, AudioCopy: true, Container: "mpegts", SubtitleStream: -1},
	}
	session, err := h.front.StartPreparedHLS(ctx, 9, prepared, q)
	if err != nil {
		t.Fatalf("StartPreparedHLS: %v", err)
	}
	w0 := httptest.NewRecorder()
	session.ServeSegment(w0, httptest.NewRequest(http.MethodGet, "https://public/seg0.ts", nil).WithContext(ctx), 0)
	if w0.Code != http.StatusOK {
		t.Fatalf("segment 0: code=%d", w0.Code)
	}

	// Trigger local fallback via preemption 410.
	h.workerToggle.gone.Store(true)
	w1 := httptest.NewRecorder()
	session.ServeSegment(w1, httptest.NewRequest(http.MethodGet, "https://public/seg1.ts", nil).WithContext(ctx), 1)
	if w1.Code != http.StatusOK || w1.Body.String() != "local-seg-1" {
		t.Fatalf("segment 1: code=%d body=%q", w1.Code, w1.Body.String())
	}

	// Expire the coordinator lease and retire the old remote placement (as happens
	// 2 seconds after local recovery).
	if _, err := h.front.o.DB.ExecContext(ctx, `UPDATE clusterplayback_coordinators SET deadline=1 WHERE session=?`, q.SessionID); err != nil {
		t.Fatalf("expire coordinator: %v", err)
	}

	if !h.front.NeutralSessionCurrent(ctx, q.SessionID) {
		t.Fatal("NeutralSessionCurrent must remain true for active local fallback after coordinator lease expires")
	}
	if !h.front.NeutralMediaCurrent(ctx, q.SessionID) {
		t.Fatal("NeutralMediaCurrent must remain true for active local fallback after coordinator lease expires")
	}
	if _, handled, err := h.front.ForwardNeutralControl(ctx, frontend.SessionAccess{Viewer: &core.Viewer{ID: 9}, Protocol: "jellyfin", Device: core.Device{ID: "dev-1"}}, q.SessionID, "stop", frontend.Timeline{}, frontend.StreamRequest{}); handled || err != nil {
		t.Fatalf("ForwardNeutralControl must handle local fallback locally, got handled=%v err=%v", handled, err)
	}
	if err := h.front.SaveNeutralBinding(ctx, q.SessionID, "jellyfin", 9, "dev-1", []byte(`{"ok":true}`)); err != nil {
		t.Fatalf("SaveNeutralBinding must succeed (no-op) for active local fallback, got %v", err)
	}
	if err := h.front.DeleteNeutralBinding(ctx, q.SessionID); err != nil {
		t.Fatalf("DeleteNeutralBinding must succeed for local fallback after coordinator lease expires, got %v", err)
	}

	// EncoderRetirement.EncoderDone() must close promptly upon Stop without needing Tick.
	outcome, ok := h.front.EncoderRetirement(q.SessionID)
	if !ok {
		t.Fatal("expected EncoderRetirement to exist before Stop")
	}
	localSess := h.localRecovery.latestSession()
	h.front.Stop(q.SessionID)
	select {
	case <-outcome.EncoderDone():
	case <-time.After(time.Second):
		t.Fatal("expected EncoderDone to close promptly when stopping local fallback")
	}
	if !localSess.isClosed() || !localSess.isRetired() {
		t.Fatal("expected local fallback session to be closed and retired on Stop")
	}
}

func TestAbandonForLocalFallbackRelinquishesOwnershipAndRetiresFence(t *testing.T) {
	started := time.Now()
	h := newSingleWorkerHarness(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), fixtureExecutionBudget(started, 10*time.Second))
	defer cancel()

	prepared := h.prepareLocalSource(t, ctx)
	q := core.HLSRequest{
		SessionID:       "abandon-1",
		Info:            core.MediaInfo{Duration: time.Minute, Container: "mkv", Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Height: 720}}},
		SegmentDuration: 4 * time.Second,
		Decision:        core.Decision{Kind: core.DecisionTranscode, VideoCopy: false, AudioCopy: true, Container: "mpegts", SubtitleStream: -1},
	}
	if _, err := h.front.StartPreparedHLS(ctx, 9, prepared, q); err != nil {
		t.Fatalf("StartPreparedHLS: %v", err)
	}
	if !h.front.OwnsPublicSession(q.SessionID) {
		t.Fatal("expected OwnsPublicSession == true before abandon")
	}
	if _, ok := h.front.Session(q.SessionID); !ok {
		t.Fatal("expected Session(id) == true before abandon")
	}

	h.front.AbandonForLocalFallback(q.SessionID)
	if h.front.OwnsPublicSession(q.SessionID) {
		t.Fatal("expected OwnsPublicSession == false immediately after AbandonForLocalFallback")
	}
	if s, ok := h.front.Session(q.SessionID); ok || s != nil {
		t.Fatalf("expected Session(id) == (nil, false) after AbandonForLocalFallback, got (%v, %v)", s, ok)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_ = h.front.Tick(ctx)
		h.worker.Cleanup()
		h.front.Cleanup()
		rec, err := h.db.Lookup(ctx, q.SessionID)
		if err != nil || rec.Retired {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	rec, err := h.db.Lookup(ctx, q.SessionID)
	t.Fatalf("expected abandoned placement fence to retire cleanly via Tick, got rec=%+v err=%v", rec, err)
}

func TestSpecialistWorkerLossDoesNotRecoverLocally(t *testing.T) {
	started := time.Now()
	h := newSingleWorkerHarness(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), fixtureExecutionBudget(started, 10*time.Second))
	defer cancel()

	// Verify DecisionTranscoder signals that specialist servers cannot transcode locally.
	dt, err := h.front.DecisionTranscoder()
	if err != nil {
		t.Fatalf("DecisionTranscoder: %v", err)
	}
	if cap, ok := dt.(interface{ CanTranscodeLocally() bool }); !ok || cap.CanTranscodeLocally() {
		t.Fatalf("expected DecisionTranscoder.CanTranscodeLocally() == false, ok=%v", ok)
	}

	prepared := h.prepareLocalSource(t, ctx)
	q := core.HLSRequest{
		SessionID:       "spec-nolocal",
		Info:            core.MediaInfo{Duration: time.Minute, Container: "mkv", Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Height: 720}}},
		SegmentDuration: 4 * time.Second,
		Decision:        core.Decision{Kind: core.DecisionTranscode, VideoCopy: false, AudioCopy: true, Container: "mpegts", SubtitleStream: -1},
	}
	session, err := h.front.StartPreparedHLS(ctx, 9, prepared, q)
	if err != nil {
		t.Fatalf("StartPreparedHLS: %v", err)
	}
	w := httptest.NewRecorder()
	session.ServeSegment(w, httptest.NewRequest(http.MethodGet, "https://public/seg", nil).WithContext(ctx), 0)
	if w.Code != http.StatusOK {
		t.Fatalf("segment 0: code=%d", w.Code)
	}

	h.workerServer.Close()
	for range 5 {
		_ = h.front.Tick(ctx)
		time.Sleep(5 * time.Millisecond)
	}

	h.front.mu.Lock()
	x := h.front.executions[q.SessionID]
	hasLocal := x != nil && x.localFallback != nil
	h.front.mu.Unlock()
	if hasLocal {
		t.Fatal("specialist node (LocalRecovery == nil) must never invent local fallback")
	}
	events, err := h.front.RecoveryEvents(ctx, 10)
	if err != nil {
		t.Fatalf("RecoveryEvents: %v", err)
	}
	for _, ev := range events {
		if ev.SessionID == q.SessionID && ev.ReplacementNodeID == h.selfID.NodeID {
			t.Fatalf("specialist node must not record self local recovery event: %+v", ev)
		}
	}
}
