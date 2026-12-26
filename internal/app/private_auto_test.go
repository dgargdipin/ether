package app

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/clusterconfig"
	"github.com/braedonsaunders/ether/internal/clusterplayback"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nodewire"
	"github.com/braedonsaunders/ether/internal/placement"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func TestLoadOrCreateClusterCAIdempotent(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()

	// Concurrent callers racing on an empty table must converge on one exact CA.
	type caResult struct {
		cert []byte
		key  ed25519.PrivateKey
		err  error
	}
	results := make([]caResult, 2)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range results {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			cert, key, err := loadOrCreateClusterCA(ctx, db, cfg)
			results[idx] = caResult{cert: cert, key: key, err: err}
		}(i)
	}
	close(start)
	wg.Wait()

	for i, res := range results {
		if res.err != nil {
			t.Fatalf("caller %d failed: %v", i, res.err)
		}
	}
	if !bytes.Equal(results[0].cert, results[1].cert) {
		t.Fatal("concurrent callers diverged on cluster CA certificate")
	}
	if !results[0].key.Equal(results[1].key) {
		t.Fatal("concurrent callers diverged on cluster CA private key")
	}

	// Subsequent load returns the exact same CA cert and unsealed key.
	cert3, key3, err := loadOrCreateClusterCA(ctx, db, cfg)
	if err != nil {
		t.Fatalf("third load failed: %v", err)
	}
	if !bytes.Equal(results[0].cert, cert3) || !results[0].key.Equal(key3) {
		t.Fatal("subsequent loadOrCreateClusterCA did not match persisted CA")
	}

	// Verify certificate properties.
	block, _ := pem.Decode(cert3)
	if block == nil || block.Type != "CERTIFICATE" {
		t.Fatal("expected PEM CERTIFICATE block")
	}
	caCert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("parse CA cert: %v", err)
	}
	if !caCert.IsCA || !caCert.BasicConstraintsValid || caCert.KeyUsage&x509.KeyUsageCertSign == 0 {
		t.Fatalf("invalid CA flags: isCA=%v basic=%v usage=%v", caCert.IsCA, caCert.BasicConstraintsValid, caCert.KeyUsage)
	}
	if dur := caCert.NotAfter.Sub(caCert.NotBefore); dur < 89*24*time.Hour || dur > 91*24*time.Hour {
		t.Fatalf("expected ~90-day CA validity, got %s", dur)
	}

	// Verify issueAutoPrivateSnapshot produces a valid guard-ready mTLS snapshot.
	self := nodewire.Identity{Cluster: cfg.Get().Server.MachineIdentifier, NodeID: "node-a", Boot: "boot-1"}
	snap, err := issueAutoPrivateSnapshot(ctx, db, cfg, self, []string{"127.0.0.1"}, 2*time.Second)
	if err != nil {
		t.Fatalf("issueAutoPrivateSnapshot: %v", err)
	}
	guard, err := nodewire.NewGuard(snap, func(context.Context, nodewire.Identity, *x509.Certificate) error { return nil }, time.Now)
	if err != nil {
		t.Fatalf("NewGuard: %v", err)
	}
	tc, err := guard.ClientTLS(self, "127.0.0.1")
	if err != nil {
		t.Fatalf("ClientTLS: %v", err)
	}
	leaf, err := x509.ParseCertificate(tc.Certificates[0].Certificate[0])
	if err != nil {
		t.Fatalf("parse leaf: %v", err)
	}
	gotID, err := nodewire.CertificateIdentity(leaf)
	if err != nil || gotID != self {
		t.Fatalf("leaf identity=%+v err=%v; want %+v", gotID, err, self)
	}
}

func TestPickPrivateHostPreference(t *testing.T) {
	cfg := config.Defaults(t.TempDir())
	cfg.Server.InternalAddress = "https://gpu-box.lan:32455"
	if got := pickPrivateHost(cfg); got != "gpu-box.lan" {
		t.Fatalf("explicit internalAddress host=%q; want gpu-box.lan", got)
	}

	addrs := []net.Addr{
		&net.IPNet{IP: net.ParseIP("127.0.0.1"), Mask: net.CIDRMask(8, 32)},
		&net.IPNet{IP: net.ParseIP("169.254.10.20"), Mask: net.CIDRMask(16, 32)},
		&net.IPNet{IP: net.ParseIP("100.80.1.5"), Mask: net.CIDRMask(10, 32)},
		&net.IPNet{IP: net.ParseIP("192.168.1.42"), Mask: net.CIDRMask(24, 32)},
	}
	if got := selectBestPrivateIPv4(addrs); got != "192.168.1.42" {
		t.Fatalf("selectBestPrivateIPv4=%q; want 192.168.1.42", got)
	}

	tailscaleOnly := []net.Addr{
		&net.IPNet{IP: net.ParseIP("127.0.0.1"), Mask: net.CIDRMask(8, 32)},
		&net.IPNet{IP: net.ParseIP("169.254.10.20"), Mask: net.CIDRMask(16, 32)},
		&net.IPNet{IP: net.ParseIP("100.80.1.5"), Mask: net.CIDRMask(10, 32)},
	}
	if got := selectBestPrivateIPv4(tailscaleOnly); got != "100.80.1.5" {
		t.Fatalf("selectBestPrivateIPv4(tailscale)=%q; want 100.80.1.5", got)
	}
}

