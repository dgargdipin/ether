package app

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/netutil"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/clusterconfig"
	"github.com/braedonsaunders/ether/internal/clusterplayback"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/hoststat"
	"github.com/braedonsaunders/ether/internal/lane"
	"github.com/braedonsaunders/ether/internal/nodewire"
	"github.com/braedonsaunders/ether/internal/placement"
	"github.com/braedonsaunders/ether/internal/startup"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// privatePlayback separates the app lifecycle from remote operation ownership.
// Cleanup may block on backend retirement and never runs on Tick/heartbeat.
type privatePlayback interface {
	Handler() http.Handler
	Tick(context.Context) error
	Cleanup()
	Close() error
	Ready() bool
}

type deploymentRuntime struct {
	autoManaged            bool
	boundInternalAddr      atomic.Value
	mu                     sync.RWMutex
	sharedEncoder          *sharedRemoteEncoder
	reconcileWake          chan struct{}
	supervisorWake         chan struct{}
	vaultHandler           http.Handler
	sourceAdmin            http.Handler
	mediaBrowserHandler    http.Handler
	plexHandler            http.Handler
	deliveryCallback       func(http.ResponseWriter, *http.Request, string)
	neutralControlCallback func(context.Context, frontend.SessionAccess, string, string, frontend.Timeline, frontend.StreamRequest) (string, error)
	publicReady            atomic.Bool
	quotaOpen              atomic.Bool
	quota                  atomic.Pointer[runtimeQuotaSnapshot]
	encoder                *transcode.Manager
	placement              *placement.Service
	settings               clusterconfig.Deployment
	guard                  *nodewire.Guard
	playback               privatePlayback
	telemetry              *hoststat.NodeResources
	ready                  atomic.Bool
	started                atomic.Bool
	protocol               atomic.Uint32
	probes                 *http.Server
	probeListener          net.Listener
	probeDone              chan struct{}
	errors                 chan error
	closeOnce              sync.Once
	readinessLoss          atomic.Pointer[privateReadinessSnapshot]
	probeMu                sync.Mutex
	peerProbes             map[string]peerProbeEntry
}

func (p *deploymentRuntime) setBoundInternalAddr(addr string) {
	if p != nil {
		p.boundInternalAddr.Store(addr)
	}
}

func (p *deploymentRuntime) getBoundInternalAddr() string {
	if p == nil {
		return ""
	}
	v, _ := p.boundInternalAddr.Load().(string)
	return v
}

