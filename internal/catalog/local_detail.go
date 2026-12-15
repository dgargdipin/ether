package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

type minimumPageKey struct{}

const coldDetailWait = 3 * time.Second

// localDetail reads stored pages immediately. Only the first open may fetch
// the one provider payload needed for that page; the rest belongs to one
// deduplicated show-discovery job. Its season flights are shared with demand.
func (c *Catalog) localDetail(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	if !c.TMDBConfigured() {
		return c.StoredTitle(ctx, key)
	}
	if key.Kind() == core.KindSeason {
		// Metadata can still display a season summary while its episode list
		// is unavailable. Explicit episode reads check the same fill's result.
		fillErr := c.ensureSeasonPage(ctx, key)
		if title, readErr := c.StoredTitle(ctx, key); readErr == nil || fillErr == nil {
			return title, readErr
		}
		return nil, fillErr
	}
	lookup := ctx
	if key.Kind() == core.KindShow {
		lookup = context.WithValue(ctx, minimumPageKey{}, true)
	}
	stored, err := c.loadByKey(lookup, key)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return nil, err
	}

	if err == nil && (stored.detail || key.Kind() == core.KindEpisode) {
		if !core.CompleteEpisodeList(ctx, key) {
			c.loadSeasonsLater(ctx, key.TMDB(), nil)
		}
		return &stored.t, nil
	}
	refresh := showRefreshKey(key.TMDB())
	if key.Kind() != core.KindShow {
		refresh = seasonRefreshKey(key.TMDB(), key.Season())
	}
	var fillErr error
	if !c.refreshMissed(refresh) {
		waitctx, cancel := context.WithTimeout(WithReadWaitBudget(ctx, coldDetailWait), coldDetailWait)
		_, fillErr = c.hydrateValue(waitctx, refresh, coldDetailWait, func(bg context.Context) (any, error) {
			// A queued viewer may win admission just after another flight
			// committed. Recheck the row itself before spending an API call.
			var detailed int
			e := c.db.QueryRowContext(bg, `SELECT detail FROM catalog_titles WHERE key=?`, int64(key)).Scan(&detailed)
			if e == nil && (detailed != 0 || key.Kind() == core.KindEpisode) {
				return nil, nil
			}
			if e != nil && !errors.Is(e, sql.ErrNoRows) {
				return nil, e
			}
			if key.Kind() == core.KindEpisode {
				return nil, c.writeSeasonPage(bg, key)
			}
			d, e := c.tmdb().TVDetails(bg, key.TMDB())
			if e != nil {
				return nil, e
			}
			title := c.tvDetailsToTitle(bg, d)
			items := []upsertItem{{t: title, o: upsertOpts{detail: true, browsable: c.meetsThreshold(title)}}}
			for _, summary := range d.Seasons {
				if !episodeKeyFits(summary.SeasonNumber, 0) {
					continue
				}
				items = append(items, upsertItem{t: seasonToTitle(title, summary), o: upsertOpts{airDates: true}})
			}
			return nil, c.writeLocalPage(bg, items, true)
		})
		cancel()
	}
	if !core.CompleteEpisodeList(ctx, key) {
		c.loadSeasonsLater(ctx, key.TMDB(), nil)
	}
	title, readErr := c.StoredTitle(lookup, key)
	if readErr == nil {
		return title, nil
	}
	if !errors.Is(readErr, core.ErrNotFound) {
		return nil, readErr
	}
	if key.Kind() == core.KindShow && ctx.Err() == nil &&
		(errors.Is(fillErr, errHydrating) || errors.Is(fillErr, context.DeadlineExceeded)) {
		return nil, fmt.Errorf("%w: %w", core.ErrNotFound, core.ErrDetailPending)
	}
	return nil, errHydrating
}

func (c *Catalog) showAfterColdWait(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	stored, err := c.loadByKey(ctx, key)
	if err == nil {
		return &stored.t, nil
	}
	if errors.Is(err, core.ErrNotFound) {
		return nil, fmt.Errorf("%w: %w", core.ErrNotFound, core.ErrDetailPending)
	}
	return nil, err
}