type fakeRetirement struct {
	done chan struct{}
	once sync.Once
	err  error
}

func newFakeRetirement() *fakeRetirement {
	return &fakeRetirement{done: make(chan struct{})}
}

func (f *fakeRetirement) finish(err error) {
	f.once.Do(func() {
		f.err = err
		close(f.done)
	})
}

func (f *fakeRetirement) EncoderDone() <-chan struct{} { return f.done }
func (f *fakeRetirement) EncoderErr() error            { return f.err }

type fakeHLSSession struct{ core.HLSSession }

type fakeRemoteWorker struct {
	mu       sync.Mutex
	hwEnc    string
	startErr error
	starts   int
	stopped  []string
	sessions map[string]*fakeRetirement
	closed   bool
}

func newFakeRemoteWorker(hwEnc string) *fakeRemoteWorker {
	return &fakeRemoteWorker{
		hwEnc:    hwEnc,
		sessions: map[string]*fakeRetirement{},
	}
}

func (w *fakeRemoteWorker) StartHLSOwned(_ context.Context, req core.HLSRequest) (core.HLSSession, core.EncoderRetirement, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.starts++
	if w.startErr != nil {
		return nil, nil, w.startErr
	}
	ret := newFakeRetirement()
	w.sessions[req.SessionID] = ret
	return fakeHLSSession{}, ret, nil
}

type fakeInputLease struct{}

func (fakeInputLease) ClaimInput(func(error)) error                      { return nil }
func (fakeInputLease) HeadersForInput(string) (map[string]string, error) { return nil, nil }
func (fakeInputLease) SealInput()                                        {}
func (fakeInputLease) InputDone() <-chan struct{}                        { return closedEncoderDone }
func (fakeInputLease) InputErr() error                                   { return nil }

func (w *fakeRemoteWorker) SupportsDistributedRequest(req core.HLSRequest) bool {
	return req.InputLease == nil && req.InputURL == ""
}
func (w *fakeRemoteWorker) DistributedHardwareEncoder(req core.HLSRequest) string {
	// Mirror transcode.Manager.supportsDistributedRequestFor, which rejects
	// execution-time gateway leases and input URLs during capability preflight.
	if req.InputLease != nil || req.InputURL != "" {
		return ""
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.hwEnc
}
func (w *fakeRemoteWorker) HWAccel() core.HWAccel {
	return core.HWAccel{Name: "nvenc", Encoders: []string{"h264_nvenc"}}
}
func (w *fakeRemoteWorker) EncodingCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := 0
	for _, r := range w.sessions {
		select {
		case <-r.done:
		default:
			n++
		}
	}
	return n
}
func (w *fakeRemoteWorker) Stop(sessionID string) {
	w.mu.Lock()
	w.stopped = append(w.stopped, sessionID)
	ret := w.sessions[sessionID]
	w.mu.Unlock()
	if ret != nil {
		ret.finish(nil)
	}
}
func (w *fakeRemoteWorker) UpdateConfig(config.Transcode)   {}
func (w *fakeRemoteWorker) SetPauseRetention(time.Duration) {}
func (w *fakeRemoteWorker) Close() error {
	w.mu.Lock()
	w.closed = true
	w.mu.Unlock()
	return nil
}