func (p *deploymentRuntime) getGuard() *nodewire.Guard {
	if p == nil {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.guard
}

func (p *deploymentRuntime) getPlayback() privatePlayback {
	if p == nil {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.playback
}

func (p *deploymentRuntime) getSharedEncoder() *sharedRemoteEncoder {
	if p == nil {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.sharedEncoder
}

func (p *deploymentRuntime) getPlacement() *placement.Service {
	if p == nil {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.placement
}

func (p *deploymentRuntime) getSourceAdmin() http.Handler {
	if p == nil {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.sourceAdmin
}

func (p *deploymentRuntime) getTelemetry() *hoststat.NodeResources {
	if p == nil {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.telemetry
}

func (p *deploymentRuntime) setAutoActive(
	guard *nodewire.Guard,
	playback privatePlayback,
	shared *sharedRemoteEncoder,
	ledger *placement.Service,
	sourceAdmin http.Handler,
	telemetry *hoststat.NodeResources,
) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.guard = guard
	p.playback = playback
	p.sharedEncoder = shared
	p.placement = ledger
	p.sourceAdmin = sourceAdmin
	p.telemetry = telemetry
	p.mu.Unlock()
}

func (p *deploymentRuntime) setDeliveryHandlers(mediaBrowser, plex http.Handler) {
	if p == nil {
		return
	}
	p.mu.Lock()
	if mediaBrowser != nil {
		p.mediaBrowserHandler = mediaBrowser
	}
	if plex != nil {
		p.plexHandler = plex
	}
	p.mu.Unlock()
}

func (p *deploymentRuntime) getDeliveryHandlers() (http.Handler, http.Handler) {
	if p == nil {
		return nil, nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.mediaBrowserHandler, p.plexHandler
}

func (p *deploymentRuntime) setDeliveryCallback(fn func(http.ResponseWriter, *http.Request, string)) {
	if p == nil || fn == nil {
		return
	}
	p.mu.Lock()
	p.deliveryCallback = fn
	p.mu.Unlock()
}

func (p *deploymentRuntime) getDeliveryCallback() func(http.ResponseWriter, *http.Request, string) {
	if p == nil {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.deliveryCallback
}

func (p *deploymentRuntime) setNeutralControlCallback(fn func(context.Context, frontend.SessionAccess, string, string, frontend.Timeline, frontend.StreamRequest) (string, error)) {
	if p == nil || fn == nil {
		return
	}
	p.mu.Lock()
	p.neutralControlCallback = fn
	p.mu.Unlock()
}

func (p *deploymentRuntime) getNeutralControlCallback() func(context.Context, frontend.SessionAccess, string, string, frontend.Timeline, frontend.StreamRequest) (string, error) {
	if p == nil {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.neutralControlCallback
}

func (a *App) wakePrivateReconcile() {
	if p := a.deployment; p != nil {
		if p.reconcileWake != nil {
			select {
			case p.reconcileWake <- struct{}{}:
			default:
			}
		}
		if p.supervisorWake != nil {
			select {
			case p.supervisorWake <- struct{}{}:
			default:
			}
		}
	}
}

func (a *App) prepareDeployment(ctx context.Context) error {
	path := os.Getenv("ETHER_DEPLOYMENT_FILE")
	if path == "" {
		return nil
	}
	d, err := clusterconfig.ReadDeployment(path)
	if err != nil {
		return err
	}
	if !d.Roles.FullServer() && !specialistSingletonRole(d.Roles) {
		return errors.New("specialist runtime is not yet enabled for this role set")
	}
	p := &deploymentRuntime{settings: d, errors: make(chan error, 3), probeDone: make(chan struct{}), reconcileWake: make(chan struct{}, 1)}
	a.deployment = p
	mux := http.NewServeMux()
	probe := func(healthy func() bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !healthy() {
				http.Error(w, "unavailable", 503)
				return
			}
			w.WriteHeader(200)
		}
	}
	mux.HandleFunc("GET /livez", probe(func() bool { return true }))
	mux.HandleFunc("GET /startupz", probe(p.started.Load))
	mux.HandleFunc("GET /readyz", probe(p.ready.Load))
	mux.HandleFunc("GET /admissionz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !a.privateAdmissionReady() {
			w.WriteHeader(503)
		}
		_ = json.NewEncoder(w).Encode(struct {
			Accepting bool                   `json:"accepting"`
			Reason    string                 `json:"reason,omitempty"`
			Ledger    *placement.QuotaStatus `json:"ledger,omitempty"`
		}{a.privateAdmissionReady(), a.privateAdmissionReason(), p.quotaStatus()})
	})
	p.probes = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 64 << 10}
	p.probeListener, err = net.Listen("tcp", d.ProbeListen)
	if err != nil {
		return errors.New("deployment: cannot bind probe listener")
	}
	go func() {
		defer close(p.probeDone)
		if err := p.probes.Serve(p.probeListener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			p.errors <- err
		}
	}()
	a.closers = append(a.closers, func() {
		p.closeOnce.Do(func() { p.ready.Store(false); p.protocol.Store(0); _ = p.probes.Close(); <-p.probeDone })
	})
	o, err := d.ProvisionOptions(a.opts.DataDir)
	if err != nil {
		return err
	}
	identity, err := cluster.LoadIdentity(a.opts.DataDir)
	if err != nil {
		return err
	}
	var local struct {
		Database struct {
			DeferMigrations bool   `json:"deferMigrations"`
			ResetSchema     string `json:"resetSchema"`
		} `json:"database"`
	}
	raw, readErr := os.ReadFile(filepath.Join(a.opts.DataDir, "config.json"))
	if readErr == nil {
		if json.Unmarshal(raw, &local) != nil {
			return errors.New("deployment: local settings are invalid")
		}
	} else if !os.IsNotExist(readErr) {
		return errors.New("deployment: cannot inspect local migration settings")
	}
	if local.Database.ResetSchema != "" {
		selected := config.Database{Driver: config.DatabasePostgres, URL: o.DatabaseURL, ResetSchema: local.Database.ResetSchema}
		o.DatabaseURL = selected.Effective(nil).URL
		if a.restoreApplied() && a.restored.Kind == "start_fresh" {
			o.Bootstrap = true
		}
	}
	o.MigrationGate = startupMigrationsGate(identity.NodeID, local.Database.DeferMigrations, clusterLiveAfter, time.Now)
	if err := clusterconfig.Provision(ctx, o); err != nil {
		return err
	}
	return nil
}

func (a *App) buildPrivateCredentials() error {
	p := a.deployment
	if p == nil || p.autoManaged {
		// Auto-managed full servers issue their CA and leaf certificates lazily
		// only once at least one node in the cluster enables remote transcodes.
		return nil
	}
	n := a.cluster.Self()
	self := nodewire.Identity{Cluster: a.cfg.Get().Server.MachineIdentifier, NodeID: n.ID, Boot: n.Incarnation}
	snapshot, err := issuePrivateSnapshot(p.settings, self)
	if err != nil {
		return err
	}
	p.guard, err = nodewire.NewGuard(snapshot, func(ctx context.Context, id nodewire.Identity, _ *x509.Certificate) error {
		_, err := a.privateMember(ctx, id)
		return err
	}, time.Now)
	if err != nil {
		return err
	}
	p.telemetry, err = a.newPrivateTelemetry(p.settings.CgroupV2Path)
	return err
}

func (a *App) newPrivateTelemetry(cgroupV2Path string) (*hoststat.NodeResources, error) {
	paths := []string{}
	cfg := a.cfg.Get()
	for _, path := range []string{cfg.Transcode.TempDir, cfg.Cache.Dir} {
		if path != "" {
			seen := false
			for _, old := range paths {
				if old == path {
					seen = true
				}
			}
			if !seen {
				paths = append(paths, path)
			}
		}
	}
	return hoststat.NewNodeResources(hoststat.NodeOptions{CgroupV2Path: cgroupV2Path, ScratchPaths: paths})
}

func (a *App) startPrivate(ctx context.Context) (func(), error) {
	p := a.deployment
	if p == nil {
		return func() {}, nil
	}
	if p.autoManaged {
		return a.startAutoPrivateSupervisor(ctx), nil
	}
	if p.playback == nil || !p.playback.Ready() {
		a.recordPrivateReadiness(privateReadinessSnapshot{reason: readinessRuntime})
		return nil, errors.New("deployment: compatible private playback services are not ready")
	}
	ln, err := net.Listen("tcp", p.settings.PrivateListen)
	if err != nil {
		return nil, errors.New("deployment: cannot bind private listener")
	}
	mux := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer, err := p.guard.Request(r)
		if err != nil {
			http.Error(w, "denied", 403)
			return
		}
		if strings.HasPrefix(r.URL.Path, liveTVWorkerPath) {
			a.receiveLiveTVWorker(w, r, peer)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/vela/v0/download/pd-") {
			a.receiveVelaDownload(w, r, peer)
			return
		}
		if p.vaultHandler != nil && strings.HasPrefix(r.URL.Path, "/private/vault/") {
			p.vaultHandler.ServeHTTP(w, r)
			return
		}
		if p.sourceAdmin != nil && r.URL.Path == "/cluster/runtime/source-admin" {
			p.sourceAdmin.ServeHTTP(w, r)
			return
		}
		p.playback.Handler().ServeHTTP(w, r)
	})
	srv := &http.Server{Handler: mux, TLSConfig: p.guard.ServerTLS(), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 64 << 10}
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	a.closers = append(a.closers, cancel)
	var workers sync.WaitGroup
	launch := func(f func()) { workers.Add(1); go func() { defer workers.Done(); f() }() }
	launch(func() {
		err := srv.Serve(tls.NewListener(netutil.LimitListener(ln, 256), srv.TLSConfig))
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			p.ready.Store(false)
			p.protocol.Store(0)
			a.recordPrivateReadiness(privateReadinessSnapshot{reason: readinessListener, errorClass: privateReadinessError(err)})
			select {
			case p.errors <- err:
			default:
			}
		}
	})
	launch(func() { _ = p.telemetry.Run(runCtx) })
	// Keep the short coordinator lease independent of source/encoder RPCs in
	// Tick and of placement/readiness reconciliation. A paused source may consume
	// their entire operation deadline while the server remains healthy.
	if coordinator, ok := p.playback.(interface{ MaintainCoordination(context.Context) error }); ok {
		launch(func() {
			ticker := time.NewTicker(250 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-runCtx.Done():
					return
				case <-ticker.C:
					op, cancel := context.WithTimeout(runCtx, time.Second)
					_ = coordinator.MaintainCoordination(op)
					cancel()
				}
			}
		})
	}

	// Recovery must get its own operation budget. Quota/placement readiness
	// writes can consume their full deadline during worker replacement; passing
	// that expired context to Tick prevents even the first encoder loss probe.
	launch(func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				op, cancel := context.WithTimeout(runCtx, 3*time.Second)
				_ = p.playback.Tick(op)
				cancel()
			}
		}
	})

	launch(func() {
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		var readiness privateReadinessWindow
		rotation := time.NewTicker(time.Hour)
		defer rotation.Stop()
		reconcile := func() {
			op, c := context.WithTimeout(runCtx, 3*time.Second)
			a.pollDrain(op)
			_ = a.refreshPrivateQuota(op)
			var observation privateReadinessSnapshot
			err := a.reconcilePrivatePlacement(op, &observation)
			c()
			// A successful startup/public listener can precede this first tick.
			if p.ready.Load() && readiness.failedAt.IsZero() {
				readiness.established = true
			}
			var serviceObservation privateReadinessSnapshot
			services := a.privateServicesReadyObserved(&serviceObservation)
			if !services {
				observation = serviceObservation
			} else if err == nil {
				observation = privateReadinessSnapshot{}
			}
			a.setPrivateReady(readiness.ready(time.Now(), err == nil, services, observation.reason), &observation)
			a.recordPrivateReadiness(observation)
		}
		for {
			select {
			case <-runCtx.Done():
				return
			case <-tick.C:
				reconcile()
			case <-p.reconcileWake:
				reconcile()
			case <-rotation.C:
				// Configuration/identity are immutable for this process. Only revalidated
				// issuer/root contents rotate; no caller document is applied at renewal.
				o, trustErr := p.settings.ProvisionOptions(a.opts.DataDir)
				if trustErr != nil || a.cfg.KeyFingerprint() != config.KeyFingerprint(o.Key) {
					p.ready.Store(false)
					p.protocol.Store(0)
					a.recordPrivateReadiness(privateReadinessSnapshot{reason: readinessIdentity, errorClass: privateReadinessError(trustErr)})
					select {
					case p.errors <- errors.New("deployment: mounted cluster identity changed"):
					default:
					}
					return
				}
				snap, err := issuePrivateSnapshot(p.settings, nodewire.Identity{Cluster: a.cfg.Get().Server.MachineIdentifier, NodeID: a.cluster.Self().ID, Boot: a.cluster.Self().Incarnation})
				if err == nil {
					err = p.guard.Replace(snap)
				}
				if err != nil {
					p.ready.Store(false)
					p.protocol.Store(0)
					a.recordPrivateReadiness(privateReadinessSnapshot{reason: readinessRotation, errorClass: privateReadinessError(err)})
					select {
					case p.errors <- errors.New("deployment: private credential rotation failed"):
					default:
					}
					return
				}
			}
		}
	})
	// A single independent cleanup executor bounds concurrency. It can wait for
	// source Close without blocking Tick, admission expiry or cluster heartbeat.
	launch(func() {
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-tick.C:
				p.playback.Cleanup()
			}
		}
	})
	initial, done := context.WithTimeout(runCtx, 3*time.Second)
	var observation privateReadinessSnapshot
	err = a.refreshPrivateQuota(initial)
	if err != nil {
		observation = privateReadinessSnapshot{reason: readinessQuota, at: time.Now(), errorClass: privateReadinessError(err)}
		observation.deadline, _ = initial.Deadline()
	}
	if err == nil {
		err = a.reconcilePrivatePlacement(initial, &observation)
	}
	done()
	if err != nil {
		a.recordPrivateReadiness(observation)
		cancel()
		_ = srv.Close()
		workers.Wait()
		return nil, err
	}
	if err := clusterconfig.WriteDrainControl(a.opts.DataDir, clusterconfig.DrainStatusFile, clusterconfig.DrainControl{Boot: a.cluster.Self().Incarnation, State: "running", Pending: -1}); err != nil {
		cancel()
		_ = srv.Close()
		workers.Wait()
		return nil, err
	}
	a.setPrivateReady(a.privateServicesReadyObserved(&observation), &observation)
	a.recordPrivateReadiness(observation)
	return func() {
		a.drainPrivate()
		p.protocol.Store(0)
		_ = p.playback.Close()
		p.ready.Store(false)
		a.recordPrivateReadiness(privateReadinessSnapshot{reason: readinessClosed})
		cancel()
		_ = srv.Close()
		workers.Wait()
	}, nil
}

