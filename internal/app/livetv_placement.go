package app

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/lifecycle"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/stats"
	"github.com/braedonsaunders/ether/internal/store"
)

const liveTVPlacementLock = "live-tv-placement"

func (a *App) buildLiveTVRole(ctx context.Context, cfg config.Config) error {
	var err error
	if a.safety, err = safety.New(ctx, a.db); err != nil {
		return err
	}
	defer func() {
		a.closers = append(a.closers, a.safety.Close)
		if a.users != nil {
			a.closers = append(a.closers, a.users.Close)
		}
	}()
	a.libProfiles = newLibraryProfiles(a)
	a.applyOutbound(cfg)
	cfg.Cache = cfg.EffectiveCache()
	for _, build := range []func(context.Context, config.Config) error{
		a.buildCatalogue,
		a.buildIdentity,
		a.buildSessionEvents,
		a.buildPersonalization,
		a.buildSources,
		a.buildPlayback,
	} {
		if err := build(ctx, cfg); err != nil {
			return err
		}
	}
	a.safety.SetContextCatalogPolicy(a.catalog.VisibleForViewerContext, a.catalog.DiscoveryVisibleForViewerContext, a.catalog.PrepareVisibilityEvidence)
	a.safety.SetOwnerTags(a.catalog)
	a.buildUploadBudget()
	a.stats = stats.New(a.db, stats.Options{AsyncObservations: true, Availability: a.dbAvail, NodeID: a.clusterNodeID(), LiveSessions: a.placedViewingSessions, OwnsLiveSamples: a.liveTVWorkAllowed, Logger: a.log.With("component", "stats")})
	a.closers = append(a.closers, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = a.stats.Close(ctx)
		a.stats.WaitForShutdown()
	})
	if err := a.buildLiveTV(); err != nil {
		return err
	}
	a.extendRT = &extendRuntime{registry: extend.New(), tools: tools.NewCatalogue()}
	a.pluginsRT, err = a.buildPlugins(ctx, cfg)
	a.optionalStartup(ctx, "plugins", "Add-ons", err)
	a.buildDVRLibrary(ctx)
	if a.livetv != nil {
		a.liveTVOwnerHandler = a.livetv.Handler()
		a.liveTVOnAirHandler = a.onair.Handler()
	}
	a.cfg.SetNotifier(a.cluster)
	bus := a.clusterNode()
	a.users.SetBus(bus)
	a.safety.SetBus(bus)
	a.catalog.SetViewerRulesBus(bus)
	a.catalog.SetLibraryMembershipBus(bus)
	a.personalize.SetBus(bus)
	a.resolver.SetBus(bus)
	a.debrid.SetCluster(bus)
	a.closers = append(a.closers, func() {
		a.catalog.SetViewerRulesBus(nil)
		a.catalog.SetLibraryMembershipBus(nil)
		a.personalize.SetBus(nil)
		a.resolver.SetBus(nil)
		a.debrid.SetCluster(nil)
	})
	a.cfg.Subscribe(func(c config.Config) {
		a.applyOutbound(c)
		a.catalog.UpdateConfig(c.Catalog)
		a.llm.UpdateConfig(c.LLM)
		a.playback.SetConfig(c)
		if a.transcoder != nil {
			a.transcoder.UpdateConfig(c.Transcode)
		}
	})
	if a.deployment.autoManaged {
		return a.buildAutoSpecialistPrivate(ctx, cfg)
	}
	if err := a.buildPrivateCredentials(); err != nil {
		return err
	}
	return a.buildClusterPlayback(ctx, cfg)
}

func (a *App) liveTVWorkAllowed() bool {
	if !a.clustered() {
		return true
	}
	wanted, _ := a.liveTVWanted()
	return wanted && a.liveTVWorker.Load() && !a.dbAvail.Down()
}

// admitLiveTVWork binds provider operations and local owner requests to
// placement, including work started outside the private HTTP handler.
func (a *App) admitLiveTVWork(ctx context.Context) (context.Context, func(), error) {
	if !a.clustered() {
		return ctx, func() {}, nil
	}
	requests := a.liveTVRequests.Load()
	if requests == nil || !a.liveTVWorkAllowed() {
		return nil, nil, core.ErrNotAvailable
	}
	ctx, done, ok := requests.Enter(ctx)
	if !ok {
		return nil, nil, core.ErrNotAvailable
	}
	return ctx, done, nil
}

