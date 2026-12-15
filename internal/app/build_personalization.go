package app

import (
	"context"
	"database/sql"
	"fmt"
	"github.com/braedonsaunders/ether/internal/admin"
	"path/filepath"
	"time"

	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/favorites"
	"github.com/braedonsaunders/ether/internal/frontend/kit/plextimeline"
	"github.com/braedonsaunders/ether/internal/llm"
	"github.com/braedonsaunders/ether/internal/mdblist"
	"github.com/braedonsaunders/ether/internal/notinterested"
	"github.com/braedonsaunders/ether/internal/personalize"
	"github.com/braedonsaunders/ether/internal/recommend"
	"github.com/braedonsaunders/ether/internal/simkl"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/subtitles"
	"github.com/braedonsaunders/ether/internal/trakt"
)

func (a *App) buildPersonalization(ctx context.Context, cfg config.Config) error {
	cfg = admin.RuntimeSourceConfig(cfg)
	log := a.log
	dataDir := a.opts.DataDir
	var err error
	// Watch state and recommendations. Default the account-sync journal gate
	// closed until buildPlexWatch installs per-viewer consent checks, so a
	// server without Plex never accumulates undeliverable journal rows.
	a.state = state.New(a.db, state.Options{
		Now:                a.fixtureClock(),
		Logger:             log.With("component", "state"),
		Availability:       a.dbAvail,
		PendingSQLite:      store.DialectOf(a.db) == store.SQLite,
		RequireViewer:      true,
		Ancestry:           a.watchAncestry,
		ResumeAfterSeconds: cfg.Server.ResumeAfterSeconds,
	})
	a.users.AddViewerParticipant(auth.ViewerParticipant{
		Fence:     a.state.FenceViewerWrites,
		Committed: func(context.Context, auth.ViewerChange) { a.state.InvalidateViewerState() },
	})
	timeline.SetResumeAfter(cfg.Server.ResumeAfterSeconds)
	a.state.SetJournalGate(func(context.Context, *sql.Tx, int64) (int64, bool, error) { return 0, false, nil })
	basePlaylists := a.state.Playlists()
	marked, ok := basePlaylists.(core.TransactionalMarkedPlaylists)
	if !ok {
		return fmt.Errorf("favorites: marked playlists unavailable")
	}
	libs := []experience.Library{{ID: 1, Name: "Movies", Type: core.TypeMovie}, {ID: 2, Name: "TV Shows", Type: core.TypeShow}}
	visibility := experienceVisibility(a.safety, a.catalog.Get, func(ctx context.Context, titles []core.Title) []core.Title {
		avail := a.availabilityLive.Load()
		if avail == nil {
			return titles
		}
		return avail.FilterDiscovery(ctx, titles)
	}, func() []*core.PlaySession {
		if a.playback == nil {
			return nil
		}
		return a.playback.Sessions()
	}, libs)
	a.favorites, err = favorites.New(favorites.Options{DB: a.db, Marked: marked, Active: a.users.ActiveUser,
		Allowed: func(ctx context.Context, u *core.User, subject favorites.Subject) bool {
			return a.favoriteAllowed(ctx, u, subject, visibility)
		},
		AllowedTitles: func(ctx context.Context, u *core.User, keys []core.RatingKey) (bool, error) {
			return a.favoriteTitlesCached(ctx, u, keys, visibility)
		},
		PreloadTitles: a.catalog.PreloadStored,
		TitleRole:     a.favoriteTitleRole,
		Changed:       func(ctx context.Context, id int64, subject favorites.Subject) { a.favoriteChanged(ctx, id, subject) },
	})
	if err != nil {
		return fmt.Errorf("favorites: %w", err)
	}
	a.notInterested, err = notinterested.New(notinterested.Options{DB: a.db, Active: a.users.ActiveUser,
		Allowed: func(ctx context.Context, u *core.User, key core.RatingKey) bool {
			return a.favoriteAllowed(ctx, u, favorites.Subject{Kind: favorites.KindTitle, ID: key.String()}, visibility)
		},
		AllowedTitles: func(ctx context.Context, u *core.User, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
			return experience.FavoriteAllowedTitleKeys(ctx, u, keys, visibility, a.catalog.CachedGetMany)
		},
		Changed: a.notInterestedChanged,
	})
	if err != nil {
		return fmt.Errorf("not interested: %w", err)
	}
	a.playlists, err = favorites.NewPlaylists(basePlaylists, a.favorites)
	if err != nil {
		return fmt.Errorf("favorites playlists: %w", err)
	}
	a.closers = append(a.closers, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := a.state.Close(ctx); err != nil {
			a.log.Warn("state: watch progress lost at shutdown", "err", err)
		}
	})
	a.trakt = trakt.New(trakt.Options{
		Config:           cfg.Trakt,
		State:            a.state,
		ProgressCatalog:  a.catalog,
		PlaybackActivity: a.traktPlaybackActivity,
		DB:               a.db,
		Sealer:           a.cfg,
		Catalog:          a.catalog,
		NodeID:           a.clusterNodeID(),
		Logger:           log.With("component", "trakt"),
		OnTokenExpired: func(userID int64, username, errMsg string) {
			a.emitTokenExpired("trakt", "watch_sync", username, userID, errMsg)
		},
	})
	a.trakt.SubscribeTo(a.state)
	a.simklDevice = &simkl.DeviceManager{AuthConfig: a.simklAuth, Tokens: simkl.TokenStore{DB: a.db, Sealer: a.cfg}}
	unsubSimkl := a.state.Subscribe(func(ev state.Event) {
		if !a.cfg.Get().Simkl.Enabled {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := simkl.Enqueue(ctx, a.db, ev); err != nil {
			a.log.Warn("simkl: enqueue failed", "err", err)
		}
	})
	a.closers = append(a.closers, unsubSimkl)
	a.mdblistTokens = &mdblist.TokenStore{DB: a.db, Sealer: a.cfg}
	unsubMDBList := a.state.Subscribe(func(ev state.Event) {
		if !a.cfg.Get().MDBList.Enabled {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := mdblist.Enqueue(ctx, a.db, ev); err != nil {
			a.log.Warn("mdblist: enqueue failed", "err", err)
		}
	})
	a.closers = append(a.closers, unsubMDBList)
	a.closers = append(a.closers, a.trakt.Close)
	a.llmHealth.SetConfig(cfg.LLM)
	a.llm = llm.New(llm.ServiceOptions{
		Client:  llm.NewClient(llm.ClientOptions{Health: &a.llmHealth, Config: cfg.LLM, Logger: log.With("component", "llm")}),
		Catalog: a.catalog,
		Logger:  log.With("component", "llm"),
	})
	// Per-viewer Homes, built in the background and served to Plex.
	catalogueLibrarySections := func(ctx context.Context) map[int]core.MediaType {
		if a.libraries == nil {
			return nil
		}
		listed, err := a.libraries.List(ctx)
		if err != nil {
			return nil
		}
		out := make(map[int]core.MediaType, len(listed))
		for _, l := range listed {
			if !l.IsPluginBacked() && (l.MediaType == core.TypeMovie || l.MediaType == core.TypeShow || l.Source == core.LibraryLocalFolders) {
				out[int(l.ID)] = l.MediaType
			}
		}
		return out
	}
	collectionLibrarySections := func(ctx context.Context) map[int]core.MediaType {
		if a.libraries == nil {
			return nil
		}
		listed, err := a.libraries.List(ctx)
		if err != nil {
			return nil
		}
		out := make(map[int]core.MediaType, len(listed))
		for _, l := range listed {
			if ck := core.MediaType(l.ContentKind()); ck != "" || l.Source == core.LibraryLocalFolders {
				out[int(l.ID)] = ck
			}
		}
		return out
	}
	a.built = make(chan struct{})
	personalizeOptions := personalize.Options{
		CatalogRegion:                 func() string { return a.cfg.Read().Catalog.Region },
		ScheduleMaintenanceExternally: true,
		Ready:                         a.built,
		PersonalWatchlist: func(ctx context.Context, u *core.User) ([]core.Title, error) {
			if a.watchlist == nil {
				return nil, nil
			}
			items, err := a.watchlist.Items(ctx, u)
			titles := make([]core.Title, 0, len(items))
			for _, item := range items {
				titles = append(titles, item.Title)
			}
			return titles, err
		},
		WatchlistHubs: func(ctx context.Context, u *core.User, rows []core.Row, limit int) ([]core.Hub, error) {
			if a.watchlist == nil {
				return nil, nil
			}
			return a.watchlist.ScopedHubs(ctx, u, limit, "", rows, nil)
		},
		PersonalCollections: func(ctx context.Context, u *core.User, key core.RatingKey) ([]core.Title, error) {
			if a.collections == nil {
				return nil, nil
			}
			page, err := a.collections.Items(ctx, u, key, 0, 500)
			return page.Items, err
		},
		PersonalRecent: a.personalRecentTitles,
		Now:            a.fixtureClock(),
		RefreshEvery:   parityRefreshEvery(),
		Ranker:         parityRankerOptions(),
		DB:             a.db, Catalog: a.catalog, State: a.state, Events: a.state, Users: a.users,
		FilterAvailable: func(ctx context.Context, ts []core.Title) []core.Title {
			ts = a.catalog.FilterVisibility(ctx, ts)
			if a.availability == nil {
				return ts
			}
			return a.availability.FilterDiscovery(ctx, ts)
		},
		CatalogRulesRevision: a.catalog.ViewerRulesRevision,
		// A custom library's Recommended rows are scoped to that library's
		// membership — the same filter its All browse runs (#549).
		LibraryMembers:    a.libraryRecommendationMembers,
		LibraryGeneration: a.libraries.Generation,
		LibrarySections:   catalogueLibrarySections,
		LibraryRowsTab:    a.libraryRowsTab,
		PageLibraries:     a.pageLibraries,
		BrowsePageLibrary: func(ctx context.Context, id core.LibraryID, q core.BrowseQuery) (core.Page, error) {
			lib, err := a.libraries.Get(ctx, id)
			if err != nil {
				return core.Page{}, err
			}
			if lib.Source == core.LibraryCollection && lib.CollectionID <= 0 {
				return core.Page{}, nil
			}
			q.Filter = libraryScopeFilter(lib, q.Filter)
			return a.catalog.Browse(ctx, q)
		},
		Surfaces:        a.recommendationSurfaces,
		PageCandidates:  a.pluginPageCandidates,
		AppPageRows:     a.recommendationAppRows,
		TVDiscoveryRows: a.tvDiscoveryRows,
		UserPolicy:      a.safety.UserPolicy, Allowed: a.safety.Allowed,
		LLM: a.llm, Trakt: a.trakt, Playlists: a.playlists, Favorites: a.favoriteSignals, FavoriteShowsFor: a.favorites.HasTitles, NotInterested: a.notInterestedSignals, NotInterestedSnapshot: a.notInterestedSnapshot,
		ExtraHomeRows: a.extraHomeRows,
		Dependencies: func(scorer core.PersonalScorer) (core.Recommender, core.CollectionLayoutSource, error) {
			exclusions := newLibraryPageExclusionsFor(a, nil, "")
			cardFilter := collections.WithCollectionCardFilter(func(ctx context.Context, u *core.User, typ core.MediaType) (core.Filter, bool, error) {
				if !u.IsOwner && len(u.AllowedLibraries) != 0 {
					allowed := false
					for id, sectionType := range collectionLibrarySections(ctx) {
						if (sectionType == typ || sectionType == "") && u.AllowsLibrary(core.LibraryID(id)) {
							allowed = true
							break
						}
					}
					if !allowed {
						return core.Filter{}, false, nil
					}
				}
				return experience.CollectionCardFilter(u, exclusions(ctx, u, typ), typ)
			})
			opts := append(a.collectionOptions(cfg), cardFilter, collections.WithBackground(&a.background), collections.WithState(a.state), collections.WithAuth(a.users), collections.WithScorer(scorer), collections.WithLibrarySections(collectionLibrarySections))
			var err error
			a.collections, err = collections.New(a.db, a.catalog, log.With("component", "collections"), opts...)
			if err != nil {
				return nil, nil, fmt.Errorf("collections: %w", err)
			}
			a.wireCatalogueSources()
			a.recommend = recommend.New(recommend.Options{Catalog: a.catalog, State: a.state, LLM: a.llm, Scorer: scorer, Logger: log.With("component", "recommend")})
			return a.recommend, a.collections, nil
		},
		ServerName: func() string { return a.cfg.Read().Server.FriendlyName },
		Logger:     log.With("component", "personalize"),
		OnBuilt:    a.refreshPersonalHomes,
		// Background training waits while anyone is streaming.
		Busy: func() bool {
			if a.playback != nil && len(a.playback.Sessions()) > 0 {
				return true
			}
			return a.livetv != nil && len(a.livetv.ViewingSessions()) > 0
		},
		// Netflix-style hooks (#31/#32) follow the owner's live switches.
		IntentEnabled: func() bool { return a.cfg.Read().Personalize.SessionIntent },
		ClockFormat: func() string {
			c := a.cfg.Get()
			if c.Personalize.ClockFormat != "" {
				return c.Personalize.ClockFormat
			}
			return c.Catalog.Language
		},
	}
	if a.opts.fixtureNow != nil {
		personalizeOptions.Location = a.opts.fixtureNow().Location()
	}
	if err := personalizeOptions.UpgradeRecommendationHistory(ctx); err != nil {
		return fmt.Errorf("personalization history: %w", err)
	}
	if a.personalize, err = personalize.New(personalizeOptions); err != nil {
		return fmt.Errorf("personalization: %w", err)
	}
	a.users.AddViewerParticipant(auth.ViewerParticipant{Committed: func(ctx context.Context, change auth.ViewerChange) {
		a.personalize.InvalidateViewerPages(ctx, change.FromID, change.IntoID)
	}})
	if a.collections != nil {
		a.collections.SetCollectionPageCleanup(a.personalize.WithCollectionPageCleanup)
	}
	// One-time: the Home layout and collection rows become Recommendations
	// pages (rows-pages-v1).
	if err := a.migrateRowsPages(ctx); err != nil {
		a.log.Warn("recommendations: could not move the Home layout onto Recommendations pages; retrying next start", "err", err)
	}
	if err := a.migrateFeaturedBannerSetting(ctx); err != nil {
		a.personalize.Close()
		return fmt.Errorf("featured banner setting: %w", err)
	}
	if err := a.personalize.InitializeEtherCollections(ctx); err != nil {
		a.personalize.Close()
		return fmt.Errorf("built-in row collections: %w", err)
	}
	if err := parityWarmPersonalization(ctx, a); err != nil {
		a.personalize.Close()
		return err
	}
	a.closers = append(a.closers, a.personalize.Close)
	a.subtitles = subtitles.New(subtitles.Options{
		Config:    cfg.OpenSubtitles,
		SubDL:     cfg.SubDL,
		SubSource: cfg.SubSource,
		Providers: cfg.Subtitles.Providers,
		CacheDir:  filepath.Join(dataDir, "subtitles"),
		Logger:    log.With("component", "subtitles"),
		UserAgent: "Ether v" + a.opts.Version,

		AddonSubtitleSealer: a.cfg,
	})

	return nil
}

// watchAncestry combines durable identity links with the current cached
// season projection. The timeline and manual watch writes need no provider I/O.
func (a *App) watchAncestry(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]state.Ancestry, error) {
	links, err := a.catalog.ChildAncestry(ctx, keys)
	if err != nil {
		return nil, err
	}
	out := make(map[core.RatingKey]state.Ancestry, len(links))
	for key, link := range links {
		out[key] = state.Ancestry{ShowKey: link.ShowKey, ParentKey: link.ParentKey}
	}
	titles, err := a.catalog.CachedTitles(ctx, keys)
	if err != nil {
		return nil, err
	}
	for _, title := range titles {
		ancestors := out[title.Key]
		if title.ShowKey != 0 {
			ancestors.ShowKey = title.ShowKey
		}
		if title.ParentKey != 0 {
			ancestors.ParentKey = title.ParentKey
		}
		out[title.Key] = ancestors
	}
	return out, nil
}