// ---- auto-managed lazy private runtime supervisor ---------------------------

type autoPrivateInstance struct {
	target         autoPrivateTarget
	boundAddr      string
	srv            *http.Server
	cancel         context.CancelFunc
	workers        sync.WaitGroup
	listenerFailed atomic.Bool
	guard          *nodewire.Guard
	playback       privatePlayback
	shared         *sharedRemoteEncoder
	placement      *placement.Service
	sourceAdmin    http.Handler
	telemetry      *hoststat.NodeResources
}

func (a *App) clusterOffloadActive(ctx context.Context) (active bool, known bool) {
	if a.cfg == nil || a.cluster == nil {
		return false, true
	}
	cfg := a.cfg.Read()
	if a.autoPrivateLoopbackBlocked(cfg) {
		return false, true
	}
	if cfg.Transcode.AcceptRemoteTranscodes {
		return true, true
	}
	nodes, err := a.cluster.Nodes(ctx)
	if err != nil {
		return false, false
	}
	selfID := a.cluster.Self().ID
	for _, n := range nodes {
		if n.ID == selfID || !n.Live || n.Draining {
			continue
		}
		if n.Caps.Roles.FullServer() && n.Caps.AcceptRemoteTranscodes {
			return true, true
		}
	}
	return false, true
}

