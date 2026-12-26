package app

import (
	"context"
	"net/http"

	"github.com/braedonsaunders/ether/internal/mdblist"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
	"github.com/braedonsaunders/ether/internal/simkl"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/cardigann"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/resolver"
)

// extensionHandlers keeps optional owner features behind the same LAN, token
// and CSRF boundaries as the existing admin API.
func (a *App) extensionHandlers() map[string]http.Handler {
	m := map[string]http.Handler{"safety/policies": a.safety.Handler(), "safety/viewers": a.viewerSafetyHandler()}
	m["viewer-plex-defaults"] = route.Leaf(a.users.PlexDefaultsHandler())
	m["simkl"] = simkl.Handler(simkl.HandlerDeps{Device: a.simklDevice, Service: a.simklService, Enabled: a.simklEnabled, Viewer: func(ctx context.Context, id int64) bool {
		users, err := a.users.Users(ctx)
		if err != nil {
			return false
		}
		for _, u := range users {
			if u.ID == id {
				return true
			}
		}
		return false
	}})
	m["mdblist"] = mdblist.Handler(mdblist.HandlerDeps{Tokens: a.mdblistTokens, Service: a.mdblistService, Enabled: func() bool { return a.cfg.Get().MDBList.Enabled }, Viewer: func(ctx context.Context, id int64) bool {
		users, err := a.users.Users(ctx)
		if err != nil {
			return false
		}
		for _, u := range users {
			if u.ID == id {
				return true
			}
		}
		return false
	}})
	if a.cache != nil {
		m["cache"] = a.cacheHandler()
	}
	if a.availability != nil {
		m["availability"] = a.availability.Handler()
	}
	if a.stats != nil {
		m["stats"] = a.stats.Handler()
		m["experience"] = a.stats.ExperienceHandler()
		m["activity"] = a.stats.ActivityHandler()
	}
	m["indexer-order"] = route.Leaf(a.indexerOrderHandler())
	m["indexer-usage"] = route.Leaf(http.HandlerFunc(a.serveIndexerUsage))
	if a.notifications != nil {
		m["notifications"] = a.notifications.Handler()
	}
	if a.livetv != nil {
		m["livetv"] = a.livetv.HandlerWithMiddleware(func(local http.Handler) http.Handler {
			return proxyLiveTVOwner(a, "livetv", local)
		})
	} else if !a.cfg.OperatorPolicy().Allows(operatorpolicy.LiveTV) {
		m["livetv"] = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			a.cfg.OperatorPolicy().AdmitHTTP(w, operatorpolicy.LiveTV)
		})
	}
	if a.onair != nil {
		router := a.onair.Handler()
		m["onair"] = route.OpaqueChiWith(router, route.Wrap(router, func(local http.Handler) http.Handler {
			return proxyLiveTVOwner(a, "onair", local)
		}))
	}
	if a.calendar != nil {
		m["calendar"] = a.calendar.Handler()
	}
	m["safety/diagnostics"] = a.diagnosticsHandler()
	m["playback"] = a.playbackPolicyHandler()
	m["quality"] = a.qualityHandler()
	if a.sites != nil {
		m["indexer-sites"] = a.sites.Handler(cardigann.HandlerDeps{
			Indexers: func() []config.Indexer { return a.cfg.Get().Indexers },
			Unredact: func(ix config.Indexer) config.Indexer { return admin.UnredactIndexer(ix, a.cfg.Read()) },
			OnChange: a.publishDashboard,
		})
	}

	m["stream-preferences"] = a.trackprefs.Handler()
	m["markers"] = route.Leaf(a.markers.Handler())
	m["subtitle-sync"] = a.subtitleSyncHandler()
	m["metadata"] = a.episodeorder.Router()
	m["updates"] = a.updatesHandler()
	m["server/restart"] = a.restartHandler()
	m["cluster"] = a.clusterHandler()
	m["database"] = a.databaseHandler()
	if a.resolver != nil {
		var syncQuality func(ctx context.Context) (resolver.QualitySyncReport, error)
		if a.qualitySync != nil {
			syncQuality = a.qualitySync.Sync
		}
		m["releases"] = a.resolver.ConsoleHandler(resolver.ConsoleDeps{
			Catalog:                a.catalog,
			TorrentFiles:           a.debrid.ListReleaseFiles,
			BlockBadRelease:        a.blockBadRelease,
			TitleBlockSwitchNodes:  a.titleBlockSwitchNodes,
			WakeTitleBlockSwitches: a.notifyTitleBlockSwitches,
			Invalidate: func(key core.RatingKey) {
				if a.playback != nil {
					// Every node drops its warm entries for the title.
					a.playback.InvalidateTitleEverywhere(key)
				}
			},
			Logger:      a.log.With("component", "release-console"),
			Guides:      a.guides,
			Dictionarry: a.dictionarry,
			SaveConfig:  a.saveValidated,
			SyncQuality: syncQuality,
		})
	}

	a.libraryHandlers(m)
	m["local-folders"] = a.localFoldersHandler()
	a.discoveryHandlers(m)
	adoptionHandlers(a, m)
	a.extensibilityHandlers(m)
	return m
}

func (a *App) serveIndexerUsage(w http.ResponseWriter, r *http.Request) {
	if a.indexers == nil {
		http.NotFound(w, r)
		return
	}
	a.indexers.UsageHandler().ServeHTTP(w, r)
}
