package catalog

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// emptyReloadPause is how long openings leave TMDB alone after it had no
// episodes to give.
const emptyReloadPause = 5 * time.Minute

// bareFilmPause is the same for a film stored without a runtime and a cast.
const bareFilmPause = time.Hour

// reloadEmptySeries asks TMDB for the seasons of an opened series that has none
// stored, or only ones without an episode. Its row can say it is complete all
// the same: an add-on's list or another metadata source gives a series without
// its seasons, and TMDB itself can answer without them. It waits as any read of
// a missing title does. true means the seasons are there now or on their way,
// so read them again.
func (c *Catalog) reloadEmptySeries(ctx context.Context, show *core.Title) bool {
	id := show.Key.TMDB()
	if id <= 0 || show.Key.Kind() != core.KindShow || show.Key.Allocated() || show.ManualType != "" || !c.TMDBConfigured() || show.IsFutureRelease(c.now()) {
		return false
	}
	var stored bool
	if err := c.metadataReader(ctx).QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM catalog_titles WHERE type='season' AND show_key=? AND child_count>0)`, int64(show.Key)).Scan(&stored); err != nil || stored {
		return false
	}
	refresh := showRefreshKey(id)
	c.hydrateMu.Lock()
	running := c.hydrating[refresh] != nil
	paused := c.now().Before(c.emptyReload[id])
	c.hydrateMu.Unlock()
	if !running && (paused || c.refreshMissed(refresh)) {
		return false
	}
	// Everybody who opens it shares this one request.
	err := c.hydrate(ctx, refresh, hydrateWait, func(ctx context.Context) error {
		d, err := c.freshTVDetails(ctx, id)
		if err != nil {
			return err // refreshMissed pauses after a failure
		}
		if d == nil || d.ID != id {
			return fmt.Errorf("catalog: invalid show details for %s", show.Key)
		}
		if err := c.storeShowDetails(ctx, c.tvDetailsToTitle(ctx, d), d); err != nil {
			return err
		}
		c.hydrateMu.Lock()
		defer c.hydrateMu.Unlock()
		now := c.now()
		for other, until := range c.emptyReload {
			if !now.Before(until) {
				delete(c.emptyReload, other)
			}
		}
		if !slices.ContainsFunc(d.Seasons, func(s tmdb.SeasonSummary) bool { return s.EpisodeCount > 0 }) {
			if c.emptyReload == nil {
				c.emptyReload = make(map[int64]time.Time)
			}
			c.emptyReload[id] = now.Add(emptyReloadPause)
			return nil
		}
		// The episodes can load now, whatever the last attempt found.
		delete(c.seasonLoaded, id)
		return nil
	})
	if errors.Is(err, errHydrating) {
		core.ReportDetailPending(ctx, show.Key, "seasons", "episodes")
		return true
	}
	return err == nil
}

// freshTVDetails asks TMDB past the response cache, which can hold the very
// answer that had no seasons.
func (c *Catalog) freshTVDetails(ctx context.Context, id int64) (*tmdb.TVDetails, error) {
	client := c.tmdb()
	if fresh, ok := client.(interface {
		TVDetailsFresh(context.Context, int64) (*tmdb.TVDetails, error)
	}); ok {
		return fresh.TVDetailsFresh(ctx, id)
	}
	return client.TVDetails(ctx, id)
}