func (a *App) autoPrivateActiveWork(ctx context.Context, inst *autoPrivateInstance) bool {
	if inst == nil {
		return false
	}
	if inst.shared != nil && inst.shared.EncodingCount() > 0 {
		return true
	}
	if rt, ok := inst.playback.(interface {
		PendingDetails(context.Context) (clusterplayback.ResponsibilityCounts, error)
	}); ok {
		counts, err := rt.PendingDetails(ctx)
		if err != nil || counts.Total() > 0 {
			return true
		}
	}
	return false
}

func (a *App) activateAutoPrivateRuntime(ctx context.Context, p *deploymentRuntime) (*autoPrivateInstance, error) {
	cfg := a.cfg.Read()
	target := a.resolveAutoPrivateTarget(ctx, cfg)
	if target.loopbackBlocked || target.bindIP == "" {
		return nil, nil
	}

	// Enable pairwise placement clock bound only while participating in offload.
	if pg, ok := a.cluster.(*cluster.Postgres); ok {
		clockCtx, clockCancel := context.WithTimeout(ctx, 4*time.Second)
		pg.SetClockBound(clockCtx, time.Duration(p.settings.ClockSkewMillis)*time.Millisecond, p.settings.ClockBoundKnown)
		clockCancel()
	}
	resetClock := func() {
		if pg, ok := a.cluster.(*cluster.Postgres); ok {
			rc, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			pg.SetClockBound(rc, 0, false)
			cancel()
		}
	}

	snapCtx, snapCancel := context.WithTimeout(ctx, 10*time.Second)
	snapshot, err := a.issueAutoSnapshot(snapCtx, target)
	snapCancel()
	if err != nil {
		resetClock()
		return nil, err
	}
	guard, err := nodewire.NewGuard(snapshot, func(ctx context.Context, id nodewire.Identity, _ *x509.Certificate) error {
		_, err := a.privateMember(ctx, id)
		return err
	}, time.Now)
	if err != nil {
		resetClock()
		return nil, err
	}
	telemetry, err := a.newPrivateTelemetry(p.settings.CgroupV2Path)
	if err != nil {
		resetClock()
		return nil, err
	}
	runtime, ledger, shared, sourceAdmin, err := a.buildAutoClusterPlayback(ctx, p, guard)
	if err != nil {
		resetClock()
		return nil, err
	}
	if !runtime.Ready() {
		_ = runtime.Close()
		if shared != nil {
			_ = shared.Close()
		}
		resetClock()
		return nil, errors.New("auto private runtime not ready")
	}

	// Bind ONLY to the chosen single private IP (never wildcard :0).
	ln, err := net.Listen("tcp", target.listenAddr())
	if err != nil {
		_ = runtime.Close()
		if shared != nil {
			_ = shared.Close()
		}
		resetClock()
		return nil, err
	}
	boundAddr := ""
	if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok && tcpAddr.Port > 0 {
		host := target.advertiseHost
		if host == "" {
			host = target.bindIP
		}
		boundAddr = "https://" + net.JoinHostPort(host, strconv.Itoa(tcpAddr.Port))
	}

	inst := &autoPrivateInstance{
		target:      target,
		boundAddr:   boundAddr,
		guard:       guard,
		playback:    runtime,
		shared:      shared,
		placement:   ledger,
		sourceAdmin: sourceAdmin,
		telemetry:   telemetry,
	}

	mux := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer, err := guard.Request(r)
		if err != nil {
			http.Error(w, "denied", 403)
			return
		}
		if strings.HasPrefix(r.URL.Path, liveTVWorkerPath) {
			a.receiveLiveTVWorker(w, r, peer)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/vela/v0/download/pd-") {
			a.receiveVelaDownload(w, r, peer)
			return
		}
		if sourceAdmin != nil && r.URL.Path == "/cluster/runtime/source-admin" {
			sourceAdmin.ServeHTTP(w, r)
			return
		}
		runtime.Handler().ServeHTTP(w, r)
	})
	inst.srv = &http.Server{
		Handler:           mux,
		TLSConfig:         guard.ServerTLS(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}

	p.setAutoActive(guard, runtime, shared, ledger, sourceAdmin, telemetry)
	p.setBoundInternalAddr(boundAddr)
	p.resetPeerReachability()

	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	inst.cancel = cancel
	launch := func(f func()) {
		inst.workers.Add(1)
		go func() { defer inst.workers.Done(); f() }()
	}

	launch(func() {
		err := inst.srv.Serve(tls.NewListener(netutil.LimitListener(ln, 256), inst.srv.TLSConfig))
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			inst.listenerFailed.Store(true)
			p.ready.Store(false)
			p.protocol.Store(0)
			a.recordPrivateReadiness(privateReadinessSnapshot{reason: readinessListener, errorClass: privateReadinessError(err)})
			if a.log != nil {
				a.log.Warn("auto private listener stopped; continuing with local transcoding", "err", err)
			}
			a.wakePrivateReconcile()
		}
	})
	launch(func() { _ = telemetry.Run(runCtx) })
	if coordinator, ok := any(runtime).(interface{ MaintainCoordination(context.Context) error }); ok {
		launch(func() {
			ticker := time.NewTicker(250 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-runCtx.Done():
					return
				case <-ticker.C:
					op, c := context.WithTimeout(runCtx, time.Second)
					_ = coordinator.MaintainCoordination(op)
					c()
				}
			}
		})
	}
	launch(func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				op, c := context.WithTimeout(runCtx, 3*time.Second)
				_ = runtime.Tick(op)
				c()
			}
		}
	})
	launch(func() {
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		var readiness privateReadinessWindow
		rotation := time.NewTicker(time.Hour)
		defer rotation.Stop()
		reconcile := func() {
			op, c := context.WithTimeout(runCtx, 3*time.Second)
			_ = a.refreshPrivateQuota(op)
			var observation privateReadinessSnapshot
			err := a.reconcilePrivatePlacement(op, &observation)
			c()
			if p.ready.Load() && readiness.failedAt.IsZero() {
				readiness.established = true
			}
			var serviceObservation privateReadinessSnapshot
			services := a.privateServicesReadyObserved(&serviceObservation)
			if !services {
				observation = serviceObservation
			} else if err == nil {
				observation = privateReadinessSnapshot{}
			}
			a.setPrivateReady(readiness.ready(time.Now(), err == nil, services, observation.reason), &observation)
			a.recordPrivateReadiness(observation)
		}
		for {
			select {
			case <-runCtx.Done():
				return
			case <-tick.C:
				reconcile()
			case <-p.reconcileWake:
				reconcile()
			case <-rotation.C:
				rotCtx, rotCancel := context.WithTimeout(runCtx, 5*time.Second)
				snap, err := a.issueAutoSnapshot(rotCtx, target)
				rotCancel()
				if err == nil {
					err = guard.Replace(snap)
				}
				if err != nil {
					if a.log != nil {
						a.log.Warn("auto private credential rotation failed", "err", err)
					}
					a.recordPrivateReadiness(privateReadinessSnapshot{reason: readinessRotation, errorClass: privateReadinessError(err)})
				}
			}
		}
	})
	launch(func() {
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-tick.C:
				runtime.Cleanup()
			}
		}
	})
	launch(func() {
		lastProbed := map[string]time.Time{}
		probeOnce := func() {
			op, c := context.WithTimeout(runCtx, 5*time.Second)
			a.probeAutoPrivatePeers(op, lastProbed)
			c()
		}
		probeOnce()
		tick := time.NewTicker(15 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-tick.C:
				probeOnce()
			}
		}
	})

	initial, done := context.WithTimeout(runCtx, 3*time.Second)
	var observation privateReadinessSnapshot
	err = a.refreshPrivateQuota(initial)
	if err != nil {
		observation = privateReadinessSnapshot{reason: readinessQuota, at: time.Now(), errorClass: privateReadinessError(err)}
		observation.deadline, _ = initial.Deadline()
	}
	if err == nil {
		err = a.reconcilePrivatePlacement(initial, &observation)
	}
	done()
	if err != nil {
		a.setPrivateReady(false, &observation)
		a.recordPrivateReadiness(observation)
		if a.log != nil {
			a.log.Debug("auto private runtime initial placement reconcile deferred; background reconcile will retry", "err", err)
		}
	} else {
		a.setPrivateReady(a.privateServicesReadyObserved(&observation), &observation)
		a.recordPrivateReadiness(observation)
	}
	if beat, ok := a.cluster.(interface{ Beat() }); ok {
		beat.Beat()
	}
	if a.log != nil {
		a.log.Info("auto private runtime activated", "bind", target.listenAddr(), "address", boundAddr)
	}
	return inst, nil
}

