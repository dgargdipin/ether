package clusterplayback

import (
	"context"
	"errors"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nodewire"
	"github.com/braedonsaunders/ether/internal/placement"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/remotetranscode"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func fullServerVideoTranscodeRequest(sessionID string) core.HLSRequest {
	return core.HLSRequest{
		SessionID: sessionID,
		Info: core.MediaInfo{
			Container: "mkv",
			Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "hevc", Width: 1920, Height: 1080},
				{Index: 1, Type: "audio", Codec: "aac", Channels: 2},
			},
		},
		Decision: core.Decision{
			Kind:           core.DecisionTranscode,
			VideoCodec:     "h264",
			AudioCopy:      true,
			AudioCodec:     "aac",
			AudioStream:    1,
			Container:      "mpegts",
			SubtitleStream: -1,
		},
	}
}

func TestFullServerOffloadSupportsVideoTranscodeOnly(t *testing.T) {
	caps := remotetranscode.Supported()
	caps.Keyframes, caps.CopyTimeline, caps.AuthoredRamp = true, true, true

	fullServer := &Runtime{o: Options{
		SurfacePolicy:      testSessionPolicy,
		Delivery:           testDeliveryPolicy(),
		RemoteCapabilities: caps,
		FullServerOffload:  true,
	}}
	specialist := &Runtime{o: Options{
		SurfacePolicy:      testSessionPolicy,
		Delivery:           testDeliveryPolicy(),
		RemoteCapabilities: caps,
		FullServerOffload:  false,
	}}

	videoTranscode := fullServerVideoTranscodeRequest("full-video")
	if !fullServer.Supports(videoTranscode) {
		t.Fatal("full server must support offloading video transcode")
	}

	// Remux (video copy + audio copy) stays local on full servers, while
	// specialist deployments continue to admit it.
	remux := copyRecoveryRequest()
	remux.SessionID = "full-remux"
	if !specialist.Supports(remux) {
		t.Fatal("specialist baseline rejected valid remux request")
	}
	if fullServer.Supports(remux) {
		t.Fatal("full server must keep remux local")
	}

	// Video copy with audio transcode stays local on full servers.
	videoCopyAudioTranscode := core.HLSRequest{
		SessionID: "full-vcopy-atranscode",
		Info: core.MediaInfo{
			Container: "mkv",
			Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080},
				{Index: 1, Type: "audio", Codec: "dts", Channels: 6},
			},
		},
		Decision: core.Decision{
			Kind:           core.DecisionTranscode,
			VideoCopy:      true,
			VideoCodec:     "h264",
			AudioCopy:      false,
			AudioCodec:     "aac",
			AudioStream:    1,
			Container:      "mpegts",
			SubtitleStream: -1,
		},
	}
	if !specialist.Supports(videoCopyAudioTranscode) {
		t.Fatal("specialist baseline rejected video-copy/audio-transcode request")
	}
	if fullServer.Supports(videoCopyAudioTranscode) {
		t.Fatal("full server must keep video-copy + audio-transcode local")
	}

	// Audio-only transcode (no video stream) stays local on full servers.
	audioOnly := core.HLSRequest{
		SessionID: "full-audio-only",
		Info: core.MediaInfo{
			Container: "mkv",
			Streams: []core.StreamInfo{
				{Index: 0, Type: "audio", Codec: "flac", Channels: 2},
			},
		},
		Decision: core.Decision{
			Kind:           core.DecisionTranscode,
			AudioCopy:      false,
			AudioCodec:     "aac",
			AudioStream:    0,
			Container:      "mpegts",
			SubtitleStream: -1,
		},
	}
	if fullServer.Supports(audioOnly) {
		t.Fatal("full server must keep audio-only transcode local")
	}
}