// The discovery job owns show seasons and episodes. A completed season must
// not inherit pending work belonging to the show's other seasons.
func (c *Catalog) reportDetailPending(ctx context.Context, key core.RatingKey) {
	if key.Kind() != core.KindShow && key.Kind() != core.KindSeason {
		return
	}
	c.hydrateMu.Lock()
	running := c.seasonLoading[key.TMDB()] != nil
	seasonFlight := c.hydrating[seasonRefreshKey(key.TMDB(), key.Season())] != nil
	c.hydrateMu.Unlock()
	if key.Kind() == core.KindShow {
		if running {
			core.ReportDetailPending(ctx, key, "seasons", "episodes")
		}
		return
	}
	c.cacheMu.RLock()
	cached, ok := c.titleCache[key]
	missing := ok && cached.gen == c.writeGen.Load() && !cached.st.detail
	c.cacheMu.RUnlock()
	if seasonFlight || (running && missing) {
		core.ReportDetailPending(ctx, key, "episodes")
	}
}

// seasonPageReady uses the stored provider count, before read-time aired
// counts are applied. A detailed season may have gained episodes since its
// last full fetch. A detailed season with zero episodes is a valid empty page.
func (c *Catalog) seasonPageReady(ctx context.Context, key core.RatingKey) (bool, error) {
	var count int
	var detailed bool
	var manualType string
	err := c.db.QueryRowContext(ctx, `SELECT detail, child_count, manual_type FROM catalog_titles WHERE key=?`, int64(key)).Scan(&detailed, &count, &manualType)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if manualType == "season" {
		return true, nil
	}
	if !detailed || count == 0 {
		return detailed, nil
	}
	return c.seasonMirrored(ctx, key.TMDB(), key.Season(), count)
}

func (c *Catalog) ensureSeasonPage(ctx context.Context, key core.RatingKey) error {
	if !c.TMDBConfigured() {
		return nil
	}
	// Keep the outcome, including a pending fill, for this request.
	// A parent metadata lookup and its children share one wait.
	type result struct{ err error }
	page, _ := reqmemo.Do(ctx, fmt.Sprintf("catalog:ensure-season-page:%p:%d", c, key), func() (result, error) {
		return result{err: c.fillSeasonPage(ctx, key)}, nil
	})
	return page.err
}

func (c *Catalog) fillSeasonPage(ctx context.Context, key core.RatingKey) error {
	ready, err := c.seasonPageReady(ctx, key)
	if ready || err != nil {
		return err
	}
	refresh := seasonRefreshKey(key.TMDB(), key.Season())
	if c.refreshMissed(refresh) {
		return core.ErrNotAvailable
	}
	wait, cancel := context.WithTimeout(WithReadWaitBudget(ctx, coldDetailWait), coldDetailWait)
	defer cancel()
	err = c.hydrate(wait, refresh, coldDetailWait, func(bg context.Context) error {
		bg, done := context.WithTimeout(bg, coldDetailWait)
		defer done()
		ready, err := c.seasonPageReady(bg, key)
		if ready || err != nil {
			return err
		}
		return c.writeSeasonPage(bg, key)
	})
	// A background refresh can race the deadline or finish with an error
	// after publishing the data. Read the committed state before replying.
	ready, readErr := c.seasonPageReady(ctx, key)
	if ready || readErr != nil {
		return readErr
	}
	if err == nil {
		return core.ErrNotAvailable
	}
	if err != errHydrating && errors.Is(err, core.ErrNotFound) {
		return err
	}
	return fmt.Errorf("%w: %v", core.ErrNotAvailable, err)
}

func (c *Catalog) writeSeasonPage(ctx context.Context, key core.RatingKey) error {
	show := core.Title{Key: core.ShowKey(key.TMDB()), Type: core.TypeShow, IDs: core.IDs{TMDB: key.TMDB()}}
	if parent, e := c.StoredTitle(ctx, show.Key); e == nil {
		show = *parent
	}
	d, e := c.tmdb().SeasonDetails(ctx, key.TMDB(), key.Season())
	if e != nil {
		return e
	}
	season := seasonToTitle(show, tmdbSeasonSummary(d))
	var episodes []core.Title
	for _, ep := range d.Episodes {
		if !episodeKeyFits(ep.SeasonNumber, ep.EpisodeNumber) {
			continue
		}
		row := episodeToTitle(show, d.Name, ep)
		episodes = append(episodes, row)
	}
	dateSeasonFromAiredEpisodes(&season, episodes, c.now())
	season.ChildCount = len(episodes)
	items := []upsertItem{{t: season, o: upsertOpts{detail: true, airDates: true}}}
	for _, row := range episodes {
		items = append(items, upsertItem{t: row, o: upsertOpts{airDates: true}})
	}
	return c.writeLocalPage(ctx, items, false)
}