func (a *App) deactivateAutoPrivateRuntime(p *deploymentRuntime, inst *autoPrivateInstance) {
	if inst == nil {
		return
	}
	p.ready.Store(false)
	p.protocol.Store(0)
	p.setBoundInternalAddr("")
	p.resetPeerReachability()

	if inst.placement != nil && a.cluster != nil {
		self := a.cluster.Self()
		clearCtx, clearCancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = inst.placement.SetTarget(clearCtx, placement.Target{NodeID: self.ID, Boot: self.Incarnation}, nil, nil)
		clearCancel()
	}

	p.setAutoActive(nil, nil, nil, nil, nil, nil)

	if inst.playback != nil {
		_ = inst.playback.Close()
	}
	if inst.shared != nil {
		_ = inst.shared.Close()
	}
	if inst.cancel != nil {
		inst.cancel()
	}
	if inst.srv != nil {
		_ = inst.srv.Close()
	}
	inst.workers.Wait()

	if pg, ok := a.cluster.(*cluster.Postgres); ok {
		rc, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		pg.SetClockBound(rc, 0, false)
		cancel()
		pg.Beat()
	}
	a.notifyNodeControlChanged()
	if a.log != nil {
		a.log.Info("auto private runtime deactivated")
	}
}

func (a *App) startAutoPrivateSupervisor(ctx context.Context) func() {
	p := a.deployment
	if p.supervisorWake == nil {
		p.supervisorWake = make(chan struct{}, 1)
	}
	wake := func() {
		select {
		case p.supervisorWake <- struct{}{}:
		default:
		}
	}

	supCtx, supCancel := context.WithCancel(context.WithoutCancel(ctx))
	a.closers = append(a.closers, supCancel)

	var inst *autoPrivateInstance
	// If offload is already enabled in the cluster at boot (e.g. local switch
	// ON or accepting peer already live), activate synchronously before
	// returning so startup ordering matches pre-lazy behavior.
	initCtx, initCancel := context.WithTimeout(supCtx, 8*time.Second)
	if want, known := a.clusterOffloadActive(initCtx); known && want {
		activated, err := a.activateAutoPrivateRuntime(initCtx, p)
		if err != nil {
			if a.log != nil {
				a.log.Warn("auto private runtime activation failed; continuing with local transcoding", "err", err)
			}
		} else {
			inst = activated
		}
	}
	initCancel()

	var unsubs []func()
	if a.cluster != nil {
		unsubs = append(unsubs, a.cluster.Subscribe(cluster.TopicMembers, func([]byte) { wake() }))
		unsubs = append(unsubs, a.cluster.Subscribe(privateOffloadStateTopic, func([]byte) { wake() }))
		unsubs = append(unsubs, a.cluster.Subscribe(privateReachabilityTopic, func(payload []byte) {
			var report privateReachabilityReport
			if json.Unmarshal(payload, &report) != nil {
				return
			}
			self := a.cluster.Self()
			if p.recordPeerReachability(self.ID, self.Incarnation, p.getBoundInternalAddr(), report, time.Now()) {
				a.notifyNodeControlChanged()
			}
		}))
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			for _, u := range unsubs {
				u()
			}
			if inst != nil {
				a.drainPrivate()
				a.deactivateAutoPrivateRuntime(p, inst)
				inst = nil
			}
		}()

		tick := time.NewTicker(2 * time.Second)
		defer tick.Stop()
		reconcileSupervisor := func() {
			op, c := context.WithTimeout(supCtx, 5*time.Second)
			defer c()
			want, known := a.clusterOffloadActive(op)
			if !known {
				return
			}
			if !want {
				if inst != nil && !a.autoPrivateActiveWork(op, inst) {
					a.deactivateAutoPrivateRuntime(p, inst)
					inst = nil
				}
				return
			}
			if inst == nil {
				activated, err := a.activateAutoPrivateRuntime(op, p)
				if err != nil {
					if a.log != nil {
						a.log.Warn("auto private runtime activation failed; will retry", "err", err)
					}
					return
				}
				inst = activated
				return
			}
			// While active, react to listener failure or config target changes
			// (server.privatePort, server.bindAddress, server.internalAddress)
			// once no in-flight remote streams are active.
			wantTarget := a.resolveAutoPrivateTarget(op, a.cfg.Read())
			targetChanged := wantTarget.loopbackBlocked ||
				wantTarget.bindIP != inst.target.bindIP ||
				wantTarget.advertiseHost != inst.target.advertiseHost ||
				wantTarget.port != inst.target.port
			if (inst.listenerFailed.Load() || targetChanged) && !a.autoPrivateActiveWork(op, inst) {
				a.deactivateAutoPrivateRuntime(p, inst)
				inst = nil
				if !wantTarget.loopbackBlocked {
					activated, err := a.activateAutoPrivateRuntime(op, p)
					if err != nil {
						if a.log != nil {
							a.log.Warn("auto private runtime rebind failed; will retry", "err", err)
						}
						return
					}
					inst = activated
				}
			}
		}

		for {
			select {
			case <-supCtx.Done():
				return
			case <-tick.C:
				reconcileSupervisor()
			case <-p.supervisorWake:
				reconcileSupervisor()
			}
		}
	}()

	var stopOnce sync.Once
	return func() {
		stopOnce.Do(func() {
			supCancel()
			<-done
		})
	}
}

