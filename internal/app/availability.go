package app

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/availability"
	"github.com/braedonsaunders/ether/internal/core"
)

func (a *App) buildAvailability() error {
	const discoveryDemandTopic = "availability.discovery-demand"
	var reportDiscoveryDemand func(context.Context)
	if a.clustered() {
		reportDiscoveryDemand = func(ctx context.Context) {
			if a.cluster.IsLeader() {
				return
			}
			if err := a.cluster.Publish(ctx, discoveryDemandTopic, nil); err != nil && ctx.Err() == nil {
				a.log.Debug("availability discovery demand publish failed", "error", err)
			}
		}
	}
	if a.resolver != nil {
		a.catalog.SetPlaybackPins(a.resolver.HasPlaybackPin)
	}
	s, err := availability.New(availability.Deps{Clustered: a.clustered(), DB: a.db, Config: a.cfg.Read, ConfigGeneration: a.cfg.Generation, Feeds: a.indexers, Catalog: a.catalog, Validator: a.resolver,
		CacheCheck: a.debrid.CheckCached, CachedRelease: a.debrid.KnownCachedRelease, PackFiles: a.debrid.CachedPackMatcher, Search: func(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
			if a.indexers == nil {
				return nil, nil
			}
			return a.indexers.Search(core.WithCachedIndexerSearch(ctx), req)
		}, Active: func() bool { return len(a.playback.Sessions()) > 0 },
		Seal: func(raw string) (string, error) { return a.cfg.Seal("availability-release", []byte(raw)) },
		Open: func(raw string) (string, error) {
			b, e := a.cfg.Unseal("availability-release", raw)
			return string(b), e
		},
		Logger:                a.log.With("component", "availability"),
		ReportDiscoveryDemand: reportDiscoveryDemand,
		// Section and home loads can start policy seeding, then read the
		// published and provisional evidence while the worker runs.
		Async: true,
		// Background requests to one indexer stay at least this far apart.
		Pace: 3 * time.Second,
	})
	a.availability = s
	a.availabilityLive.Store(s)
	if err == nil {
		a.closers = append(a.closers, s.Close)
		if reportDiscoveryDemand != nil {
			a.closers = append(a.closers, a.cluster.Subscribe(discoveryDemandTopic, func([]byte) {
				if a.cluster.IsLeader() {
					s.RequestDiscoverySeed()
				}
			}))
		}
	}
	return err
}
func (a *App) discoveredReleases(ctx context.Context, t *core.Title) []core.Release {
	if a.availability == nil {
		return nil
	}
	return a.availability.Candidates(ctx, t)
}
func (a *App) beginReleaseObservation(ctx context.Context, t *core.Title, r core.Release) func(context.Context, core.Release) error {
	if a.availability == nil {
		return nil
	}
	return a.availability.BeginObservation(ctx, t, r)
}

func (a *App) invalidatePinVisibility() {
	if a.catalog != nil {
		a.catalog.InvalidatePlaybackPinVisibility()
	}
	if a.availability != nil {
		a.availability.InvalidateTitleMatches()
	}
}

func (a *App) invalidateRelease(ctx context.Context, id string) {
	if a.availability != nil {
		a.availability.Invalidate(ctx, id)
	}
}

func (a *App) observeSearch(ctx context.Context, t *core.Title, rs []core.Release) error {
	if a.availability != nil {
		return a.availability.RecordSearch(ctx, t, rs)
	}
	return nil
}

func (a *App) revealTitleSeason(key core.RatingKey) {
	if a.availability != nil {
		a.availability.RevealTitleSeason(key)
	}
}
