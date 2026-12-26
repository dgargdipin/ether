package app

import (
	"context"
	"net/http"
	"path/filepath"
	"sync"

	"github.com/braedonsaunders/ether/internal/backup"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediaservers"
	"github.com/braedonsaunders/ether/internal/migrate"
	"github.com/braedonsaunders/ether/internal/onair"
	"github.com/braedonsaunders/ether/internal/perftrace"
)

func (a *App) buildAdoption() {
	a.backups = backup.New(a.db, a.cfg.Path(), filepath.Join(a.opts.DataDir, "backups"), 7)
	a.backups.SetVersion(a.opts.Version)
	a.backups.TrackRecentDatabaseBackups()
	a.closers = append(a.closers, a.backups.Close)
	if err := a.backups.CleanInterruptedSnapshots(); err != nil {
		a.log.Warn("clean interrupted backups", "error", err)
	}
	if a.clustered() {
		// Record which node holds each bundle (and allow a shared backup
		// directory): scheduled backups run on whichever node leads.
		self := a.cluster.Self()
		a.backups.SetCluster(backup.Node{ID: self.ID, Name: self.Name})
		if err := a.backups.ReconcileSnapshots(context.Background()); err != nil {
			a.log.Warn("reconcile backup files", "error", err)
		}
	}
	a.backups.SetRestart(a.scheduleRestart)
	a.backups.SetStartFresh(a.requestStartFresh)
	a.backups.SetOnAirMedia(backup.OnAirMedia{List: onair.BackupAssets, Path: func(d string) string {
		return filepath.Join(a.opts.DataDir, backup.OnAirAssetDir, d[:2], d)
	}})
	a.wireTierMigration()
	a.migration = migrate.New(a.db, a.catalog, migrate.Options{State: a.state, Logger: a.log.With("component", "migrate")})
	if a.catalog != nil {
		a.mediaServers = mediaservers.New(a.db, a.cfg, mediaServerCatalog{a.catalog}, a.log.With("component", "media-servers"))
		if err := a.mediaServers.Reload(context.Background()); err != nil {
			a.log.Warn("read media server snapshot", "error", err)
		}
	}
	if err := a.buildPlexServers(); err != nil {
		a.log.Warn("plex media server sync unavailable", "err", err.Error())
	}
}

// backgroundGroup joins component loops before App.Close releases SQLite.
type backgroundGroup struct{ sync.WaitGroup }

func (g *backgroundGroup) start(fn func()) { g.Add(1); go func() { defer g.Done(); fn() }() }

// originated runs fn with its context named origin (perftrace.WithOrigin),
// for loops started through a lifecycle group.
func originated(origin string, fn func(context.Context)) func(context.Context) {
	return func(ctx context.Context) { fn(perftrace.WithOrigin(ctx, origin)) }
}

// run starts fn with ctx named origin (perftrace.WithOrigin): the database
// census counts what the loop does to the database under that name.
func (g *backgroundGroup) run(ctx context.Context, origin string, fn func(context.Context)) {
	ctx = perftrace.WithOrigin(ctx, origin)
	g.start(func() { fn(ctx) })
}

func adoptionHandlers(a *App, m map[string]http.Handler) {
	m["adoption/migration"] = a.migration.Handler()
	m["adoption/backups"] = a.backups.HandlerWithCheckProgress(a.tracker.CheckBackup, a.tracker.EndBackupCheck)
}

type mediaServerCatalog struct{ *catalog.Catalog }

func (c mediaServerCatalog) EpisodeKeys(ctx context.Context, show core.RatingKey) (map[[2]int]core.RatingKey, error) {
	layout, _, err := c.CachedEpisodeLayout(ctx, show)
	if err != nil {
		return nil, err
	}
	out := make(map[[2]int]core.RatingKey, len(layout.Episodes))
	for _, ep := range layout.Episodes {
		out[[2]int{ep.Season, ep.Episode}] = ep.Key
	}
	if !show.Allocated() && layout.Order.Source == core.MetadataTMDB && layout.Order.Kind == core.OrderAired {
		// An aired season summary can describe episodes before Ether has
		// loaded the full season. Use the same known keys for matching and
		// completeness, so a server can hold all of a cold show.
		needsSummaries := false
		for season := range layout.Seasons {
			needsSummaries = needsSummaries || !layout.Complete[season]
		}
		if needsSummaries {
			aired, err := c.AiredShowEpisodes(ctx, []core.RatingKey{show})
			if err != nil {
				return nil, err
			}
			for _, key := range aired[show] {
				if !key.Allocated() {
					out[[2]int{key.Season(), key.Episode()}] = key
				}
			}
		}
	}
	return out, nil
}
