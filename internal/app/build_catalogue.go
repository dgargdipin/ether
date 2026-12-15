package app

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
	"github.com/braedonsaunders/ether/internal/tvdb"
)

func (a *App) loadLibraryPolicies(ctx context.Context) catalog.LibraryPolicies {
	var pol catalog.LibraryPolicies
	if a == nil || a.libraries == nil {
		return pol
	}
	if movies, err := a.libraries.Get(ctx, core.LibraryMovies); err == nil {
		pol.MovieRules = movies.Rules
		pol.MovieDefault = movies.VisibilityDefault
	}
	if shows, err := a.libraries.Get(ctx, core.LibraryShows); err == nil {
		pol.ShowRules = shows.Rules
		pol.ShowDefault = shows.VisibilityDefault
	}
	return pol
}

func (a *App) refreshLibraryPolicies(ctx context.Context) error {
	if a == nil || a.catalog == nil {
		return nil
	}
	if err := a.catalog.SetLibraryPolicies(a.loadLibraryPolicies(ctx)); err != nil {
		return err
	}
	if a.db != nil {
		if err := a.publishPolicyConfig(); err != nil && a.log != nil {
			a.log.Error("libraries: publish policy config", "err", err)
		}
	}
	a.publishDashboard()
	return nil
}

func (a *App) buildCatalogue(ctx context.Context, cfg config.Config) error {
	log := a.log
	var err error
	// Catalogue.
	var tmdbOpts []tmdb.Option
	if a.opts.DataDir != "" {
		tmdbOpts = append(tmdbOpts, tmdb.WithCacheDir(filepath.Join(a.opts.DataDir, "cache", "tmdb")))
	}
	tmdbOpts = append(tmdbOpts, parityTMDBOptions()...)
	a.tmdb = tmdb.NewFromConfig(cfg.Catalog, log.With("component", "tmdb"), tmdbOpts...)
	parityConfigureTMDB(a.tmdb)
	a.closers = append(a.closers, a.tmdb.Close)
	opts := append(a.catalogOptions(),
		catalog.WithStartupContext(ctx),
		catalog.WithLocalMediaNode(a.clusterNodeID()),
		catalog.WithLibraryPolicies(a.loadLibraryPolicies(ctx)),
		catalog.WithTMDBDemand(a.tmdbLibraryDemand),
	)
	opts = append(opts, parityCatalogueOptions()...)
	if a.sqliteMonitor != nil {
		path := filepath.Join(a.opts.DataDir, "ether.db")
		reader, err := store.OpenSQLiteReader(path, 8)
		if err != nil {
			return fmt.Errorf("open catalogue readers: %w", err)
		}
		a.closers = append(a.closers, func() { _ = reader.Close() })
		const sqliteBrowseCapacity = 4
		browseReader, err := store.OpenSQLiteReader(path, sqliteBrowseCapacity)
		if err != nil {
			return fmt.Errorf("open interactive catalogue readers: %w", err)
		}
		a.closers = append(a.closers, func() { _ = browseReader.Close() })
		opts = append(opts, catalog.WithMetadataReader(reader), catalog.WithCatalogueReader(browseReader))
		if a.perf != nil {
			a.perf.catalogueReadDB = browseReader
		}
	}
	if len(parityTMDBOptions()) == 0 {
		// The daily ID exports are the title list; fixture builds point
		// TMDB at a fake and walk its /discover instead.
		dir := filepath.Join(a.opts.DataDir, "tmdb-exports")
		opts = append(opts, catalog.WithExports(tmdb.NewExports(dir, log.With("component", "tmdb-exports"))),
			// Built and kept only where RunTail runs (nodes that serve search).
			catalog.WithTailIndex(dir, admin.DiskFree))
	}
	if a.catalog, err = catalog.New(a.db, a.tmdb, cfg.Catalog, log.With("component", "catalog"), opts...); err != nil {
		return fmt.Errorf("catalog: %w", err)
	}

	if err := a.catalog.RefreshLibraryMembership(ctx, ""); err != nil {
		return fmt.Errorf("load library membership: %w", err)
	}

	var stopJobs context.CancelFunc
	a.catalogJobs, stopJobs = context.WithCancel(context.WithoutCancel(ctx))
	a.closers = append(a.closers, func() {
		stopJobs()
		a.catalog.Close()
	})
	a.metadataSources = a.catalog.MetadataSources() // Catalog registers the TMDB adapter.
	a.metadataSources.Register(tvdb.NewSwitchableSource(filepath.Join(a.opts.DataDir, "cache", "tvdb"), func() (string, string, bool) {
		cfg := a.cfg.Read().Catalog
		return cfg.TVDBKey, cfg.Language, !cfg.TVDBDisabled
	}))
	a.catalog.SetEpisodeOrderDefault(a.libraryEpisodeOrder)
	a.catalog.SetEpisodeOrderBatchDefault(a.libraryEpisodeOrders)
	a.catalog.SetMetadataSourceDefault(a.libraryMetadataSource)
	a.catalog.SetSourceIdentityRekey(func(ctx context.Context, tx *sql.Tx, old, next *core.Title, ranges []core.TitleKeyRange) (func(), error) {
		return a.rekeyTitleBindings(ctx, tx, old, next, ranges, false)
	})

	return nil
}

// tmdbLibraryDemand reports which media types have a live library drawing on
// the TMDB catalogue. Background TMDB work follows it, so deleting the last
// Movies library stops movie indexing and adding one back starts it again.
func (a *App) tmdbLibraryDemand() catalog.TMDBDemand {
	if a.libraries == nil {
		return catalog.TMDBDemand{Movies: true, Shows: true}
	}
	movies, shows := a.libraries.TMDBDemand(context.Background())
	return catalog.TMDBDemand{Movies: movies, Shows: shows}
}