func (a *App) privateProtocol() uint32 {
	if a.deployment == nil {
		return 0
	}
	return a.deployment.protocol.Load()
}
func (a *App) privateErrors() <-chan error {
	if a.deployment == nil || a.deployment.autoManaged {
		return nil
	}
	return a.deployment.errors
}

func (a *App) runSpecialist(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	a.bindRestart(ctx, cancel)
	// A specialist has no public listener to wait for.
	a.nowListening()
	defer a.stopCluster()
	var background backgroundGroup
	defer a.stopStep("background jobs", startup.StopWork{Kind: "jobs"}, background.Wait)
	defer cancel()
	if a.load != nil {
		background.start(func() { a.load.Run(ctx) })
	}
	if err := a.startCluster(ctx); err != nil {
		return err
	}
	stopPlacement := a.startLiveTVPlacement(ctx)
	defer a.stopStep("live TV placement", startup.StopWork{Kind: "live_tv"}, stopPlacement)
	if a.stats != nil {
		background.start(func() { a.stats.Run(ctx) })
	}
	background.start(func() { lane.Run(ctx, a.log.With("component", "lane")) })
	if !a.cfg.Get().Server.NodeRoles.Has(config.RoleLiveTV) {
		background.start(func() { debrid.RunClaimShadow(ctx, a.log.With("component", "debrid")) })
	}
	background.start(func() { a.runNodeControl(ctx) })
	if a.fetcher != nil {
		background.start(func() { a.runBudgets(ctx) })
		background.start(func() { a.runEgress(ctx) })
	}
	stop, err := a.startPrivate(ctx)
	if err != nil {
		return err
	}
	defer a.stopStep("private services", startup.StopWork{Kind: "services"}, stop)
	if front := a.opts.front; front != nil && front.bound() {
		a.front.Store(front)
		h := a.specialistProbeHandler()
		front.open(h, h)
		defer a.drainHTTP(front, 5*time.Second)
	}
	if a.cache != nil {
		background.start(func() { a.cache.RunAccounting(ctx) })
	}
	if a.mediaFiles != nil && !a.cfg.Get().Server.NodeRoles.Has(config.RoleLiveTV) {
		background.start(func() { a.importLegacyMediaFiles(ctx) })
	}

	select {
	case <-ctx.Done():
		return a.runResult()
	case err := <-a.clusterFatal:
		return err
	case err := <-a.privateErrors():
		return err
	}
}

