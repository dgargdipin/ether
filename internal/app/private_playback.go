package app

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterplayback"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nodewire"
	"github.com/braedonsaunders/ether/internal/placement"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/remotetranscode"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func (a *App) autoManagedPrivate() bool {
	return a != nil && a.deployment != nil && a.deployment.autoManaged
}

func (a *App) buildClusterPlaybackOptions(p *deploymentRuntime, ledger *placement.Service) (clusterplayback.Options, error) {
	return a.buildClusterPlaybackOptionsWithGuard(p, ledger, p.getGuard())
}

func (a *App) buildClusterPlaybackOptionsWithGuard(p *deploymentRuntime, ledger *placement.Service, guard *nodewire.Guard) (clusterplayback.Options, error) {
	self := a.cluster.Self()
	o := clusterplayback.Options{SurfacePolicy: sessionPolicy, Delivery: deliveryPolicy(), ProtocolSealer: a.cfg, ClockReady: a.privateClockReady, Bus: a.clusterNode(), DB: a.db, Guard: guard, Self: nodewire.Identity{Cluster: a.cfg.Get().Server.MachineIdentifier, NodeID: self.ID, Boot: self.Incarnation}, Roles: p.settings.Roles, Placement: ledger, Endpoint: a.privateEndpoint, MemberRole: a.privateMemberRole, Eligible: a.privateEligible, Capacity: p.settings.Capacity, ClockSkew: time.Duration(p.settings.ClockSkewMillis) * time.Millisecond, ClockBoundKnown: p.settings.ClockBoundKnown, OnTranscodeNodeChanged: a.recordPlayTranscodeNode}
	// Live TV supports direct playback even when FFmpeg is unavailable.
	o.LiveTVReady = a.livetv != nil && a.liveTVOwnerHandler != nil && a.liveTVOnAirHandler != nil
	o.AuthorRamp = func(q core.HLSRequest) core.HLSRequest {
		return transcode.AuthorDistributedRamp(q, a.cfg.Get().Transcode)
	}
	o.MediaServers = func(ctx context.Context) ([]nodewire.Identity, error) {
		nodes, err := a.cluster.Nodes(ctx)
		var ids []nodewire.Identity
		for _, n := range nodes {
			if n.Caps.Roles.Has(config.RoleServer) && !n.Draining {
				ids = append(ids, nodewire.Identity{Cluster: o.Self.Cluster, NodeID: n.ID, Boot: n.Incarnation})
			}
		}
		return ids, err
	}
	o.EncoderRPCDeadline = time.Duration(p.settings.EncoderRPCDeadlineMillis) * time.Millisecond
	o.EncoderFailureGrace = time.Duration(p.settings.EncoderFailureGraceMillis) * time.Millisecond
	o.EncoderSegmentWait = time.Duration(p.settings.EncoderSegmentWaitMillis) * time.Millisecond
	// The reviewed complete source/capability/start/observation chain preserves
	// bounded indexes without truncation. The same dedicated manager below owns
	// both real worker preflight and execution; all other extensions stay closed.
	capabilities := remotetranscode.Supported()
	capabilities.Keyframes = true
	capabilities.AuthoredRamp = true
	capabilities.CopyTimeline = true
	o.RemoteCapabilities, o.WorkerCapabilities = capabilities, capabilities
	if p.settings.Roles.FullServer() {
		roles := config.NodeRoles{config.RoleServer, config.RoleSource, config.RoleDelivery, config.RoleBackground}
		if p.autoManaged {
			if a.transcoder != nil {
				roles = config.NodeRoles{config.RoleServer, config.RoleSource, config.RoleTranscode, config.RoleDelivery, config.RoleBackground}
				shared := newSharedRemoteEncoder(a)
				p.mu.Lock()
				p.sharedEncoder = shared
				p.mu.Unlock()
				o.Encoder = shared
			}
			o.FullServerOffload = true
			o.LocalAccepting = a.localAcceptingRemoteTranscodes
			o.LocalBusy = a.localVideoEncoderBusy
			o.LocalRecovery = a.newLocalRecovery()
		}
		o.Roles = roles
		if local := a.activeTranscoder(); local != nil {
			o.Decide = local.Decide
			o.Hardware = local.HWAccel()
			o.HardwareFunc = local.HWAccel
		} else {
			o.Decide = directOnly{}.Decide
		}
	}
	if p.settings.Roles.Has(config.RoleSource) {
		if a.playback == nil || a.users == nil {
			return clusterplayback.Options{}, errors.New("source role requires playback and viewer authority")
		}
		o.SourcePolicy = a.privateSourcePolicy
		o.Playback = a.playback
		o.ActiveViewer = a.users.ActiveUser
		var err error
		o.SourceAccess, err = playback.NewSourceAccess(a.playback, 4096, 4096)
		if err != nil {
			return clusterplayback.Options{}, err
		}
	}
	if p.settings.Roles.Has(config.RoleTranscode) && !p.settings.Roles.FullServer() {
		if err := a.buildPrivateEncoder(a.cfg.Read()); err != nil {
			return clusterplayback.Options{}, err
		}
		if tc := p.encoder; tc != nil {
			o.Encoder = tc
			o.Decide = tc.Decide
			o.Hardware = tc.HWAccel()
			o.HardwareFunc = tc.HWAccel
		}
		if o.Encoder == nil {
			return clusterplayback.Options{}, errors.New("transcode role requires owned encoder lifecycle")
		}
	}
	if o.Decide == nil {
		o.Decide = directOnly{}.Decide
	}
	return o, nil
}