func TestSharedRemoteEncoderBudgetAndPreemption(t *testing.T) {
	cfg := config.Defaults(t.TempDir())
	cfg.Transcode.MaxTranscodes = 1
	cfg.Transcode.AcceptRemoteTranscodes = false

	var accepting atomic.Bool
	var hwWorking atomic.Bool
	hwWorking.Store(true)

	var workerBuilds atomic.Int32
	worker := newFakeRemoteWorker("h264_nvenc")

	// Simulate Slice 1's single-budget AcquireRemoteSlot(ctx, onPreempt).
	var slotMu sync.Mutex
	activeSlots := 0
	var lastPreempt func()
	releaseCh := make(chan struct{}, 8)

	acquireSlot := func(_ context.Context, onPreempt func()) (func(), error) {
		slotMu.Lock()
		defer slotMu.Unlock()
		if activeSlots >= 1 {
			return nil, transcode.ErrTooManyTranscodes
		}
		activeSlots++
		lastPreempt = onPreempt
		var once sync.Once
		return func() {
			once.Do(func() {
				slotMu.Lock()
				activeSlots--
				slotMu.Unlock()
				releaseCh <- struct{}{}
			})
		}, nil
	}

	enc := &sharedRemoteEncoder{
		cfgFunc: func() config.Config {
			c := cfg
			c.Transcode.AcceptRemoteTranscodes = accepting.Load()
			return c
		},
		hwWorkingFunc:   hwWorking.Load,
		acquireSlotFunc: acquireSlot,
		newWorkerFunc: func(config.Config) (remoteWorkerBackend, error) {
			workerBuilds.Add(1)
			return worker, nil
		},
	}
	defer enc.Close()

	videoReq := func(id string) core.HLSRequest {
		return core.HLSRequest{
			SessionID: id,
			Info: core.MediaInfo{
				Container: "mkv",
				Streams:   []core.StreamInfo{{Index: 0, Type: "video", Codec: "hevc"}},
			},
			Decision: core.Decision{
				Kind:       core.DecisionTranscode,
				VideoCodec: "h264",
				Container:  "mpegts",
			},
		}
	}
	// Mirror remotetranscode.Worker.start, which populates InputLease and InputURL
	// on StartHLSOwned calls after capability preflight.
	startReq := func(id string) core.HLSRequest {
		req := videoReq(id)
		req.InputLease = fakeInputLease{}
		req.InputURL = "http://127.0.0.1:45678/gateway"
		return req
	}
	assertRetiredDenial := func(t *testing.T, tok core.EncoderRetirement, label string) {
		t.Helper()
		if tok == nil {
			t.Fatalf("%s: returned nil retirement token; worker would stay permanently pending", label)
		}
		select {
		case <-tok.EncoderDone():
		default:
			t.Fatalf("%s: denial retirement token not closed", label)
		}
		if err := tok.EncoderErr(); err != nil {
			t.Fatalf("%s: denial retirement EncoderErr=%v; want nil", label, err)
		}
	}

	// 1. Lazy init: while AcceptRemoteTranscodes is OFF, zero workers are built
	// and all distributed calls refuse with a completed retirement token.
	if enc.SupportsDistributedRequest(videoReq("off")) {
		t.Fatal("SupportsDistributedRequest returned true while AcceptRemoteTranscodes=false")
	}
	if _, tok, err := enc.StartHLSOwned(context.Background(), startReq("off")); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("StartHLSOwned while OFF err=%v; want ErrNotAvailable", err)
	} else {
		assertRetiredDenial(t, tok, "StartHLSOwned while OFF")
	}
	if workerBuilds.Load() != 0 {
		t.Fatalf("worker built %d times while OFF; want 0", workerBuilds.Load())
	}

	// 2. Enable switch: worker initializes lazily once; hardware-only gate
	// rejects video requests when GPU encoder cannot encode them.
	accepting.Store(true)
	worker.mu.Lock()
	worker.hwEnc = ""
	worker.mu.Unlock()
	if enc.SupportsDistributedRequest(videoReq("cpu-only")) {
		t.Fatal("full server must not accept remote video transcode without hardware encoder")
	}
	if _, tok, err := enc.StartHLSOwned(context.Background(), startReq("cpu-only")); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("StartHLSOwned without hw encoder err=%v; want ErrNotAvailable", err)
	} else {
		assertRetiredDenial(t, tok, "StartHLSOwned without hw encoder")
	}
	worker.mu.Lock()
	worker.hwEnc = "h264_nvenc"
	worker.mu.Unlock()
	if !enc.SupportsDistributedRequest(videoReq("gpu-ok")) {
		t.Fatal("expected SupportsDistributedRequest=true with working hardware encoder")
	}
	if workerBuilds.Load() != 1 {
		t.Fatalf("worker builds=%d; want 1", workerBuilds.Load())
	}

	// 3. Single MaxTranscodes=1 budget: first remote start succeeds even with
	// gateway InputLease/InputURL populated; second is rejected immediately
	// without launching FFmpeg and returns a completed retirement token.
	_, tok1, err := enc.StartHLSOwned(context.Background(), startReq("s1"))
	if err != nil {
		t.Fatalf("first remote start failed: %v", err)
	}
	if _, tok, err := enc.StartHLSOwned(context.Background(), startReq("s2")); !errors.Is(err, transcode.ErrTooManyTranscodes) {
		t.Fatalf("second concurrent remote start err=%v; want ErrTooManyTranscodes", err)
	} else {
		assertRetiredDenial(t, tok, "second concurrent remote start")
	}
	worker.mu.Lock()
	startsAfterReject := worker.starts
	worker.mu.Unlock()
	if startsAfterReject != 1 {
		t.Fatalf("worker started %d times; rejected second request must not invoke worker", startsAfterReject)
	}

	// 4. Retiring s1 releases the remote slot cleanly.
	worker.Stop("s1")
	select {
	case <-releaseCh:
	case <-time.After(2 * time.Second):
		t.Fatal("remote slot was not released after session retirement")
	}
	select {
	case <-tok1.EncoderDone():
	default:
		t.Fatal("expected tok1 EncoderDone closed")
	}

	// 5. Local viewer preemption invokes onPreempt -> stops session -> releases slot.
	_, tok3, err := enc.StartHLSOwned(context.Background(), startReq("s3-preempt"))
	if err != nil {
		t.Fatalf("remote start after release failed: %v", err)
	}
	slotMu.Lock()
	preemptFn := lastPreempt
	slotMu.Unlock()
	if preemptFn == nil {
		t.Fatal("expected onPreempt callback")
	}
	preemptFn()
	select {
	case <-tok3.EncoderDone():
	case <-time.After(2 * time.Second):
		t.Fatal("preempted remote session did not retire")
	}
	select {
	case <-releaseCh:
	case <-time.After(2 * time.Second):
		t.Fatal("preempted remote slot was not released")
	}

	// 6. Worker start error immediately releases the acquired slot and returns
	// a completed retirement token when the worker returned none.
	worker.mu.Lock()
	worker.startErr = errors.New("ffmpeg boom")
	worker.mu.Unlock()
	if _, tok, err := enc.StartHLSOwned(context.Background(), startReq("s4-fail")); err == nil {
		t.Fatal("expected start failure")
	} else {
		assertRetiredDenial(t, tok, "worker start error")
	}
	select {
	case <-releaseCh:
	case <-time.After(2 * time.Second):
		t.Fatal("failed remote start did not release slot")
	}
	slotMu.Lock()
	remaining := activeSlots
	slotMu.Unlock()
	if remaining != 0 {
		t.Fatalf("activeSlots=%d after all sessions ended; want 0", remaining)
	}
}