// Public-role admission becomes ready only after the actual public listener and
// its complete handler have been installed. Private-only workers need no public
// frontend. Transient health loss does not clear the completed startup probe.
func (a *App) privateServicesReady() bool {
	return a.privateServicesReadyObserved(nil)
}

func (a *App) privateServicesReadyObserved(observation *privateReadinessSnapshot) bool {
	if observation != nil {
		observation.reason, observation.at = readinessRuntime, time.Now()
		observation.errorClass, observation.deadline = "none", time.Time{}
	}
	p := a.deployment
	pb := p.getPlayback()
	if p == nil || pb == nil || !pb.Ready() {
		return false
	}
	if observation != nil {
		observation.reason = readinessPublic
	}
	ready := !(p.settings.Roles.Has(config.RoleServer) || p.settings.Roles.Has(config.RoleDelivery)) || p.publicReady.Load()
	if ready && observation != nil {
		*observation = privateReadinessSnapshot{}
	}
	return ready
}
func (a *App) markPublicReady() {
	a.serving.Store(true)
	a.nowListening()
	if p := a.deployment; p != nil {
		p.publicReady.Store(true)
		if a.privateServicesReady() {
			var observation privateReadinessSnapshot
			a.setPrivateReady(true, &observation)
			a.recordPrivateReadiness(observation)
		}
		a.wakePrivateReconcile()
		return
	}
	if a.clustered() {
		if beat, ok := a.cluster.(interface{ Beat() }); ok {
			beat.Beat()
		}
	}
}

// Advertise the usable service before admitting public traffic. A fresh boot
// starts with protocol zero in membership; local listener readiness alone does
// not make that boot an authorized media peer on another server.
func (a *App) setPrivateReady(usable bool, observation *privateReadinessSnapshot) {
	p := a.deployment
	if !usable {
		p.ready.Store(false)
		p.protocol.Store(0)
		return
	}
	p.protocol.Store(1)
	published := a.cluster.Mode() == cluster.ModeSolo
	if receipt, ok := a.cluster.(interface {
		PublishedProtocol(uint32) bool
		Beat()
	}); ok {
		published = receipt.PublishedProtocol(1)
		if !published {
			receipt.Beat()
		}
	}
	if !published {
		p.ready.Store(false)
		*observation = privateReadinessSnapshot{reason: readinessPublication, at: time.Now()}
		return
	}
	p.started.Store(true)
	p.ready.Store(true)
}