func (a *App) buildClusterPlayback(ctx context.Context, _ config.Config) error {
	p := a.deployment
	if p == nil || p.autoManaged {
		// Auto-managed full servers construct their playback runtime lazily
		// inside startAutoPrivateSupervisor only when offload is active.
		return nil
	}
	verifier := clusterplayback.NewVerifier()
	ledger, err := placement.New(a.db, placement.Options{AuthorityReady: a.privateClockReady, MaxSessions: p.settings.LedgerCapacity, MaxLease: 10 * time.Minute, LockTimeout: 3 * time.Second}, verifier)
	if err != nil {
		return err
	}
	if err := ledger.EnsureLedgerQuota(ctx); err != nil {
		return err
	}
	o, err := a.buildClusterPlaybackOptions(p, ledger)
	if err != nil {
		return err
	}
	runtime, err := clusterplayback.NewRuntime(o)
	if err != nil {
		return err
	}
	if err := verifier.Bind(runtime); err != nil {
		_ = runtime.Close()
		return err
	}
	p.mu.Lock()
	p.playback = runtime
	p.placement = ledger
	p.mu.Unlock()
	a.closers = append(a.closers, func() { _ = runtime.Close() })
	return a.buildSourceAdmin()
}

func (a *App) buildAutoClusterPlayback(ctx context.Context, p *deploymentRuntime, guard *nodewire.Guard) (*clusterplayback.Runtime, *placement.Service, *sharedRemoteEncoder, http.Handler, error) {
	verifier := clusterplayback.NewVerifier()
	ledger, err := placement.New(a.db, placement.Options{AuthorityReady: a.privateClockReady, MaxSessions: p.settings.LedgerCapacity, MaxLease: 10 * time.Minute, LockTimeout: 3 * time.Second}, verifier)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if err := ledger.EnsureLedgerQuota(ctx); err != nil {
		return nil, nil, nil, nil, err
	}
	o, err := a.buildClusterPlaybackOptionsWithGuard(p, ledger, guard)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	shared, _ := o.Encoder.(*sharedRemoteEncoder)
	cleanup := func(rt *clusterplayback.Runtime) {
		if rt != nil {
			_ = rt.Close()
		}
		if shared != nil {
			_ = shared.Close()
		}
	}
	runtime, err := clusterplayback.NewRuntime(o)
	if err != nil {
		cleanup(nil)
		return nil, nil, nil, nil, err
	}
	if err := verifier.Bind(runtime); err != nil {
		cleanup(runtime)
		return nil, nil, nil, nil, err
	}
	if shared != nil {
		shared.setPreemptNotify(runtime.NotifyEncoderPreempted)
	}
	if fn := p.getDeliveryCallback(); fn != nil {
		if err := runtime.BindDelivery(fn); err != nil {
			cleanup(runtime)
			return nil, nil, nil, nil, err
		}
	}
	if fn := p.getNeutralControlCallback(); fn != nil {
		if err := runtime.BindNeutralControl(fn); err != nil {
			cleanup(runtime)
			return nil, nil, nil, nil, err
		}
	}
	mediaBrowser, plex := p.getDeliveryHandlers()
	if mediaBrowser != nil {
		if err := runtime.BindMediaBrowserDelivery(mediaBrowser); err != nil {
			cleanup(runtime)
			return nil, nil, nil, nil, err
		}
	}
	if plex != nil {
		if err := runtime.BindPlexDelivery(plex); err != nil {
			cleanup(runtime)
			return nil, nil, nil, nil, err
		}
	}
	sourceAdmin, err := a.newSourceAdminHandler(p, guard)
	if err != nil {
		cleanup(runtime)
		return nil, nil, nil, nil, err
	}
	return runtime, ledger, shared, sourceAdmin, nil
}