// liveTVWanted reports whether this node should serve Live TV. The saved
// dedicated node is a preference: while it is not a live placement candidate,
// full servers stand in for it with the shared lock, exactly as when Live TV
// runs on server nodes. The dedicated node takes the same lock exclusively,
// so the database never lets both serve at once.
func (a *App) liveTVWanted() (wanted, dedicated bool) {
	cfg := a.cfg.Get()
	if cfg.LiveTV.NodeID == "" {
		return cfg.Server.NodeRoles.FullServer(), false
	}
	if cfg.Server.NodeRoles.Has(config.RoleLiveTV) {
		return cfg.LiveTV.NodeID == a.cluster.Self().ID, true
	}
	return cfg.Server.NodeRoles.FullServer() && a.liveTVStandIn.Load(), false
}

// liveTVServedHere reports that this full server currently serves Live TV in
// place of an unavailable dedicated node. Requests then stay local instead of
// going to the dedicated node; they go there again once the local lock is
// released.
func (a *App) liveTVServedHere() bool {
	return a.liveTVStandIn.Load() && a.liveTVWorker.Load()
}

// liveTVDedicatedAvailable checks cluster membership for the saved dedicated
// node, using the same test that admitted it as a placement.
func liveTVDedicatedAvailable(nodes []cluster.Node, id string) bool {
	return id != "" && slices.ContainsFunc(nodes, func(n cluster.Node) bool {
		return n.ID == id && liveTVPlacementCandidate(n)
	})
}

// refreshLiveTVStandIn decides whether this full server should stand in for
// the dedicated node. A failed membership read keeps the previous decision:
// losing the database also loses the lock, and the placement loop stops.
func (a *App) refreshLiveTVStandIn(ctx context.Context) {
	cfg := a.cfg.Get()
	if cfg.LiveTV.NodeID == "" || !cfg.Server.NodeRoles.FullServer() {
		a.liveTVStandIn.Store(false)
		return
	}
	read, cancel := context.WithTimeout(ctx, time.Second)
	nodes, err := a.cluster.AllNodes(read)
	cancel()
	if err != nil {
		return
	}
	a.liveTVStandIn.Store(!liveTVDedicatedAvailable(nodes, cfg.LiveTV.NodeID))
}

func liveTVPlacementSupported(nodes []cluster.Node) bool {
	return !slices.ContainsFunc(nodes, func(n cluster.Node) bool {
		return n.ServerEligible() && !n.Caps.LiveTVPlacement
	})
}

func liveTVPlacementCandidate(n cluster.Node) bool {
	return n.Live && !n.Draining && n.Caps.LiveTVPlacement &&
		n.Caps.Roles.Validate() == nil && n.Caps.Roles.Has(config.RoleLiveTV) &&
		n.ProtocolVersion != 0 && n.InternalAddress != ""
}

// A ready specialist can fill an unset placement. The shared config update
// checks the current database value again so two candidates cannot overwrite
// each other or an owner's explicit selection.
func (a *App) autoAssignLiveTV(ctx context.Context) {
	cfg := a.cfg.Get()
	if cfg.LiveTV.NodeID != "" || cfg.LiveTV.ServerNodes || !cfg.SetupComplete ||
		!cfg.Server.NodeRoles.Has(config.RoleLiveTV) || a.privateProtocol() == 0 || a.dbAvail.Down() {
		return
	}
	self := a.cluster.Self().ID
	nodes, err := a.cluster.AllNodes(ctx)
	if err != nil || !liveTVPlacementSupported(nodes) || !slices.ContainsFunc(nodes, func(n cluster.Node) bool {
		return n.ID == self && liveTVPlacementCandidate(n)
	}) {
		return
	}
	if err := a.cfg.Update(func(c *config.Config) error {
		if c.LiveTV.NodeID == "" && !c.LiveTV.ServerNodes && c.SetupComplete {
			c.LiveTV.NodeID = self
		}
		return nil
	}); err != nil {
		a.log.Warn("assign Live TV worker", "error", err)
	}
}

