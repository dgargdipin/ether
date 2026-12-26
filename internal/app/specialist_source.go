package app

import (
	"context"
	"errors"
	"github.com/braedonsaunders/ether/internal/admin"
	"time"

	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/trackprefs"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// buildSourceRole constructs only catalogue/viewer policy readers, provider
// transport/resolution, and local source ownership. It has no registrar, public
// frontend, personalization workers, encoding or leader singleton jobs.
func (a *App) buildSourceRole(ctx context.Context, cfg config.Config) error {
	var err error
	a.safety, err = safety.New(ctx, a.db)
	if err != nil {
		return err
	}
	if err = a.buildCatalogue(ctx, cfg); err != nil {
		return err
	}
	a.safety.SetContextCatalogPolicy(a.catalog.VisibleForViewerContext, a.catalog.DiscoveryVisibleForViewerContext, a.catalog.PrepareVisibilityEvidence)
	a.safety.SetOwnerTags(a.catalog)
	a.users, err = auth.New(ctx, a.db, auth.Options{Logger: a.log.With("component", "auth")})
	if err != nil {
		return err
	}
	a.safety.SetPlexShare(func(u *core.User) safety.PlexShare {
		if u == nil {
			return safety.PlexShare{}
		}
		d, ok := a.users.PlexDefaults(u.ID)
		if !ok {
			return safety.PlexShare{}
		}
		return safety.PlexShare{FilterMovies: d.FilterMovies, FilterTelevision: d.FilterTelevision, AllowSync: d.AllowSync}
	})
	a.catalog.SetOwnerContentPolicy(func(ctx context.Context, t *core.Title) bool {
		if a.users == nil || a.safety == nil {
			return true
		}
		owner, err := a.users.Owner(ctx)
		if errors.Is(err, core.ErrNotFound) || owner == nil {
			return true
		}
		if err != nil {
			return false
		}
		return a.safety.PolicyAllowedContext(ctx, owner, t)
	})
	bus := a.clusterNode()
	a.users.SetBus(bus)
	a.safety.SetBus(bus)
	a.catalog.SetViewerRulesBus(bus)
	a.catalog.SetIncludesBus(bus)
	a.closers = append(a.closers, func() {
		a.users.Close()
		a.safety.Close()
		a.catalog.SetViewerRulesBus(nil)
		a.catalog.SetIncludesBus(nil)
	})
	cfg.Cache = cfg.EffectiveCache()
	if err = a.buildSources(ctx, cfg); err != nil {
		return err
	}
	cfg.Cache = a.runningCacheConfig()
	a.resolver.SetBus(bus)
	// This node adds and removes torrents on the shared debrid accounts, so it
	// joins their add claims, removal checks and streaming leases.
	a.debrid.SetCluster(bus)
	// Streaming leases lapse during a long database outage; renew them the
	// moment the database answers again.
	unsubAvail := a.dbAvail.Subscribe(func(up bool) {
		if up {
			a.media.RefreshLeases()
		}
	})
	a.closers = append(a.closers, func() {
		unsubAvail()
		a.debrid.SetCluster(nil)
	})
	a.sourceProber, err = transcode.NewSourceProber(transcode.SourceProbeOptions{FFprobePath: cfg.Transcode.FFprobePath, FFmpegPath: cfg.Transcode.FFmpegPath})
	if err != nil {
		return err
	}
	probeCloser := len(a.closers)
	a.closers = append(a.closers, func() { _ = a.sourceProber.Close() })
	a.trackprefs = trackprefs.New(a.db)
	var tc core.Transcoder = sourceProbeOnly{prober: a.sourceProber}
	a.playback, err = playback.New(playback.Deps{
		OpenResolution:         a.openVaultResolution,
		CheckResolution:        a.checkReleaseResolution,
		AddonSecrets:           a.deliveryProtectedAddonData,
		Resolver:               a.resolver,
		OnChaptersProbed:       a.resolver.RecordChapterProbe,
		Engine:                 playbackEngine(a),
		Transcoder:             tc,
		Catalog:                a.catalog,
		Cache:                  a.cache,
		DB:                     a.db,
		Logger:                 a.log.With("component", "playback"),
		Cluster:                a.clusterNode(),
		Availability:           a.dbAvail,
		ResolveViewerLanguages: a.withEffectiveLanguages,
		NativeProbe: func(ctx context.Context, src core.MediaSource) (*core.MediaInfo, error) {
			return transcode.ProbeSource(ctx, src, src.Size())
		},
		NativeTrailer: func(ctx context.Context, src core.MediaSource, info *core.MediaInfo) bool {
			return transcode.ProbeTrailer(ctx, src, src.Size(), info)
		},
		ReadMatroskaTracks: transcode.ReadMatroskaTracks,
		FetchNZB:           playbackFetchNZB(a, a.opts.DataDir),
		UnreachableRelease: a.debrid.UnreachableRelease,
		SelectTitleProfile: a.playbackProfile,
		SelectProfile: func(caps core.ClientCaps, u *core.User, media string) core.QualityProfile {
			return resolver.SelectProfileForMedia(a.cfg.Read().Quality, caps, u, media)
		},
	}, cfg, playback.Options{EtherVersion: a.opts.Version, SessionSurface: sessionSurface, IdleTimeout: specialistPlaybackIdleTimeout, DataDir: a.opts.DataDir, PayloadReplayGrace: 5 * time.Second})
	if err != nil {
		return err
	}
	// Cancel and join probe children before closing their source manager. If
	// New failed above, the provisional probe closer still owns that service.
	manager := a.playback
	a.closers[probeCloser] = func() { _ = a.sourceProber.Close(); _ = manager.Close() }
	a.cache.Protect(a.protectedReleases)
	a.cache.SetBlockCheck(a.resolver.LocalReleaseBlocked)
	a.connectBadReleaseBus()
	if a.cfg != nil && a.cluster != nil {
		a.cfg.SetNotifier(a.cluster)
	}
	a.cfg.Subscribe(a.applySourceConfig)
	// Stop shared settings callbacks before tearing down their source services.
	a.closers = append(a.closers, a.cfg.Close)
	return nil
}

// applySourceConfig updates only source-owned services. Shared credential and
// routing changes must not leave a specialist on the old provider pools.
func (a *App) applySourceConfig(c config.Config) {
	c = admin.RuntimeSourceConfig(c)
	c.Cache = c.EffectiveCache()
	a.applyOutbound(c)
	a.tmdb.UpdateConfig(c.Catalog)
	a.catalog.UpdateConfig(c.Catalog)
	a.fetcher.UpdateConfig(c.Usenet)
	a.syncProviderScope()
	a.sites.ApplyConfig(c)
	// Plugin sources join the search manager and the resolver in the one
	// search order, so fan-out and ranking ties follow the same priorities.
	sources := a.withAddonIndexers(c)
	a.indexers.ApplyConfig(sources)
	a.syncVaultSourceNames(context.Background(), c.Indexers)
	a.engine.UpdateRepair(c.Usenet.Repair)
	a.engine.UpdateParallelism(c.Usenet.StreamParallelism())
	a.engine.UpdateArticlePrefix(c.Usenet.ServeArticlePrefix)
	a.debrid.UpdateConfig(c.Debrid)
	a.resolver.UpdateConfig(sources)
	a.configureCache(c.Cache)
	c.Cache = a.runningCacheConfig()
	a.engine.UpdatePlaybackReadAhead(c.Cache.PlaybackReadAhead())
	a.playback.SetConfig(c)
}

// Source ownership needs actual metadata fallback, without constructing an
// encoder, worker inventory, session manager or public listener.
type sourceProbeOnly struct {
	directOnly
	prober *transcode.SourceProber
}

func (s sourceProbeOnly) Probe(ctx context.Context, input string) (*core.MediaInfo, error) {
	return s.prober.Probe(ctx, input)
}
