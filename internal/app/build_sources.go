package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/animemap"
	"github.com/braedonsaunders/ether/internal/cardigann"
	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/releasehealth"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/scenenumbering"
	"github.com/braedonsaunders/ether/internal/stream"
	"github.com/braedonsaunders/ether/internal/stremio"
	"github.com/braedonsaunders/ether/internal/sysload"
	"github.com/braedonsaunders/ether/internal/usenet"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Source clients already skip structurally invalid rows and providers denied
// by operator policy. Report the reasons without removing the saved rows,
// including rows set by the hosting environment.
func (a *App) reportSourceStartupIssues(ctx context.Context, cfg config.Config) {
	for _, section := range []struct{ key, name string }{
		{"indexers", "Indexers"}, {"usenet", "Usenet providers"},
		{"debrid", "Debrid accounts"}, {"subtitles", "Subtitle providers"},
	} {
		var issues []error
		for _, problem := range admin.ValidateConfigSections(cfg, []string{section.key}) {
			issues = append(issues, fmt.Errorf("%s %s", problem.Field, problem.Message))
		}
		if section.key == "debrid" {
			for i, provider := range cfg.Debrid.Providers {
				if !cfg.OperatorPolicy().AllowsDebridKind(provider.Kind) {
					issues = append(issues, &config.DebridKindPolicyError{Index: i, Kind: provider.Kind})
				}
			}
		}
		a.optionalStartup(ctx, "source-settings-"+section.key, section.name, errors.Join(issues...))
	}
}