func (a *App) privateMemberRole(ctx context.Context, id nodewire.Identity, role config.NodeRole) error {
	n, err := a.privateMember(ctx, id)
	if err != nil {
		return err
	}
	if !n.Caps.Roles.Has(role) || role == config.RoleTranscode && (!n.Caps.Transcode || (n.Caps.Roles.FullServer() && !a.autoManagedPrivate())) || !n.RemoteCompatible(1) {
		return nodewire.ErrDenied
	}
	return nil
}
func (a *App) privateEligible(ctx context.Context, id nodewire.Identity, role config.NodeRole) error {
	n, err := a.privateMember(ctx, id)
	if err != nil {
		return err
	}
	if n.Caps.Diagnostics != nil && n.Caps.Diagnostics.Clock != nil && !n.Caps.Diagnostics.Clock.Ready {
		return nodewire.ErrDenied
	}
	if id.NodeID == a.cluster.Self().ID && !a.privateClockReady() {
		return nodewire.ErrDenied
	}
	if n.Draining || id.NodeID == a.cluster.Self().ID && a.nodeDraining() || !n.Caps.Roles.Has(role) || !n.RemoteCompatible(1) {
		return nodewire.ErrDenied
	}
	if role == config.RoleTranscode {
		if !n.Caps.Transcode {
			return nodewire.ErrDenied
		}
		if n.Caps.Roles.FullServer() {
			if !a.autoManagedPrivate() || !n.Caps.AcceptRemoteTranscodes || !n.Caps.HardwareEncoderWorking || n.Caps.VideoTranscoding == "off" {
				return nodewire.ErrDenied
			}
		}
	}
	return nil
}

