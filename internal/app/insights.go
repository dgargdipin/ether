package app

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/hoststat"
	"github.com/braedonsaunders/ether/internal/notify"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/problems"
	"github.com/braedonsaunders/ether/internal/stats"
)

func (a *App) buildInsights() {
	a.notifications = notify.New(a.db, notify.Options{Sealer: a.cfg, Providers: a.fetcher.Stats, CacheUsage: a.cache.Usage, NodeID: a.clusterNodeID(), Bus: a.cluster, Logger: a.log.With("component", "notifications")})
	// Per-node Dashboard rings: a clustered client reads the node it reached.
	a.hostResources = hoststat.NewResources(hoststat.Options{})
	ownerSession := func(id string) (*core.PlaySession, bool) {
		return (ownerPlayback{Playback: a.playback, app: a}).Session(context.Background(), id)
	}
	nodeNames := &clusterNodeNameCache{}
	a.stats = stats.New(a.db, stats.Options{AsyncObservations: true, DeliveredVOD: a.personalize.ObserveDeliveredPlay, NodeID: a.clusterNodeID(), NodeName: func(nodeID string) string { return nodeNames.lookup(a, nodeID) }, Now: parityClock(), Availability: a.dbAvail, Playback: a.playback, Session: ownerSession, LocalityReason: a.playbackLocalityReason, LiveSessions: a.placedViewingSessions, OwnsLiveSamples: a.liveTVWorkAllowed, HasRemotePlaybackOwner: func(ctx context.Context, user int64, client string, key core.RatingKey, protocol core.Protocol) (bool, error) {
		if a.frontends == nil || a.frontends.broker == nil {
			return false, core.ErrNotAvailable
		}
		return a.frontends.broker.HasRemotePlaybackOwner(ctx, user, client, key, protocol)
	}, SessionExists: func(id string) bool { _, ok := ownerSession(id); return ok }, Providers: a.fetcher.Stats, Indexers: a.indexers.Remaining, Logger: a.log.With("component", "stats"), StopSession: a.stopOwnerSession, MessageSession: a.consoleMessageSession, MetadataType: func(key core.RatingKey) int {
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
	}, Newsletter: func(ctx context.Context, report stats.NewsletterReport) error {
		html := problems.AppendWeekly(report.HTML, a.problemsService().WeeklySection(ctx, report.Since))
		a.emitDigestScheduled("weekly", report.Since, report.Until, int(report.Completed), report.UniqueViewers)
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
			a.log.Warn("stats: writes still pending at shutdown", "err", err)
		}
		a.stats.WaitForShutdown()
	})
	activityFailures := a.eventBus.SubscribeFunc(context.Background(), events.SubscriptionOptions{
		Name: "activity playback attempts", Patterns: []string{events.EventPlaybackSessionFailed},
	}, func(ctx context.Context, ev events.Envelope) {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		a.stats.ObservePlaybackFailure(ctx, ev)
	})
	a.closers = append(a.closers, func() {
		activityFailures.Unsubscribe()
		activityFailures.Wait()
	})
	failureBridge, err := a.startNotifyEventsBridge(context.Background(), a.eventBus, notify.BridgeOptions{
		EventTypes:    []string{events.EventPlaybackSessionFailed},
		TrackEnqueues: a.opts.fixtureSweepNotifications,
	})
	if err != nil {
		a.log.Warn("notifications: could not subscribe to playback failures", "err", err)
	}
	if failureBridge != nil {
		a.closers = append(a.closers, failureBridge.Close)
		if a.opts.fixtureSweepNotifications {
			a.perf.sweepNotificationEnqueues = failureBridge.WaitForEnqueues
		}
	}
	notifyPlayback := func(ev playback.Event) {
		if ev.Kind != "error" || failureBridge == nil {
			a.notifications.ObservePlayback(ev)
		}
	}
	if a.clustered() {
		// Playback events fire on the stream's own path (start, failover,
		// stop); queueing a notification in the shared database must not
		// stall a failover while the database is unreachable.
		observe := notifyPlayback
		notifyPlayback = func(ev playback.Event) {
			// Accepted notifications keep their existing enqueue deadline and
			// finish before the store closes.
			finish := perftrace.BeginBackgroundWork(ev.WithQueryStats(context.Background()))
			if !a.background.Start(func(context.Context) {
				defer finish()
				observe(ev)
			}) {
				finish()
			}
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

func (a *App) widgetStatus(ctx context.Context) any {
	groups := map[string]bool{}
	for _, s := range (ownerPlayback{Playback: a.playback, app: a}).Sessions(ctx) {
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