func TestFullServerOffloadSchedulingAndSelfExclusion(t *testing.T) {
	fixtureStarted := time.Now()
	db := openFixtureDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), fixtureExecutionBudget(fixtureStarted, 10*time.Second))
	defer cancel()

	ledger, err := placement.New(db, placement.Options{
		MaxSessions: 32,
		MaxLease:    time.Minute,
		LockTimeout: fixtureSQLBudget(),
	}, NewVerifier())
	if err != nil {
		t.Fatal(err)
	}

	nodeAID := nodewire.Identity{Cluster: "home", NodeID: "node-a", Boot: "boot-a"}
	nodeBID := nodewire.Identity{Cluster: "home", NodeID: "node-b", Boot: "boot-b"}
	nodeCID := nodewire.Identity{Cluster: "home", NodeID: "node-c", Boot: "boot-c"}
	guards := fixtureGuards(t, nodeAID, nodeBID, nodeCID)
	endpoints := map[nodewire.Identity]string{}

	var nodeBEligible atomic.Bool
	nodeBEligible.Store(true)
	var nodeCEligible atomic.Bool
	nodeCEligible.Store(false)
	var nodeBBusy atomic.Bool

	eligible := func(_ context.Context, id nodewire.Identity, role config.NodeRole) error {
		if role == config.RoleTranscode {
			switch id {
			case nodeBID:
				if !nodeBEligible.Load() {
					return ErrDenied
				}
			case nodeCID:
				if !nodeCEligible.Load() {
					return ErrDenied
				}
			default:
				return ErrDenied
			}
		}
		return nil
	}

	base := Options{
		SurfacePolicy:   testSessionPolicy,
		Delivery:        testDeliveryPolicy(),
		DB:              db,
		Placement:       ledger,
		Capacity:        16,
		ClockBoundKnown: true,
		ClockSkew:       time.Millisecond,
		Eligible:        eligible,
		MemberRole:      func(context.Context, nodewire.Identity, config.NodeRole) error { return nil },
		Endpoint: func(_ context.Context, id nodewire.Identity) (string, error) {
			if ep, ok := endpoints[id]; ok {
				return ep, nil
			}
			return "", errors.New("missing fixture endpoint")
		},
		Decide: func(core.MediaInfo, core.ClientCaps, core.DecideOptions) core.Decision {
			return core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264", Container: "mpegts", SubtitleStream: -1}
		},
		FullServerOffload: true,
	}

	startWorker := func(idx int, id nodewire.Identity, hw string, accepting, busy func() bool) *Runtime {
		opts := base
		opts.Self = id
		opts.Guard = guards[idx]
		opts.LocalAccepting = accepting
		opts.LocalBusy = busy
		opts.Encoder = &scoredFixtureEncoder{fixtureEncoder: &fixtureEncoder{}, hardware: hw}
		rt, err := NewRuntime(opts)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rt.Close() })
		srv := httptest.NewUnstartedServer(rt.Handler())
		srv.TLS = guards[idx].ServerTLS()
		srv.StartTLS()
		t.Cleanup(srv.Close)
		endpoints[id] = srv.URL

		scope := "node:" + id.NodeID
		if err := ledger.SetPool(ctx, scope, config.RoleTranscode, 2); err != nil {
			t.Fatal(err)
		}
		if err := ledger.SetTarget(ctx, placement.Target{NodeID: id.NodeID, Boot: id.Boot}, config.NodeRoles{config.RoleTranscode}, map[config.NodeRole][]string{config.RoleTranscode: {scope}}); err != nil {
			t.Fatal(err)
		}
		return rt
	}

	// Node A: full server with switch OFF (no GPU / not accepting).
	optsA := base
	optsA.Self = nodeAID
	optsA.Guard = guards[0]
	optsA.LocalAccepting = func() bool { return false }
	optsA.LocalBusy = func() bool { return false }
	nodeA, err := NewRuntime(optsA)
	if err != nil {
		t.Fatal(err)
	}
	defer nodeA.Close()

	// Node B: full server with GPU + switch ON.
	nodeB := startWorker(1, nodeBID, "h264_nvenc", func() bool { return nodeBEligible.Load() }, nodeBBusy.Load)
	// Node C: second full server with GPU (initially ineligible, enabled later for overflow).
	_ = startWorker(2, nodeCID, "h264_videotoolbox", func() bool { return nodeCEligible.Load() }, func() bool { return false })

	req := fullServerVideoTranscodeRequest("sched-video-1")

	// 1. Node A offloads video transcode to accepting GPU node B.
	target, claims, _, enc, err := nodeA.selectTarget(ctx, req, nodeAID)
	if err != nil {
		t.Fatalf("node A offload to node B failed: %v", err)
	}
	if target.NodeID != nodeBID.NodeID || enc != "h264_nvenc" || len(claims) != 1 || claims[0].Scope != "node:node-b" {
		t.Fatalf("node A picked target=%+v enc=%q claims=%+v; want node-b / h264_nvenc", target, enc, claims)
	}

	// 2. Node B (switch ON, idle) handles its own viewer locally without a
	// network hop or mTLS self-loop.
	nodeBBusy.Store(false)
	if _, _, _, _, err := nodeB.selectTarget(ctx, req, nodeBID); !errors.Is(err, ErrNoEligibleTarget) {
		t.Fatalf("idle accepting node B selectTarget err=%v; want ErrNoEligibleTarget", err)
	}
	preparedB := PreparedSource{Owner: nodeBID, PlayID: "play-b", Revision: "rev-1", Info: req.Info}
	if _, err := nodeB.StartPreparedHLS(ctx, 1, preparedB, req); !errors.Is(err, ErrNoEligibleTarget) {
		t.Fatalf("idle accepting node B StartPreparedHLS err=%v; want ErrNoEligibleTarget", err)
	}

	// 3. Node B full locally with no other accepting peer STILL skips itself
	// (never mTLS-loops to itself).
	nodeBBusy.Store(true)
	if _, _, _, _, err := nodeB.selectTarget(ctx, req, nodeBID); !errors.Is(err, ErrNoEligibleTarget) {
		t.Fatalf("busy node B with no other accepting peer err=%v; want ErrNoEligibleTarget", err)
	}

	// 4. Node B full locally while node C is also accepting overflows to node C.
	nodeCEligible.Store(true)
	target, _, _, enc, err = nodeB.selectTarget(ctx, req, nodeBID)
	if err != nil {
		t.Fatalf("busy node B overflow to node C failed: %v", err)
	}
	if target.NodeID != nodeCID.NodeID || enc != "h264_videotoolbox" {
		t.Fatalf("busy node B overflow picked target=%+v enc=%q; want node-c / h264_videotoolbox", target, enc)
	}

	// 5. Node B drops out immediately when Eligible returns denied (e.g. switch
	// turned off or hardware encoder stopped working): node A shifts to node C.
	nodeBEligible.Store(false)
	target, _, _, enc, err = nodeA.selectTarget(ctx, req, nodeAID)
	if err != nil {
		t.Fatalf("node A after node B ineligible failed: %v", err)
	}
	if target.NodeID != nodeCID.NodeID || enc != "h264_videotoolbox" {
		t.Fatalf("node A picked target=%+v enc=%q after node B dropped; want node-c", target, enc)
	}

	// 6. When all accepting nodes drop out, node A gets ErrNoEligibleTarget so
	// the full server falls back to local transcoding.
	nodeCEligible.Store(false)
	if _, _, _, _, err := nodeA.selectTarget(ctx, req, nodeAID); !errors.Is(err, ErrNoEligibleTarget) {
		t.Fatalf("node A with no eligible peers err=%v; want ErrNoEligibleTarget", err)
	}
}