// reconcilePrivatePlacement changes only this process's authenticated target.
// Scope survives boots, so unresolved old encoders continue consuming capacity.
func (a *App) reconcilePrivatePlacement(ctx context.Context, observation *privateReadinessSnapshot) error {
	p := a.deployment
	if p == nil {
		return errors.New("private playback inactive")
	}
	self := a.cluster.Self()
	cfg := a.cfg.Get()
	id := nodewire.Identity{Cluster: cfg.Server.MachineIdentifier, NodeID: self.ID, Boot: self.Incarnation}
	if err := a.privateSelfReady(id, observation); err != nil {
		return err
	}
	// Delivery owns no encoder pool or placement authority. After the initial
	// empty target is registered, its ability to forward existing media does
	// not depend on repeating that write (or on the quota refresh deadline).
	if len(p.settings.Roles) == 1 && p.settings.Roles[0] == config.RoleDelivery && p.started.Load() {
		return nil
	}
	pb := p.getPlayback()
	pl := p.getPlacement()
	if pb == nil || pl == nil {
		return errors.New("private playback inactive")
	}
	var roles config.NodeRoles
	scopes := map[config.NodeRole][]string{}
	if p.settings.Roles.Has(config.RoleTranscode) && !p.settings.Roles.FullServer() && !a.nodeDraining() && pb.Ready() && p.quotaOpen.Load() && a.privateClockReady() {
		scope := p.settings.ResourceScope
		if scope == "" {
			scope = "node:" + self.ID
		}
		if err := pl.SetPool(ctx, scope, config.RoleTranscode, int64(p.settings.Capacity)); err != nil {
			observation.reason, observation.at = readinessPool, time.Now()
			observation.errorClass = privateReadinessError(err)
			observation.deadline, _ = ctx.Deadline()
			return err
		}
		roles = config.NodeRoles{config.RoleTranscode}
		scopes[config.RoleTranscode] = []string{scope}
	} else if p.autoManaged && p.settings.Roles.FullServer() && a.transcoder != nil && cfg.Transcode.AcceptRemoteTranscodes && !a.autoPrivateLoopbackBlocked(*cfg) && !cfg.Transcode.VideoTranscodingOff() && a.localHardwareEncoderWorking() && !a.nodeDraining() && pb.Ready() && p.quotaOpen.Load() && a.privateClockReady() {
		scope := p.settings.ResourceScope
		if scope == "" {
			scope = "node:" + self.ID
		}
		poolCap := a.fullServerRemotePoolCapacity()
		err := pl.SetPool(ctx, scope, config.RoleTranscode, poolCap)
		if err == nil {
			roles = config.NodeRoles{config.RoleTranscode}
			scopes[config.RoleTranscode] = []string{scope}
		} else if !errors.Is(err, placement.ErrCapacity) {
			// ErrCapacity occurs transiently when local encodes rise above the
			// remaining pool before preempted remote claims finish retiring; in
			// that window we simply withdraw from placement_targets without
			// degrading node readiness.
			observation.reason, observation.at = readinessPool, time.Now()
			observation.errorClass = privateReadinessError(err)
			observation.deadline, _ = ctx.Deadline()
			return err
		}
	}
	err := pl.SetTarget(ctx, placement.Target{NodeID: self.ID, Boot: self.Incarnation}, roles, scopes)
	observation.reason, observation.at = readinessTarget, time.Now()
	observation.errorClass = privateReadinessError(err)
	observation.deadline, _ = ctx.Deadline()
	return err
}

// privateSourcePolicy uses current durable viewer policy and cached item/parent
// facts. It never resolves providers or refreshes metadata on a byte request.
func (a *App) privateSourcePolicy(ctx context.Context, v *core.Viewer, s *core.PlaySession) error {
	if v == nil || s == nil || v.ID != s.UserID || a.safety == nil || a.catalog == nil {
		return core.ErrUnauthorized
	}
	fresh, err := a.safety.ConfirmPlayback(ctx, v, s.Client.Remote, time.Now())
	if err != nil || fresh == nil || fresh.ID != s.UserID {
		return core.ErrUnauthorized
	}
	visibility := experienceVisibility(a.safety, a.catalog.CachedGet, nil, nil, serverLibraries(a.spikeLibrary != nil))
	visibility.SectionFor = brokerSectionFor(visibility.SectionFor)
	if s.Client.Protocol != "" {
		ctx = core.WithLiveApp(ctx, string(s.Client.Protocol))
	}
	title, err := a.librarySessionTitle(ctx, fresh, s.Key, visibility, true, true)
	if err != nil || title == nil || (title.IsFutureRelease(time.Now()) && !a.catalog.HasPlaybackPin(title.Key) && !a.catalog.ArrLibraryDownloaded(ctx, title.Key)) {
		return core.ErrUnauthorized
	}
	return nil
}

func (a *App) refreshPrivateQuota(ctx context.Context) error {
	p := a.deployment
	pl := p.getPlacement()
	if p == nil || pl == nil {
		return errors.New("private placement inactive")
	}
	status, err := pl.LedgerStatus(ctx)
	open := err == nil && status.Matches && !status.Exhausted
	previous := p.quotaOpen.Swap(open)
	if err == nil {
		p.quota.Store(&runtimeQuotaSnapshot{SampledAt: time.Now().UTC(), Status: status})
	}
	if previous && !open {
		a.log.Warn("private placement ledger quota blocks new admissions; retained ownership unchanged", "capacity", status.Capacity, "used", status.Used, "retired", status.Retired)
	}
	return err
}
