package app

import (
	"context"
	"net/http"

	"github.com/braedonsaunders/ether/internal/clusterplayback"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/episodeorder"
	"github.com/braedonsaunders/ether/internal/nodewire"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/safety"
)

// buildServerRole constructs the real browse/control graph and remote playback
// broker. Provider transports, caches and local encoders are absent. This graph
// remains guarded until protocol and deployment acceptance proves its routes.
func (a *App) buildServerRole(ctx context.Context, _ config.Config) error {
	var err error
	a.safety, err = safety.New(ctx, a.db)
	if err != nil {
		return err
	}
	if err = a.migrateQualityRules(ctx); err != nil {
		return err
	}
	// The quality migration may have rewritten the config: read it fresh.
	cfg := a.cfg.Read()
	a.applyOutbound(cfg)
	a.libProfiles = newLibraryProfiles(a)
	if err = a.buildCatalogue(ctx, cfg); err != nil {
		return err
	}
	a.safety.SetContextCatalogPolicy(a.catalog.VisibleForViewerContext, a.catalog.DiscoveryVisibleForViewerContext, a.catalog.PrepareVisibilityEvidence)
	a.safety.SetOwnerTags(a.catalog)
	if err = a.buildIdentity(ctx, cfg); err != nil {
		return err
	}
	if err = a.buildSessionEvents(ctx, cfg); err != nil {
		return err
	}
	if err = a.buildPersonalization(ctx, cfg); err != nil {
		return err
	}
	a.buildPlaybackPresentation()
	a.optionalStartup(ctx, "live-tv", "Live TV", a.buildLiveTV())
	if err = a.buildPrivateCredentials(); err != nil {
		return err
	}
	if err = a.buildClusterPlayback(ctx, cfg); err != nil {
		return err
	}
	runtime := a.deployment.playback.(*clusterplayback.Runtime)
	a.brokerPlayback, err = clusterplayback.NewRemotePlayback(runtime, clusterplayback.RemotePlaybackOptions{IdleTimeout: specialistPlaybackIdleTimeout, PauseRetention: cfg.Server.PausedStreamRetention(), Capacity: 4096, SelectSource: a.selectPrivateSource, Estimate: func(_ context.Context, t *core.Title, caps core.ClientCaps) core.MediaInfo {
		return playback.EstimateInfo(t, caps, resolver.SelectProfile(a.cfg.Read().Quality, caps, nil))
	}})
	if err != nil {
		return err
	}
	a.brokerTranscoder, err = runtime.DecisionTranscoder()
	if err != nil {
		return err
	}
	a.buildDiscovery()
	a.episodeorder = episodeorder.New(a.db, a.tmdb, a.catalog)
	a.closers = append(a.closers, a.episodeorder.StartGroupWrites(a.log))
	a.catalog.SetMetadataEpisodeGroupMapping(a.episodeorder.MetadataGroupMapping)
	a.buildExtras()
	a.frontendClients = newFrontendClients(a.db, a.log.With("component", "frontend-clients"), nil)
	a.closers = append(a.closers, a.frontendClients.Close)
	a.frontends, err = newFrontendRuntime(a, cfg)
	if err != nil {
		return err
	}
	a.closers = append(a.closers, a.frontends.close)
	a.buildFlows()
	consoleMux := http.NewServeMux()
	console := a.buildAdmin()
	if a.clustered() && a.catalog != nil {
		console = withCatalogueRevision(console, a.catalog.PrepareCatalogueRequest)
	}
	consoleMux.Handle("/ether/", a.perf.wrap("console", console))
	consoleRedirect := a.consoleRedirect()
	consoleMux.Handle("/ether", consoleRedirect)
	consoleMux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			consoleRedirect.ServeHTTP(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	a.consoleHandler = consoleMux

	mux := http.NewServeMux()
	mux.Handle("/ether/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !a.consoleOnMain() {
			http.NotFound(w, r)
			return
		}
		consoleMux.ServeHTTP(w, r)
	}))
	mux.Handle("/", a.frontends.plexHandler())
	a.handler = mux
	// This is a genuine protocol handler; role-specific public media mounting and
	// complete supervisor lifecycle are separate acceptance steps before enablement.
	return nil
}

func (a *App) selectPrivateSource(ctx context.Context) (nodewire.Identity, error) {
	nodes, err := a.cluster.Nodes(ctx)
	if err != nil {
		return nodewire.Identity{}, err
	}
	// Prefer the explicitly isolated source pool. Selection happens before a
	// preparation operation exists; uncertain preparation never retries elsewhere.
	for _, dedicated := range []bool{true, false} {
		for _, n := range nodes {
			isDedicated := len(n.Caps.Roles) == 1 && n.Caps.Roles[0] == config.RoleSource
			if isDedicated != dedicated {
				continue
			}
			id := nodewire.Identity{Cluster: a.cfg.Get().Server.MachineIdentifier, NodeID: n.ID, Boot: n.Incarnation}
			if a.privateEligible(ctx, id, config.RoleSource) == nil {
				return id, nil
			}
		}
	}
	return nodewire.Identity{}, core.ErrNotAvailable
}