func TestFullServerPrivateMemberAndEligibility(t *testing.T) {
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()

	var caps atomic.Value
	caps.Store(cluster.Caps{
		Transcode:              true,
		AcceptRemoteTranscodes: true,
		HardwareEncoderWorking: true,
	})

	c := cluster.NewSolo(cluster.Local{
		Identity: cluster.Identity{NodeID: "node-b"},
		Caps:     func() cluster.Caps { return caps.Load().(cluster.Caps) },
		Protocol: func() uint32 { return 1 },
	}, nil)
	a := &App{
		cfg:     cfg,
		cluster: c,
		deployment: &deploymentRuntime{
			autoManaged: true,
			settings:    clusterconfig.Deployment{ClockSkewMillis: 2000, ClockBoundKnown: true},
		},
	}
	self := c.Self()
	id := nodewire.Identity{Cluster: cfg.Get().Server.MachineIdentifier, NodeID: self.ID, Boot: self.Incarnation}
	ctx := context.Background()

	// Opted in + working HW encoder -> both MemberRole and Eligible pass.
	if err := a.privateMemberRole(ctx, id, config.RoleTranscode); err != nil {
		t.Fatalf("privateMemberRole when accepting: %v", err)
	}
	if err := a.privateEligible(ctx, id, config.RoleTranscode); err != nil {
		t.Fatalf("privateEligible when accepting: %v", err)
	}

	// Switch turned OFF: new admissions denied by privateEligible, while
	// privateMemberRole keeps existing sessions alive/retirable.
	caps.Store(cluster.Caps{
		Transcode:              true,
		AcceptRemoteTranscodes: false,
		HardwareEncoderWorking: true,
	})
	if err := a.privateMemberRole(ctx, id, config.RoleTranscode); err != nil {
		t.Fatalf("privateMemberRole should remain valid after switch OFF: %v", err)
	}
	if err := a.privateEligible(ctx, id, config.RoleTranscode); !errors.Is(err, nodewire.ErrDenied) {
		t.Fatalf("privateEligible with switch OFF err=%v; want ErrDenied", err)
	}

	// Hardware encoder stopped working: new admissions denied, member role stays valid.
	caps.Store(cluster.Caps{
		Transcode:              true,
		AcceptRemoteTranscodes: true,
		HardwareEncoderWorking: false,
	})
	if err := a.privateMemberRole(ctx, id, config.RoleTranscode); err != nil {
		t.Fatalf("privateMemberRole should remain valid when HW fails: %v", err)
	}
	if err := a.privateEligible(ctx, id, config.RoleTranscode); !errors.Is(err, nodewire.ErrDenied) {
		t.Fatalf("privateEligible without working HW err=%v; want ErrDenied", err)
	}

	// VideoTranscoding == "off": denied.
	caps.Store(cluster.Caps{
		Transcode:              true,
		AcceptRemoteTranscodes: true,
		HardwareEncoderWorking: true,
		VideoTranscoding:       "off",
	})
	if err := a.privateEligible(ctx, id, config.RoleTranscode); !errors.Is(err, nodewire.ErrDenied) {
		t.Fatalf("privateEligible with videoTranscoding=off err=%v; want ErrDenied", err)
	}

	// Specialist transcode node does NOT require AcceptRemoteTranscodes or HardwareEncoderWorking.
	specCluster := cluster.NewSolo(cluster.Local{
		Identity: cluster.Identity{NodeID: "spec-tx"},
		Roles:    config.NodeRoles{config.RoleTranscode},
		Caps:     func() cluster.Caps { return cluster.Caps{Transcode: true} },
		Protocol: func() uint32 { return 1 },
	}, nil)
	a.cluster = specCluster
	specSelf := specCluster.Self()
	specID := nodewire.Identity{Cluster: cfg.Get().Server.MachineIdentifier, NodeID: specSelf.ID, Boot: specSelf.Incarnation}
	if err := a.privateEligible(ctx, specID, config.RoleTranscode); err != nil {
		t.Fatalf("specialist transcode node should remain eligible without full-server flags: %v", err)
	}
}