// The default mode allows the existing local service on each full server. A
// dedicated worker takes the same lock exclusively, after those workers drain.
// Neither draining nor losing the chosen node removes the saved placement:
// while it is unavailable, full servers serve Live TV, and they hand it back
// when it returns.
func (a *App) startLiveTVPlacement(ctx context.Context) func() {
	if !a.clustered() || a.livetv == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		placer := &liveTVPlacer{a: a}
		defer placer.release()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			placer.step(ctx)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return func() { cancel(); <-done }
}

// liveTVPlacer owns this node's Live TV placement lock. Only the placement
// loop calls it; tests drive step directly.
type liveTVPlacer struct {
	a      *App
	unlock func()
}

// step reconciles this node's Live TV ownership with placement once.
func (p *liveTVPlacer) step(ctx context.Context) {
	a := p.a
	a.autoAssignLiveTV(ctx)
	a.refreshLiveTVStandIn(ctx)
	wanted, dedicated := a.liveTVWanted()
	if !wanted || a.dbAvail.Down() || p.drainReleased(dedicated) {
		p.release()
		a.liveTVLockWait.Store(false)
		return
	}
	if p.unlock != nil {
		return
	}
	attempt, cancel := context.WithTimeout(ctx, time.Second)
	release, acquired, err := store.TryWorkerSessionLock(attempt, a.db, liveTVPlacementLock, !dedicated)
	cancel()
	if err != nil {
		return
	}
	if !acquired {
		// Another node holds the lock: the dedicated node while it still
		// serves, or full servers that have not handed Live TV back yet.
		a.liveTVLockWait.Store(true)
		return
	}
	a.liveTVLockWait.Store(false)
	p.unlock = release
	a.liveTVRequests.Store(&lifecycle.Group{})
	a.liveTVWorker.Store(true)
	a.livetv.InvalidatePlacedGuide()
	a.livetv.ReconcileEnabled()
	a.onair.SetEnabled(a.livetv.Enabled())
	a.beatLiveTVPlacement()
}

// drainReleased lets a draining dedicated node hand Live TV over: it keeps
// the lock while it still has streams or recordings, then releases it and does
// not take it again until it stops draining.
func (p *liveTVPlacer) drainReleased(dedicated bool) bool {
	a := p.a
	if !dedicated || !a.nodeDraining() {
		return false
	}
	if p.unlock == nil {
		return true
	}
	sessions, recordings := a.livetv.ActiveWork()
	return sessions == 0 && recordings == 0
}

// release drains admitted Live TV work and gives up the placement lock.
func (p *liveTVPlacer) release() {
	if p.unlock == nil {
		return
	}
	a := p.a
	a.liveTVWorker.Store(false)
	requests := a.liveTVRequests.Swap(nil)
	var drained <-chan struct{}
	if requests != nil {
		drained = requests.Stop()
	}
	a.onair.SetEnabled(false)
	if drained != nil {
		<-drained
	}
	// Stop sessions after their admitted creators have exited.
	a.livetv.ReconcileEnabled()
	a.livetv.InvalidatePlacedGuide()
	p.unlock()
	p.unlock = nil
	a.beatLiveTVPlacement()
}

func (a *App) beatLiveTVPlacement() {
	if pg, ok := a.cluster.(*cluster.Postgres); ok {
		pg.Beat()
	}
}

// clusterLiveTVStatus describes Live TV placement for the Cluster page.
// NodeID is the saved dedicated node ("" runs Live TV on server nodes) and
// Available reports that it is serving. ServedBy lists the nodes serving Live
// TV now, and Sessions and Recordings add up their work. State is one of:
//   - "dedicated": the dedicated node serves Live TV;
//   - "serverNodes": server nodes serve Live TV, as chosen;
//   - "failover": the dedicated node is unavailable (Reason says why) and
//     ServedBy serve Live TV in its place;
//   - "handingOver": the dedicated node is draining and finishes its streams
//     and recordings before server nodes take over;
//   - "returning": the dedicated node is back and is taking Live TV over;
//   - "waiting": a node should serve Live TV but another node still holds
//     the placement lock (Waiting lists the nodes that cannot start);
//   - "unavailable": no node can serve Live TV (Reason says why);
//   - "unknown": membership could not be read.
type clusterLiveTVStatus struct {
	NodeID     string `json:"nodeId"`
	Available  bool   `json:"available"`
	Sessions   int    `json:"sessions"`
	Recordings int    `json:"recordings"`
	// HeartbeatAgeMS is the dedicated node's last heartbeat age; nil when it
	// has no membership row.
	HeartbeatAgeMS *int64   `json:"heartbeatAgeMs,omitempty"`
	ServedBy       []string `json:"servedBy"`
	Waiting        []string `json:"waiting,omitempty"`
	State          string   `json:"state"`
	// Reason is the dedicated node's problem: "offline", "draining",
	// "notReady" or "missing"; or "noServer" when nothing can serve.
	Reason string `json:"reason,omitempty"`
}

