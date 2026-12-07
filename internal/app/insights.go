package app

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/hoststat"
	"github.com/braedonsaunders/ether/internal/notify"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/stats"
)

func (a *App) buildInsights() {
	a.notifications = notify.New(a.db, notify.Options{Sealer: a.cfg, Providers: a.fetcher.Stats, CacheUsage: a.cache.Usage, NodeID: a.clusterNodeID(), Logger: a.log.With("component", "notifications")})
	// Per-node Dashboard rings: a clustered client reads the node it reached.
	a.hostResources = hoststat.NewResources(hoststat.Options{})
	ownerSession := func(id string) (*core.PlaySession, bool) {
		return (ownerPlayback{Playback: a.playback, app: a}).Session(id)
	}
	a.stats = stats.New(a.db, stats.Options{DeliveredVOD: a.personalize.ObserveDeliveredPlay, NodeID: a.clusterNodeID(), Now: parityClock(), Availability: a.dbAvail, Playback: a.playback, Session: ownerSession, LocalityReason: a.playbackLocalityReason, LiveSessions: func() []*core.PlaySession {
		if a.livetv == nil {
			return nil
		}
		return a.livetv.ViewingSessions()
	}, SessionExists: func(id string) bool { _, ok := ownerSession(id); return ok }, Providers: a.fetcher.Stats, Indexers: a.indexers.Remaining, Logger: a.log.With("component", "stats"), StopSession: a.stopOwnerSession, MetadataType: func(key core.RatingKey) int {
		if a.catalog == nil {
			return 0
		}
		t, err := a.catalog.Get(context.Background(), key)
		if err != nil || t == nil {
			return 0
		}
		switch t.Type {
		case core.TypeMovie:
			return 1
		case core.TypeShow:
			return 2
		case core.TypeSeason:
			return 3
		case core.TypeEpisode:
			return 4
		default:
			return 0
		}
	}, AccountName: func(id int64) string {
		if a.users == nil {
			return ""
		}
		u, err := a.users.User(context.Background(), id)
		if err != nil || u == nil {
			return ""
		}
		if u.Username != "" {
			return u.Username
		}
		return u.Title
	}, Debrid: func() []stats.DebridSample {
		if a.debrid == nil {
			return nil
		}
		ps := a.debrid.Stats()
		var bytes map[string]int64
		if a.media != nil {
			bytes = a.media.Stats().ProviderBytes
		}
		out := make([]stats.DebridSample, 0, len(ps))
		for _, p := range ps {
			out = append(out, stats.DebridSample{ID: p.ID, Requests: p.Requests, Failures: p.Failures, Cached: p.Cached, NotCached: p.NotCached, Blocked: p.Blocked, LinksRefreshed: p.LinksRefreshed, Reused: p.Reused, Bytes: bytes[p.ID]})
		}
		return out
	}, Stream: func() (stats.StreamSample, bool) {
		if a.media == nil {
			return stats.StreamSample{}, false
		}
		e := a.media.Stats()
		return stats.StreamSample{MemoryHits: e.MemoryHits, DiskHits: e.DiskHits, BlocksFetched: e.BlocksFetched, BytesFetched: e.BytesFetched, Hedges: e.Hedges, HedgeWins: e.HedgeWins, LinkRefreshes: e.LinkRefreshes, Errors: e.Errors}, true
	}, Newsletter: func(ctx context.Context, html string) error {
		now := time.Now().UTC()
		a.emitDigestScheduled("weekly", now.Add(-7*24*time.Hour), now, 0, 0)
		return a.notifications.Emit(ctx, notify.Event{Kind: "newsletter.weekly", Title: "Your week on Ether", Message: "Weekly viewing summary", HTML: html})
	}})
	if a.playLogs != nil {
		a.playLogs.SetResolver(a.resolvePlayLogSession)
		a.stats.AttachLogSink(a.playLogs)
	}
	a.closers = append(a.closers, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := a.stats.Close(ctx); err != nil {
			a.log.Warn("stats: play records lost at shutdown", "err", err)
		}
		a.stats.WaitForShutdown()
	})
	notifyPlayback := a.notifications.ObservePlayback
	if a.clustered() {
		// Playback events fire on the stream's own path (start, failover,
		// stop); queueing a notification in the shared database must not
		// stall a failover while the database is unreachable.
		notifyPlayback = func(ev playback.Event) {
			// Accepted notifications keep their existing enqueue deadline and
			// finish before the store closes.
			a.background.start(func(context.Context) { a.notifications.ObservePlayback(ev) })
		}
	}
	a.closers = append(a.closers, a.playback.Subscribe(a.stats.ObservePlayback), a.playback.Subscribe(notifyPlayback), a.state.Subscribe(a.stats.ObserveState), a.indexers.Subscribe(a.stats.ObserveIndexer), a.indexers.Subscribe(a.notifications.ObserveIndexer))
}

func (a *App) resolvePlayLogSession(id string) string {
	if id == "" || a == nil {
		return id
	}
	if a.frontends != nil && a.frontends.broker != nil {
		if playID := a.frontends.broker.PlayIDFor(id); playID != "" {
			return playID
		}
	}
	return id
}

func (a *App) observePlayTimeline(ev playback.TimelineEvent) {
	if a == nil || a.stats == nil {
		return
	}
	a.stats.ObserveTimeline(ev)
}

func (a *App) widgetStatus(context.Context) any {
	groups := map[string]bool{}
	for _, s := range (ownerPlayback{Playback: a.playback, app: a}).Sessions() {
		id := s.PlaybackGroup
		if id == "" {
			id = s.ID
		}
		groups[id] = true
	}
	providers := a.fetcher.Stats()
	healthy := 0
	for _, p := range providers {
		if p.State == "ok" {
			healthy++
		}
	}
	used, budget := a.cache.Usage()
	return map[string]any{"server": a.cfg.Read().Server.FriendlyName, "version": a.opts.Version, "streams": len(groups), "providers": len(providers), "healthyProviders": healthy, "cacheUsed": used, "cacheBudget": budget}
}

// WatchNotifications is enabled by the executable, never by embedded/test apps.
func (a *App) WatchNotifications(executable string) (func(bool) error, error) {
	if a.notifications == nil {
		return func(bool) error { return nil }, nil
	}
	return a.notifications.WatchProcess(executable)
}
func (a *App) notifyLifecycle(kind, title, message string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.notifications.Emit(ctx, notify.Event{Kind: kind, Title: title, Message: message}); err != nil {
		a.log.Warn("server notification could not be queued")
	}
	_ = a.notifications.Drain(ctx)
}