func TestBuildClusterPlaybackExplicitFullDeploymentKeepsBaseOptions(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()

	c := cluster.NewSolo(cluster.Local{
		Identity: cluster.Identity{NodeID: "full-explicit"},
		Caps: func() cluster.Caps {
			return cluster.Caps{
				Transcode:              true,
				AcceptRemoteTranscodes: true,
				HardwareEncoderWorking: true,
			}
		},
		Protocol: func() uint32 { return 1 },
	}, nil)
	self := c.Self()
	id := nodewire.Identity{Cluster: cfg.Get().Server.MachineIdentifier, NodeID: self.ID, Boot: self.Incarnation}
	snap, err := issueAutoPrivateSnapshot(ctx, db, cfg, id, []string{"127.0.0.1"}, 2*time.Second)
	if err != nil {
		t.Fatalf("issueAutoPrivateSnapshot: %v", err)
	}
	guard, err := nodewire.NewGuard(snap, func(context.Context, nodewire.Identity, *x509.Certificate) error { return nil }, time.Now)
	if err != nil {
		t.Fatalf("NewGuard: %v", err)
	}

	tc := newTestTranscodeManagerForNodeControl(t, true)
	pb := newTicketTestPlayback(t, "mkv")
	a := &App{
		cfg:        cfg,
		db:         db,
		cluster:    c,
		log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		transcoder: tc,
		playback:   pb,
		users:      &auth.Service{},
		deployment: &deploymentRuntime{
			autoManaged: false, // explicit deployment file with full roles
			guard:       guard,
			settings: clusterconfig.Deployment{
				Roles:           config.NodeRoles{config.RoleServer, config.RoleSource, config.RoleTranscode, config.RoleDelivery, config.RoleBackground},
				LedgerCapacity:  64,
				Capacity:        2,
				ClockBoundKnown: true,
				ClockSkewMillis: 2000,
			},
		},
	}
	t.Cleanup(func() {
		for i := len(a.closers) - 1; i >= 0; i-- {
			a.closers[i]()
		}
	})

	// Explicit full deployment must preserve base options: no full-server offload,
	// no sharedRemoteEncoder, no RoleTranscode in runtime roles, no LocalRecovery.
	verifier := clusterplayback.NewVerifier()
	ledger, err := placement.New(db, placement.Options{AuthorityReady: a.privateClockReady, MaxSessions: 64, MaxLease: 10 * time.Minute, LockTimeout: 3 * time.Second}, verifier)
	if err != nil {
		t.Fatalf("placement.New: %v", err)
	}
	o, err := a.buildClusterPlaybackOptions(a.deployment, ledger)
	if err != nil {
		t.Fatalf("buildClusterPlaybackOptions(explicit full): %v", err)
	}
	wantRoles := config.NodeRoles{config.RoleServer, config.RoleSource, config.RoleDelivery, config.RoleBackground}
	if !slices.Equal(o.Roles, wantRoles) {
		t.Fatalf("explicit full Roles = %v, want %v (no RoleTranscode)", o.Roles, wantRoles)
	}
	if o.FullServerOffload {
		t.Fatal("explicit full FullServerOffload = true, want false")
	}
	if o.Encoder != nil || a.deployment.sharedEncoder != nil {
		t.Fatalf("explicit full wired shared remote encoder (o.Encoder=%v shared=%v), want nil", o.Encoder != nil, a.deployment.sharedEncoder != nil)
	}
	if o.LocalRecovery != nil || o.LocalAccepting != nil || o.LocalBusy != nil {
		t.Fatalf("explicit full wired offload callbacks (recovery=%v accepting=%v busy=%v), want all nil", o.LocalRecovery != nil, o.LocalAccepting != nil, o.LocalBusy != nil)
	}
	if o.Decide == nil {
		t.Fatal("explicit full Decide = nil, want local transcoder Decide")
	}

	// End-to-end buildClusterPlayback must also succeed with no sharedEncoder.
	if err := a.buildClusterPlayback(ctx, cfg.Read()); err != nil {
		t.Fatalf("buildClusterPlayback(explicit full): %v", err)
	}
	if a.deployment.sharedEncoder != nil {
		t.Fatal("buildClusterPlayback created sharedEncoder on explicit full deployment")
	}
	if a.deployment.playback == nil {
		t.Fatal("buildClusterPlayback did not initialize runtime")
	}

	// Defence in depth: on an explicit deployment, privateMemberRole and
	// privateEligible must exclude full servers for RoleTranscode even when
	// AcceptRemoteTranscodes and HardwareEncoderWorking are set.
	if err := a.privateMemberRole(ctx, id, config.RoleTranscode); !errors.Is(err, nodewire.ErrDenied) {
		t.Fatalf("explicit deployment privateMemberRole(full, RoleTranscode) = %v, want ErrDenied", err)
	}
	if err := a.privateEligible(ctx, id, config.RoleTranscode); !errors.Is(err, nodewire.ErrDenied) {
		t.Fatalf("explicit deployment privateEligible(full, RoleTranscode) = %v, want ErrDenied", err)
	}

	// Contrast: auto-managed full deployment wires full-server offload options.
	autoDep := &deploymentRuntime{
		autoManaged: true,
		guard:       guard,
		settings:    a.deployment.settings,
	}
	ao, err := a.buildClusterPlaybackOptions(autoDep, ledger)
	if err != nil {
		t.Fatalf("buildClusterPlaybackOptions(auto full): %v", err)
	}
	if !ao.FullServerOffload || !ao.Roles.Has(config.RoleTranscode) || ao.Encoder == nil || autoDep.sharedEncoder == nil || ao.LocalRecovery == nil || ao.LocalAccepting == nil || ao.LocalBusy == nil {
		t.Fatalf("auto full options missing offload wiring: FullServerOffload=%v roles=%v encoder=%v shared=%v recovery=%v accepting=%v busy=%v",
			ao.FullServerOffload, ao.Roles, ao.Encoder != nil, autoDep.sharedEncoder != nil, ao.LocalRecovery != nil, ao.LocalAccepting != nil, ao.LocalBusy != nil)
	}
}