// describeLiveTVPlacement reads placement from membership alone, so every
// node reports the same answer.
func describeLiveTVPlacement(nodes []cluster.Node, selected string, now time.Time) clusterLiveTVStatus {
	st := clusterLiveTVStatus{NodeID: selected, ServedBy: []string{}}
	for _, n := range nodes {
		if n.Live && n.Caps.LiveTVWorker {
			st.ServedBy = append(st.ServedBy, n.ID)
			st.Sessions += n.Caps.LiveTVSessions
			st.Recordings += n.Caps.LiveTVRecordings
		} else if n.Live && n.Caps.LiveTVWaiting {
			st.Waiting = append(st.Waiting, n.ID)
		}
	}
	reason := ""
	if selected != "" {
		_, ok := findLiveTVWorker(nodes, selected, false)
		st.Available = ok
		if i := slices.IndexFunc(nodes, func(n cluster.Node) bool { return n.ID == selected }); i < 0 {
			reason = "missing"
		} else {
			n := nodes[i]
			age := n.LastSeenAge(now).Milliseconds()
			st.HeartbeatAgeMS = &age
			switch {
			case !n.Live:
				reason = "offline"
			case n.Draining:
				reason = "draining"
			case !liveTVPlacementCandidate(n):
				reason = "notReady"
			}
		}
		if ok {
			st.State = "dedicated"
			return st
		}
		if slices.Contains(st.ServedBy, selected) {
			// A draining dedicated node finishes its streams and
			// recordings before server nodes take over.
			st.State, st.Reason = "handingOver", reason
			return st
		}
		if reason == "" {
			// The dedicated node is a candidate again: server nodes hand
			// Live TV back and it takes the lock.
			st.State = "returning"
			return st
		}
	}
	switch {
	case len(st.ServedBy) > 0 && selected != "":
		st.State, st.Reason = "failover", reason
	case len(st.ServedBy) > 0:
		st.State = "serverNodes"
	case len(st.Waiting) > 0:
		st.State, st.Reason = "waiting", reason
	default:
		st.State, st.Reason = "unavailable", reason
		if reason == "" {
			st.Reason = "noServer"
		}
	}
	return st
}

func (a *App) setClusterLiveTVPlacement(w http.ResponseWriter, r *http.Request) {
	access, _ := admin.RequestAccess(r.Context())
	if !access.Owner {
		http.Error(w, "Access denied", http.StatusForbidden)
		return
	}
	if !a.clustered() || !a.cfg.Get().SetupComplete || !a.cfg.OperatorPolicy().Allows(operatorpolicy.LiveTV) {
		http.Error(w, "Live TV placement is unavailable", http.StatusConflict)
		return
	}
	var in struct {
		NodeID *string `json:"nodeId"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in); err != nil || in.NodeID == nil {
		http.Error(w, "Choose a Live TV node", http.StatusBadRequest)
		return
	}
	if id := *in.NodeID; id != "" {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		nodes, err := a.cluster.AllNodes(ctx)
		if err != nil {
			http.Error(w, "Could not check the cluster", http.StatusServiceUnavailable)
			return
		}
		if !liveTVPlacementSupported(nodes) {
			http.Error(w, "Update the other servers before placing Live TV", http.StatusConflict)
			return
		}
		if !slices.ContainsFunc(nodes, func(n cluster.Node) bool {
			return n.ID == id && liveTVPlacementCandidate(n)
		}) {
			http.Error(w, "The Live TV node is unavailable", http.StatusConflict)
			return
		}
	}
	if err := a.cfg.Update(func(c *config.Config) error {
		c.LiveTV.NodeID = *in.NodeID
		c.LiveTV.ServerNodes = *in.NodeID == ""
		return nil
	}); err != nil {
		http.Error(w, "Could not save Live TV placement", http.StatusServiceUnavailable)
		return
	}
	a.wakePrivateReconcile()
	w.WriteHeader(http.StatusNoContent)
}