func TestSpecialistSchedulingUnaffectedByFullServerPolicy(t *testing.T) {
	fixtureStarted := time.Now()
	db := openFixtureDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), fixtureExecutionBudget(fixtureStarted, 10*time.Second))
	defer cancel()

	ledger, err := placement.New(db, placement.Options{
		MaxSessions: 16,
		MaxLease:    time.Minute,
		LockTimeout: fixtureSQLBudget(),
	}, NewVerifier())
	if err != nil {
		t.Fatal(err)
	}

	specID := nodewire.Identity{Cluster: "spec", NodeID: "spec-1", Boot: "boot-1"}
	guards := fixtureGuards(t, specID)
	endpoints := map[nodewire.Identity]string{}

	opts := Options{
		SurfacePolicy:   testSessionPolicy,
		Delivery:        testDeliveryPolicy(),
		DB:              db,
		Placement:       ledger,
		Self:            specID,
		Guard:           guards[0],
		Capacity:        4,
		ClockBoundKnown: true,
		ClockSkew:       time.Millisecond,
		Eligible:        func(context.Context, nodewire.Identity, config.NodeRole) error { return nil },
		MemberRole:      func(context.Context, nodewire.Identity, config.NodeRole) error { return nil },
		Endpoint: func(_ context.Context, id nodewire.Identity) (string, error) {
			if ep, ok := endpoints[id]; ok {
				return ep, nil
			}
			return "", errors.New("missing endpoint")
		},
		Encoder:           &scoredFixtureEncoder{fixtureEncoder: &fixtureEncoder{}, hardware: "h264_nvenc"},
		FullServerOffload: false,
	}
	rt, err := NewRuntime(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	srv := httptest.NewUnstartedServer(rt.Handler())
	srv.TLS = guards[0].ServerTLS()
	srv.StartTLS()
	defer srv.Close()
	endpoints[specID] = srv.URL

	scope := "node:spec-1"
	if err := ledger.SetPool(ctx, scope, config.RoleTranscode, 2); err != nil {
		t.Fatal(err)
	}
	if err := ledger.SetTarget(ctx, placement.Target{NodeID: specID.NodeID, Boot: specID.Boot}, config.NodeRoles{config.RoleTranscode}, map[config.NodeRole][]string{config.RoleTranscode: {scope}}); err != nil {
		t.Fatal(err)
	}

	req := fullServerVideoTranscodeRequest("spec-req")
	target, _, _, enc, err := rt.selectTarget(ctx, req, specID)
	if err != nil {
		t.Fatalf("specialist selectTarget failed: %v", err)
	}
	if target.NodeID != specID.NodeID || enc != "h264_nvenc" {
		t.Fatalf("specialist target=%+v enc=%q; want spec-1 / h264_nvenc", target, enc)
	}
}