type fakeCASealer struct {
	fp  string
	tag string
}

func (f fakeCASealer) KeyFingerprint() string { return f.fp }

func (f fakeCASealer) Seal(_ string, plain []byte) (string, error) {
	return f.tag + ":" + string(plain), nil
}

func (f fakeCASealer) Unseal(_ string, sealed string) ([]byte, error) {
	prefix := f.tag + ":"
	if !strings.HasPrefix(sealed, prefix) {
		return nil, errors.New("wrong credential key")
	}
	return []byte(strings.TrimPrefix(sealed, prefix)), nil
}

func TestClusterCARotationOnExpiryAndKeyChange(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	sealer1 := fakeCASealer{fp: "fp-key-1", tag: "k1"}

	t0 := time.Now().UTC().Truncate(time.Second)
	rec1, err := loadOrCreateClusterCARecord(ctx, db, sealer1, t0)
	if err != nil {
		t.Fatalf("initial CA create: %v", err)
	}
	if dur := rec1.cert.NotAfter.Sub(rec1.cert.NotBefore); dur < 89*24*time.Hour || dur > 91*24*time.Hour {
		t.Fatalf("CA validity = %s, want ~90d", dur)
	}

	// Issue a leaf signed by CA #1.
	id := nodewire.Identity{Cluster: "cluster-1", NodeID: "node-a", Boot: "boot-1"}
	snap1, err := issueAutoPrivateSnapshotAt(ctx, db, sealer1, id, []string{"127.0.0.1"}, 2*time.Second, t0)
	if err != nil {
		t.Fatalf("issue leaf 1: %v", err)
	}
	guard1, err := nodewire.NewGuard(snap1, func(context.Context, nodewire.Identity, *x509.Certificate) error { return nil }, time.Now)
	if err != nil {
		t.Fatalf("NewGuard leaf 1: %v", err)
	}
	tc1, err := guard1.ClientTLS(id, "127.0.0.1")
	if err != nil {
		t.Fatalf("ClientTLS leaf 1: %v", err)
	}
	leaf1, err := x509.ParseCertificate(tc1.Certificates[0].Certificate[0])
	if err != nil {
		t.Fatalf("parse leaf 1: %v", err)
	}

	// At t0 + 65 days (<30d remaining), CA renews with dual-root rollover
	// keeping CA #1 in rootsPEM so existing leaves remain valid.
	tRenew := t0.Add(65 * 24 * time.Hour)
	rec2, err := loadOrCreateClusterCARecord(ctx, db, sealer1, tRenew)
	if err != nil {
		t.Fatalf("CA renewal: %v", err)
	}
	if bytes.Equal(rec2.certPEM, rec1.certPEM) {
		t.Fatal("expected CA to rotate when fewer than 30 days remain")
	}
	poolRenew := x509.NewCertPool()
	if !poolRenew.AppendCertsFromPEM(rec2.rootsPEM) {
		t.Fatal("failed to parse renewed rootsPEM")
	}
	if _, err := leaf1.Verify(x509.VerifyOptions{
		Roots:       poolRenew,
		CurrentTime: leaf1.NotBefore.Add(time.Minute),
		KeyUsages:   []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}); err != nil {
		t.Fatalf("leaf signed by previous CA failed dual-root rollover verification: %v", err)
	}

	// Rotating the cluster credential key must rotate the CA immediately AND
	// drop prev_cert_pem so leaves signed under the old CA are no longer trusted.
	sealer2 := fakeCASealer{fp: "fp-key-2", tag: "k2"}
	rec3, err := loadOrCreateClusterCARecord(ctx, db, sealer2, tRenew.Add(time.Minute))
	if err != nil {
		t.Fatalf("CA key rotation: %v", err)
	}
	if bytes.Equal(rec3.certPEM, rec2.certPEM) {
		t.Fatal("expected CA to rotate immediately on credential key change")
	}
	if !bytes.Equal(rec3.rootsPEM, rec3.certPEM) {
		t.Fatal("expected credential key rotation to drop prev_cert_pem from rootsPEM")
	}
	poolRotated := x509.NewCertPool()
	if !poolRotated.AppendCertsFromPEM(rec3.rootsPEM) {
		t.Fatal("failed to parse rotated rootsPEM")
	}
	if _, err := leaf1.Verify(x509.VerifyOptions{
		Roots:       poolRotated,
		CurrentTime: leaf1.NotBefore.Add(time.Minute),
		KeyUsages:   []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}); err == nil {
		t.Fatal("leaf signed by old CA unexpectedly verified after credential key rotation")
	}
}