func (a *App) buildSources(ctx context.Context, cfg config.Config) error {
	cfg = admin.RuntimeSourceConfig(cfg)
	liveTVOnly := cfg.Server.NodeRoles.Has(config.RoleLiveTV)
	if liveTVOnly {
		cfg.Usenet.MinIdle = -1
		cfg.Usenet.Providers = slices.Clone(cfg.Usenet.Providers)
		for i := range cfg.Usenet.Providers {
			cfg.Usenet.Providers[i].MinIdle = -1
		}
	}
	log := a.log
	dataDir := a.opts.DataDir
	// Usenet, cache, stream engine. The dialer reads the live proxy policy.
	a.applyOutbound(cfg)
	a.fetcher = usenet.New(cfg.Usenet.Providers, usenet.Options{Logger: log.With("component", "usenet"), MinIdle: cfg.Usenet.MinIdle, Balanced: cfg.Usenet.Balanced(), PrefetchFraction: cfg.Usenet.PrefetchFraction(), TraceProtocol: os.Getenv("ETHER_USENET_TRACE") == "1", DialContext: egress.Dial, OnStateChange: a.usenetStateChanged, Events: a.eventBus})
	a.closers = append(a.closers, a.shutdownCloser("Usenet connections", "services", func() { _ = a.fetcher.Close() }))
	local, err := a.openStartupCache(ctx, cfg)
	if err != nil {
		return err
	}
	a.startRechecker(ctx, cfg.Server.NodeRoles)
	a.engine = stream.New(a.fetcher, a.cache, a.vaultStreamOptions(cfg), log.With("component", "stream"))
	a.closers = append(a.closers, a.shutdownCloser("Usenet stream engine", "services", func() { _ = a.engine.Close() }))

	legacyDir := filepath.Join(dataDir, "nzb")
	var migrated atomic.Bool
	if m, ok := local.(vault.Migrator); ok && a.cacheStartupIssue == nil && !liveTVOnly {
		migrationCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		done := make(chan struct{})
		a.startupWork.Add()
		go func() {
			defer close(done)
			defer a.startupWork.Done()
			// Pass after pass until the old directory is empty: files that
			// failed (a Windows sharing violation, a busy database) stay
			// readable and are retried with a growing pause.
			for wait := time.Minute; ; wait = min(wait*2, time.Hour) {
				err := m.MigrateDir(migrationCtx, legacyDir)
				if err == nil {
					migrated.Store(true)
					return
				}
				if migrationCtx.Err() != nil {
					return
				}
				log.Warn("NZB migration incomplete; retrying", "err", err, "retryIn", wait)
				select {
				case <-migrationCtx.Done():
					return
				case <-time.After(wait):
				}
			}
		}()
		a.closers = append(a.closers, func() { cancel(); <-done })
	}

	// Indexers and resolver.
	indexerHosts := newznab.NewHostLimiter(0)
	siteOpts := cardigann.Options{DB: a.db, Sealer: a.cfg, Logger: log.With("component", "cardigann"), Sites: cfg.IndexerSites, HostLimiter: indexerHosts, ClientIdentity: cfg.ClientIdentity}
	if a.clustered() {
		siteOpts.LoginLock = a.clusterLoginLock // one login per site across nodes
	}
	a.sites = cardigann.New(siteOpts)
	var animeCacheDir string
	if dataDir != "" {
		animeCacheDir = filepath.Join(dataDir, "cache", "animemap")
	}
	animeMap := animemap.New(animemap.Options{CacheDir: animeCacheDir, Logger: log.With("component", "animemap")})
	specials := stremio.NewSpecialMapper(egress.Client(egress.CapStremio, 3*time.Second), stremio.EffectiveCinemetaURL())
	a.addons = stremio.NewServiceWithOptions(stremio.Options{
		Anime:          animeMap,
		Specials:       specials,
		SubtitleSealer: a.cfg,
		ClientIdentity: func() config.ClientIdentity {
			if a.cfg == nil {
				return config.ClientIdentity{}
			}
			return a.cfg.Get().ClientIdentity
		},
	})
	a.indexers = newznab.NewManager(a.db, a.addonIndexers(context.Background(), cfg), newznab.Options{
		PluginReferences: a.cfg,
		Logger:           log.With("component", "newznab"),
		Events:           a.eventBus,
		SearchCacheTTL:   cfg.Resolver.SearchCacheTTL.D(),
		Vault:            a.vault,
		LegacyNZBDir: func() string {
			if migrated.Load() {
				return ""
			}
			return legacyDir
		},
		PublicIndexer: func(ctx context.Context, ix config.Indexer) bool {
			if !ix.IsBuiltin() {
				return false
			}
			d, err := a.sites.Definition(ctx, ix.Definition)
			return err == nil && d.Type == "public"
		},
		ClientIdentity: cfg.ClientIdentity,
		ProwlarrURL:    cfg.Prowlarr.URL,
		HostLimiter:    indexerHosts,
		Backend: func(ix config.Indexer) (newznab.Backend, error) {
			if ix.IsStremio() {
				return a.addons.Backend(ix)
			}
			// An installed plugin's streams (made at run time, never saved).
			if ix.IsAddon() {
				if ss := a.streamSources(); ss != nil {
					return ss.Backend(ix)
				}
				return nil, fmt.Errorf("indexer %q: add-ons are not available yet", ix.Name)
			}
			return a.sites.Backend(ix)
		},
	})
	a.indexers.ApplyConfig(a.withAddonIndexers(cfg))
	a.syncVaultSourceNames(ctx, cfg.Indexers)
	a.closers = append(a.closers, a.indexers.Close)
	a.indexers.Subscribe(func(ev newznab.Event) {
		if !ev.Success || ev.BudgetExhausted || (a.streamRT != nil && a.streamRT.Subscribers() > 0) {
			a.publishDashboard()
		}
	})
	installID, installErr := debrid.LoadInstallID(a.opts.DataDir)
	if installErr != nil {
		// Claims are still written; they name no installation.
		log.Warn("debrid: installation id unavailable", "err", installErr)
	}
	a.initKeep(installID)
	var removalNotify func(context.Context, *sql.Tx) error
	if publisher, ok := a.cluster.(cluster.TxPublisher); ok {
		removalNotify = func(ctx context.Context, tx *sql.Tx) error {
			return publisher.PublishTx(ctx, tx, debrid.TopicKeepRemoval, nil)
		}
	}
	a.debrid = debrid.NewService(cfg.Debrid, debrid.Options{KeepProtected: a.keepProtected, KeepRemovalNotifyTx: removalNotify, RefreshAddonStream: a.indexers.RefreshAddonStream, ProviderOptions: a.opts.debridProviderOptions, IsIndexerHost: a.isConfiguredIndexerHost, OpenPlacedProvider: a.openPlacedVOD, AcquireStreamProvider: func(ctx context.Context, id string) (func(), error) {
		if a.livetv == nil {
			return nil, core.ErrSourceUnavailable
		}
		return a.livetv.AcquireProvider(ctx, id)
	}, DB: a.db, Logger: log.With("component", "debrid"), OnChange: a.publishDashboard, Events: a.eventBus, InstallID: installID, ProviderLinkKey: a.cfg.DerivedKey("debrid-provider-link/v1")})
	// Own the writer even if startup ends before the plugin runtime is built.
	a.closers = append(a.closers, a.shutdownCloser("debrid workers", "services", a.debrid.Close))
	a.debrid.SetVault(a.vault)
	a.keepRunner.Reconcile = a.keepReconcile()
	innerIndexer := core.Indexer(a.indexers)
	if a.opts.FixtureMedia != nil {
		innerIndexer = a.opts.FixtureMedia
	}
	ss := a.initStreamSources(innerIndexer)
	ss.SetAnimeIDs(a.addons.AnimeIDs())
	ss.SetSpecialEpisodes(specials)
	usenetReady := func() bool {
		if a.fetcher != nil {
			return a.fetcher.HasUsableProvider()
		}
		for _, p := range a.cfg.Get().Usenet.Providers {
			if p.Enabled {
				return true
			}
		}
		return false
	}
	if a.opts.FixtureMedia == nil {
		ss.SetUsenetReady(usenetReady)
	}
	eng := ss.WrapEngine(a.engine)
	a.media = debrid.NewEngine(a.debrid, debrid.EngineOptions{Inner: eng, Health: eng, Cache: a.cache, MemoryCache: a.memoryCache, Logger: log.With("component", "debrid")})
	a.closers = append(a.closers, func() { a.media.Close() })
	a.sources = debrid.NewIndexer(&livetv.VODIndexer{Inner: ss, Service: func() *livetv.Service { return a.livetv }}, a.debrid)
	a.sources.SetPackNamer(a.engine)
	// Only a Usenet provider makes a Usenet release playable. A plugin
	// source only means the setup is not missing sources; counting it as
	// Usenet readiness kept every Usenet release in Play with no provider,
	// so each failed before any other source was tried.
	a.sources.SetUsenetReady(usenetReady)
	a.sources.SetPluginSources(a.hasEnabledPluginSources)
	indexer := core.Indexer(parityIndexer(a.sources, dataDir))
	health := core.HealthChecker(parityHealth(a.media, dataDir))
	animeCour := resolver.AnimeCour(a.addons)
	animeIDs := resolver.AnimeIDs(animeMap)
	if a.catalog != nil {
		a.catalog.SetAnimeTitleIDs(animeMap.TitleIDsCached)
	}
	if a.catalog != nil && !liveTVOnly {
		done := make(chan struct{})
		a.startupWork.Add()
		go func() {
			defer close(done)
			defer a.startupWork.Done()
			animeMap.WarmTitleCache()
		}()
		a.closers = append(a.closers, func() { <-done })
	}
	releaseTitleIDs := a.releaseTitleIDs
	verifyTitleIDs := a.verifyTitleIDs
	beginNZBOpening := a.engine.BeginNZBOpening
	usenetServing := func() bool {
		return a.fetcher == nil || a.fetcher.HasServingProvider()
	}
	if a.opts.FixtureMedia != nil {
		indexer, health = ss, ss.WrapEngine(a.opts.FixtureMedia)
		animeCour = nil
		animeIDs = nil
		releaseTitleIDs = nil
		verifyTitleIDs = nil
		usenetServing = nil
		beginNZBOpening = nil
	}
	sceneNumbers := scenenumbering.New(scenenumbering.Options{})
	a.libProfiles = newLibraryProfiles(a)
	a.releaseHealth = releasehealth.New(a.cfg.UsenetReleaseHealth, egress.Client(egress.CapIndexers, 5*time.Second), a.eventBus)
	a.closers = append(a.closers, a.releaseHealth.Close)
	a.sources.SetUsenetDescriptorCheck(a.releaseHealth.CheckBlocklist)
	a.cfg.Subscribe(func(c config.Config) { a.releaseHealth.UpdateSubscriptions(c.Usenet.ReleaseHealth) })
	a.resolver = resolver.New(indexer, health, a.db, cfg, resolver.Options{OfflineLocalFile: a.hasOfflineLocalFile, ReleaseHealth: a.releaseHealth, PinVisibilityChanged: a.invalidatePinVisibility, PinsChanged: a.pinUpkeepWake.poke, Vault: a.vault, Events: a.eventBus, Verifier: a.vaultVerifier(), ProviderScope: a.fetcher.Scope, DeadHereKey: a.indexers.DeadHereKey, ForgetRejected: a.indexers.ForgetRejected, EpisodeCrosswalk: func(ctx context.Context, req core.SearchRequest, cachedOnly bool) (core.ReleaseNumbering, error) {
		show := req.ArrTitleKey
		if show.Kind() != core.KindShow && req.IDs.TMDB > 0 {
			show = core.ShowKey(req.IDs.TMDB)
		}
		if a.episodeorder != nil && show.Kind() == core.KindShow {
			pref, err := a.episodeorder.ReleasePreference(ctx, show)
			if err != nil || pref.Mode == "tmdb" || pref.Mode == "group" {
				return core.ReleaseNumbering{}, err
			}
		}
		return a.catalog.ReleaseCrosswalk(ctx, show, req, cachedOnly)
	}, EpisodeNumbering: func(ctx context.Context, req core.SearchRequest, cachedOnly bool) (core.ReleaseNumbering, error) {
		if a.episodeorder == nil {
			return core.ReleaseNumbering{}, nil
		}
		show := core.ShowKey(req.IDs.TMDB)
		if req.EpisodeSource == core.MetadataTVDB && req.ArrTitleKey.Kind() == core.KindShow {
			show = req.ArrTitleKey
		}
		pref, err := a.episodeorder.ReleasePreference(ctx, show)
		if err != nil {
			return core.ReleaseNumbering{}, err
		}
		switch pref.Mode {
		case "tmdb":
			return core.ReleaseNumbering{CanonicalOnly: true}, nil
		case "group":
			if req.EpisodeSource == core.MetadataTVDB {
				return core.ReleaseNumbering{Explicit: true}, nil
			}
			season, episode, err := a.episodeorder.SearchNumbering(ctx, show, req.Season, req.Episode, cachedOnly)
			out := core.ReleaseNumbering{Explicit: true}
			if season > 0 && episode > 0 {
				out.Aliases = []core.EpisodeNumber{{Season: season, Episode: episode}}
				out.PackTargets = out.Aliases
			}
			return out, err
		default:
			if req.EpisodeSource == core.MetadataTVDB {
				return core.ReleaseNumbering{}, nil
			}
			if cachedOnly {
				return sceneNumbers.LookupCached(req, func() (core.EpisodeLayout, error) { return a.catalog.ReleaseEpisodeLayout(ctx, show) })
			}
			return sceneNumbers.Lookup(ctx, req, func() (core.EpisodeLayout, error) { return a.catalog.ReleaseEpisodeLayout(ctx, show) })
		}
	}, SeasonSplits: func(ctx context.Context, tmdbID int64) ([]core.SeasonSplit, error) {
		if a.episodeorder == nil {
			return nil, nil
		}
		show := core.ShowKey(tmdbID)
		// An owner who chose a release numbering keeps exactly that one.
		pref, err := a.episodeorder.ReleasePreference(ctx, show)
		if err != nil || pref.Mode != "automatic" {
			return nil, err
		}
		layout, err := a.catalog.ReleaseEpisodeLayout(ctx, show)
		if err != nil {
			return nil, err
		}
		return a.episodeorder.SeasonSplits(ctx, show, layout)
	}, LocalSeasonSplit: a.catalog.LocalReleaseSeasonSplit, EpisodeIdentity: a.catalog.EpisodeIdentity, BroadcastEpisodes: a.catalog.BroadcastEpisodes, MovieTitleConflict: a.catalog.MovieTitleConflict, SpecialTitles: a.cachedSpecialTitles, Now: parityClock(), PersistSearch: a.observeSearch, Discovered: a.discoveredReleases,
		SavedVersionCandidates: a.savedVersionCandidates, BeginObservation: a.beginReleaseObservation, Invalidated: a.invalidateRelease, SeriesYearConflict: a.seriesYearConflict, ReleaseTitleIDs: releaseTitleIDs, VerifyTitleIDs: verifyTitleIDs, SeriesNamesake: a.seriesNamesake, AnimeCour: animeCour, AnimeIDs: animeIDs, LibraryProfiles: a.libProfiles, UsenetServing: usenetServing, BeginNZBOpening: beginNZBOpening, Logger: log.With("component", "resolver"), SiloPrimaryIndexer: os.Getenv("ETHER_SILO_PRIMARY_INDEXER"), SiloPrimaryLookup: a.indexers})
	a.resolver.SetSourceSignals(a.debrid)
	a.closers = append(a.closers, func() {
		if err := a.resolver.Close(); err != nil {
			a.log.Warn("resolver: writes still pending at shutdown", "err", err)
		}
	})

	a.load = sysload.New(sysload.Options{Logger: log.With("component", "sysload"), DisableGPU: cfg.Transcode.VideoEncodeBlocked()})

	return nil
}