type hwRampAwareEncoder struct {
	*fixtureEncoder
	hardware string
	mu       sync.Mutex
	lastReq  core.HLSRequest
}

func (e *hwRampAwareEncoder) SupportsDistributedRequest(req core.HLSRequest) bool {
	// Mirrors internal/transcode/distributed_support.go:144: authored ramps are
	// proven only for libx264; hardware workers reject req.Ramp.Segments > 0.
	if req.Ramp.Segments > 0 && e.hardware != "" {
		return false
	}
	return true
}

func (e *hwRampAwareEncoder) DistributedHardwareEncoder(req core.HLSRequest) string {
	if !e.SupportsDistributedRequest(req) {
		return ""
	}
	return e.hardware
}

func (e *hwRampAwareEncoder) StartHLSOwned(ctx context.Context, q core.HLSRequest) (core.HLSSession, core.EncoderRetirement, error) {
	if !e.SupportsDistributedRequest(q) {
		return nil, nil, remotetranscode.ErrUnsupported
	}
	e.mu.Lock()
	e.lastReq = cloneAdmissionRequest(q)
	e.mu.Unlock()
	return e.fixtureEncoder.StartHLSOwned(ctx, q)
}

func TestFullServerFastStartOffloadsToHardwareWorker(t *testing.T) {
	defaultCfg := config.Defaults(t.TempDir()).Transcode
	if !defaultCfg.FastStart {
		t.Fatal("expected default Transcode.FastStart == true")
	}

	runCase := func(t *testing.T, sessionID string, fullServerOffload bool, workerHW string, wantRamp bool) {
		t.Helper()
		started := time.Now()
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
		workerEnc := &hwRampAwareEncoder{
			fixtureEncoder: &fixtureEncoder{},
			hardware:       workerHW,
		}
		manager, err := playback.New(playback.Deps{
			Catalog:       fixtureCatalog{},
			Resolver:      fixtureResolver{},
			Engine:        fixtureEngine{},
			Transcoder:    workerEnc.fixtureEncoder,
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

		selfID := nodewire.Identity{Cluster: "faststart", NodeID: "node-a", Boot: "a-1"}
		workerID := nodewire.Identity{Cluster: "faststart", NodeID: "node-b", Boot: "b-1"}
		guards := fixtureGuards(t, selfID, workerID)
		endpoints := map[nodewire.Identity]string{}

		caps := remotetranscode.Supported()
		caps.Keyframes, caps.CopyTimeline, caps.AuthoredRamp = true, true, true

		base := Options{
			SurfacePolicy:      testSessionPolicy,
			Delivery:           testDeliveryPolicy(),
			DB:                 db,
			Placement:          p,
			Endpoint:           func(_ context.Context, id nodewire.Identity) (string, error) { return endpoints[id], nil },
			Eligible:           func(context.Context, nodewire.Identity, config.NodeRole) error { return nil },
			MemberRole:         func(context.Context, nodewire.Identity, config.NodeRole) error { return nil },
			Capacity:           16,
			ClockBoundKnown:    true,
			ClockSkew:          time.Millisecond,
			RemoteCapabilities: caps,
			WorkerCapabilities: caps,
			Decide:             func(core.MediaInfo, core.ClientCaps, core.DecideOptions) core.Decision { return core.Decision{} },
		}

		workerOpts := base
		workerOpts.Self = workerID
		workerOpts.Guard = guards[1]
		workerOpts.Encoder = workerEnc
		workerRT, err := NewRuntime(workerOpts)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = workerRT.Close() })
		workerSrv := httptest.NewUnstartedServer(workerRT.Handler())
		workerSrv.TLS = guards[1].ServerTLS()
		workerSrv.StartTLS()
		t.Cleanup(workerSrv.Close)
		endpoints[workerID] = workerSrv.URL

		frontOpts := base
		frontOpts.Self = selfID
		frontOpts.Guard = guards[0]
		frontOpts.Roles = config.NodeRoles{config.RoleServer}
		frontOpts.Playback = manager
		frontOpts.SourceAccess = access
		frontOpts.SourcePolicy = func(context.Context, *core.Viewer, *core.PlaySession) error { return nil }
		frontOpts.ActiveViewer = func(context.Context, int64) (*core.Viewer, error) { return &core.Viewer{ID: 9}, nil }
		frontOpts.FullServerOffload = fullServerOffload
		frontOpts.AuthorRamp = func(q core.HLSRequest) core.HLSRequest {
			return transcode.AuthorDistributedRamp(q, defaultCfg)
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

		ctx, cancel := context.WithTimeout(context.Background(), fixtureExecutionBudget(started, 10*time.Second))
		defer cancel()

		scope := workerID.NodeID + "/streams"
		if err := p.SetPool(ctx, scope, config.RoleTranscode, 2); err != nil {
			t.Fatal(err)
		}
		if err := p.SetTarget(ctx, placement.Target{NodeID: workerID.NodeID, Boot: workerID.Boot}, config.NodeRoles{config.RoleTranscode}, map[config.NodeRole][]string{config.RoleTranscode: {scope}}); err != nil {
			t.Fatal(err)
		}

		prepared, err := frontRT.PrepareSource(ctx, selfID, PrepareRequest{
			Operation: "prepare",
			Viewer:    9,
			Key:       core.MovieKey(1),
			Caps:      core.ClientCaps{ClientID: "faststart"},
			Protocol:  "hls",
		})
		if err != nil {
			t.Fatalf("PrepareSource: %v", err)
		}

		q := fullServerVideoTranscodeRequest(sessionID)
		q.Info.Duration = 10 * time.Minute
		q.SegmentDuration = 4 * time.Second
		// Sanity check: default FastStart config would indeed author a ramp on this request.
		if probe := transcode.AuthorDistributedRamp(q, defaultCfg); probe.Ramp.Segments == 0 {
			t.Fatalf("expected AuthorDistributedRamp to author segments under default FastStart, got %+v", probe.Ramp)
		}

		sess, err := frontRT.StartPreparedHLS(ctx, 9, prepared, q)
		if err != nil || sess == nil {
			t.Fatalf("StartPreparedHLS failed: sess=%v err=%v", sess, err)
		}
		t.Cleanup(func() {
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer stopCancel()
			frontRT.Stop(q.SessionID)
			_ = frontRT.Tick(stopCtx)
			workerRT.Cleanup()
			frontRT.Cleanup()
		})

		workerEnc.mu.Lock()
		gotRamp := workerEnc.lastReq.Ramp
		workerEnc.mu.Unlock()
		if wantRamp && gotRamp.Segments == 0 {
			t.Fatalf("specialist libx264 worker expected authored ramp, got %+v", gotRamp)
		}
		if !wantRamp && gotRamp.Segments != 0 {
			t.Fatalf("full-server HW worker expected unramped steady request, got %+v", gotRamp)
		}
	}

	t.Run("full-server-hw-worker-default-faststart", func(t *testing.T) {
		runCase(t, "fs-hw-offload", true, "h264_videotoolbox", false)
	})
	t.Run("specialist-libx264-worker-keeps-ramp", func(t *testing.T) {
		runCase(t, "fs-spec-ramp", false, "", true)
	})
}