func TestResolveAutoPrivateTarget(t *testing.T) {
	ifaces := []netInterfaceInfo{
		{
			name:  "lo0",
			up:    true,
			loop:  true,
			addrs: []net.Addr{&net.IPNet{IP: net.ParseIP("127.0.0.1"), Mask: net.CIDRMask(8, 32)}},
		},
		{
			name:  "docker0",
			up:    true,
			addrs: []net.Addr{&net.IPNet{IP: net.ParseIP("172.17.0.1"), Mask: net.CIDRMask(16, 32)}},
		},
		{
			name:  "vmnet0",
			up:    true,
			addrs: []net.Addr{&net.IPNet{IP: net.ParseIP("192.168.56.1"), Mask: net.CIDRMask(24, 32)}},
		},
		{
			name:  "eth0",
			up:    true,
			addrs: []net.Addr{&net.IPNet{IP: net.ParseIP("192.168.1.42"), Mask: net.CIDRMask(24, 32)}},
		},
		{
			name:  "eth1",
			up:    true,
			addrs: []net.Addr{&net.IPNet{IP: net.ParseIP("10.20.30.40"), Mask: net.CIDRMask(24, 32)}},
		},
	}

	// 1. Default without advertised address prefers physical LAN over docker0/vmnet0.
	cfg := config.Defaults(t.TempDir())
	tgt := resolveAutoPrivateTargetFrom(cfg, nil, ifaces)
	if tgt.loopbackBlocked || tgt.bindIP != "192.168.1.42" || tgt.advertiseHost != "192.168.1.42" || tgt.port != 0 {
		t.Fatalf("default target = %+v, want bindIP/advertiseHost=192.168.1.42 port=0", tgt)
	}
	if strings.HasPrefix(tgt.listenAddr(), ":") {
		t.Fatalf("listenAddr() must never be wildcard, got %q", tgt.listenAddr())
	}

	// 2. Advertised cluster address is preferred over default interface order.
	tgtAdv := resolveAutoPrivateTargetFrom(cfg, []string{"http://10.20.30.40:32400"}, ifaces)
	if tgtAdv.bindIP != "10.20.30.40" || tgtAdv.advertiseHost != "10.20.30.40" {
		t.Fatalf("advertised target = %+v, want 10.20.30.40", tgtAdv)
	}

	// 3. Explicit server.bindAddress and server.privatePort are honored.
	cfgBind := config.Defaults(t.TempDir())
	cfgBind.Server.BindAddress = "10.20.30.40"
	cfgBind.Server.PrivatePort = 32455
	tgtBind := resolveAutoPrivateTargetFrom(cfgBind, nil, ifaces)
	if tgtBind.bindIP != "10.20.30.40" || tgtBind.listenAddr() != "10.20.30.40:32455" {
		t.Fatalf("explicit bind+port target = %+v listen=%q", tgtBind, tgtBind.listenAddr())
	}

	// 4. Loopback public bind without explicit internalAddress blocks offload.
	cfgLoop := config.Defaults(t.TempDir())
	cfgLoop.Server.BindAddress = "127.0.0.1"
	tgtLoop := resolveAutoPrivateTargetFrom(cfgLoop, []string{"http://192.168.1.42:32400"}, ifaces)
	if !tgtLoop.loopbackBlocked || tgtLoop.bindIP != "" {
		t.Fatalf("loopback without internalAddress = %+v, want loopbackBlocked=true bindIP=''", tgtLoop)
	}

	// 5. Loopback public bind WITH explicit internalAddress succeeds on single loopback IP.
	cfgLoopExplicit := config.Defaults(t.TempDir())
	cfgLoopExplicit.Server.BindAddress = "127.0.0.1"
	cfgLoopExplicit.Server.InternalAddress = "https://127.0.0.1:32555"
	tgtLoopExplicit := resolveAutoPrivateTargetFrom(cfgLoopExplicit, nil, ifaces)
	if tgtLoopExplicit.loopbackBlocked || tgtLoopExplicit.bindIP != "127.0.0.1" || tgtLoopExplicit.listenAddr() != "127.0.0.1:32555" {
		t.Fatalf("loopback with explicit internalAddress = %+v listen=%q", tgtLoopExplicit, tgtLoopExplicit.listenAddr())
	}
}

type fakeClusteredPG struct {
	cluster.Cluster
}

func (fakeClusteredPG) Mode() string { return cluster.ModePostgres }

func TestAutoPrivateSwitchOffPromise(t *testing.T) {
	t.Setenv(config.AcceptRemoteTranscodesEnv, "")
	ctx := context.Background()
	db := store.OpenTest(t)
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	if err := cfg.Update(func(c *config.Config) error {
		c.Server.InternalAddress = "https://127.0.0.1"
		c.Transcode.AcceptRemoteTranscodes = false
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	tc := newTestTranscodeManagerForNodeControl(t, true)
	pb := newTicketTestPlayback(t, "mkv")
	a := &App{
		cfg:        cfg,
		db:         db,
		log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		transcoder: tc,
		playback:   pb,
		users:      &auth.Service{},
		egress:     &egressIP{},
	}
	solo := cluster.NewSolo(cluster.Local{
		Identity: cluster.Identity{NodeID: "auto-node-a"},
		Caps:     a.nodeCaps,
		Protocol: a.privateProtocol,
	}, nil)
	a.cluster = fakeClusteredPG{Cluster: solo}

	a.prepareAutoPrivateRuntime(ctx)
	if a.deployment == nil || !a.deployment.autoManaged {
		t.Fatal("expected dormant autoManaged deploymentRuntime")
	}
	// Production frontends bind the delivery callback through the broker
	// (autoDistributedHLS.BindDelivery); activation requires it to be Ready.
	a.deployment.setDeliveryCallback(func(http.ResponseWriter, *http.Request, string) {})
	stop := a.startAutoPrivateSupervisor(ctx)
	defer stop()

	// Switch OFF across cluster: no CA row, no bound listener, protocol=0, no guard/playback.
	var caRows int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM cluster_private_ca`).Scan(&caRows); err != nil {
		t.Fatalf("count cluster_private_ca: %v", err)
	}
	if caRows != 0 {
		t.Fatalf("cluster_private_ca has %d rows while offload is off, want 0", caRows)
	}
	if addr := a.privateInternalAddress(); addr != "" {
		t.Fatalf("bound internal address = %q while offload is off, want empty", addr)
	}
	if proto := a.privateProtocol(); proto != 0 {
		t.Fatalf("privateProtocol() = %d while offload is off, want 0", proto)
	}
	if a.deployment.getGuard() != nil || a.deployment.getPlayback() != nil {
		t.Fatal("expected guard and playback to remain nil while offload is off")
	}

	// Flip switch ON: supervisor lazily creates CA, binds single-IP listener, and advertises internal address.
	if err := cfg.Update(func(c *config.Config) error {
		c.Transcode.AcceptRemoteTranscodes = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if a.privateInternalAddress() != "" && a.privateProtocol() == 1 && a.deployment.getGuard() != nil && a.deployment.getPlayback() != nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if addr := a.privateInternalAddress(); !strings.HasPrefix(addr, "https://127.0.0.1:") {
		t.Fatalf("expected bound loopback internal address after enabling offload, got %q", addr)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM cluster_private_ca`).Scan(&caRows); err != nil || caRows != 1 {
		t.Fatalf("cluster_private_ca count = %d (err=%v), want 1 after activation", caRows, err)
	}

	// Flip switch OFF: supervisor tears down listener and returns node to dormant state.
	if err := cfg.Update(func(c *config.Config) error {
		c.Transcode.AcceptRemoteTranscodes = false
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if a.privateInternalAddress() == "" && a.privateProtocol() == 0 && a.deployment.getGuard() == nil && a.deployment.getPlayback() == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if addr := a.privateInternalAddress(); addr != "" {
		t.Fatalf("bound internal address = %q after turning offload off, want empty", addr)
	}
	if proto := a.privateProtocol(); proto != 0 {
		t.Fatalf("privateProtocol() = %d after turning offload off, want 0", proto)
	}
	if a.deployment.getGuard() != nil || a.deployment.getPlayback() != nil {
		t.Fatal("expected guard and playback to be torn down after turning offload off")
	}
}
