package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

type minimumPageKey struct{}

// localDetail reads stored pages immediately. Only the first open may fetch
// the one provider payload needed for that page; the rest belongs to one
// deduplicated show-discovery job. Its season flights are shared with demand.
func (c *Catalog) localDetail(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	if key.Kind() == core.KindSeason {
		// Metadata can still display a season summary while its episode list
		// is unavailable. Explicit episode reads check the same fill's result.
		fillErr := c.ensureSeasonPage(ctx, key)
		if errors.Is(fillErr, context.Canceled) {
			return nil, fillErr
		}
		if title, readErr := c.seasonTitleFromMirror(ctx, key); readErr == nil || fillErr == nil || !errors.Is(readErr, core.ErrNotFound) {
			return title, readErr
		}
		return nil, fillErr
	}
	if !c.TMDBConfigured() {
		return c.StoredTitle(ctx, key)
	}
	lookup := ctx
	if key.Kind() == core.KindShow {
		lookup = context.WithValue(ctx, minimumPageKey{}, true)
	}
	stored, err := c.loadByKey(lookup, key)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return nil, err
	}
	if key.Kind() == core.KindShow && (stored == nil || !stored.detail) {
		held, readErr := c.hasStoredShowChildren(ctx, key)
		if readErr != nil {
			return nil, readErr
		}
		if held {
			if stored == nil {
				return nil, core.ErrNotFound
			}
			// The minimum read skipped facts needed for viewer policy.
			title, readErr := c.StoredTitle(ctx, key)
			if readErr == nil {
				c.loadSeasonsLater(ctx, key.TMDB(), nil)
			}
			return title, readErr
		}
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
	fillErr := c.refreshMissError(refresh)
	if fillErr == nil {
		fetch := func(bg context.Context) error {
			// A queued viewer may win admission just after another flight
			// committed. Recheck the row itself before spending an API call.
			var detailed int
			e := c.db.QueryRowContext(bg, `SELECT detail FROM catalog_titles WHERE key=?`, int64(key)).Scan(&detailed)
			if e == nil && (detailed != 0 || key.Kind() == core.KindEpisode) {
				return nil
			}
			if e != nil && !errors.Is(e, sql.ErrNoRows) {
				return e
			}
			if key.Kind() == core.KindEpisode {
				return c.writeSeasonPage(bg, key)
			}
			d, e := c.tmdb().TVDetails(bg, key.TMDB())
			if e != nil {
				return e
			}
			title := c.tvDetailsToTitle(bg, d)
			items := []upsertItem{{t: title, o: upsertOpts{detail: true, browsable: c.meetsThreshold(title)}}}
			var seasons []core.Title
			for _, summary := range d.Seasons {
				if !episodeKeyFits(summary.SeasonNumber, 0) {
					continue
				}
				seasons = append(seasons, seasonToTitle(title, summary))
			}
			if err := c.dateSeasonSummaries(bg, title, d, seasons); err != nil {
				return err
			}
			for _, season := range seasons {
				items = append(items, upsertItem{t: season, o: upsertOpts{airDates: true}})
			}
			if err := c.writeLocalPage(bg, items, true); err != nil {
				return err
			}
			signalHydrationPublication(bg)
			return nil
		}
		if key.Kind() == core.KindShow {
			fillErr = c.waitForShowPublication(ctx, key, fetch)
		} else {
			fillErr = c.waitForPublication(ctx, refresh, fetch)
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if errors.Is(fillErr, context.Canceled) {
		return nil, fillErr
	}
	if key.Kind() == core.KindShow {
		title, err := c.showAfterColdWait(ctx, key, fillErr)
		if err == nil && !core.CompleteEpisodeList(ctx, key) {
			c.loadSeasonsLater(ctx, key.TMDB(), nil)
		}
		return title, err
	}
	title, readErr := c.StoredTitle(lookup, key)
	if readErr == nil {
		if !core.CompleteEpisodeList(ctx, key) {
			c.loadSeasonsLater(ctx, key.TMDB(), nil)
		}
		return title, nil
	}
	if !errors.Is(readErr, core.ErrNotFound) {
		return nil, readErr
	}
	if fillErr != nil {
		return nil, coldPublicationError(fillErr)
	}
	return nil, readErr
}

// coldShowSeasons includes premiered summaries while their episode mirrors
// are pending. Both row types come from the same indexed season read.
func (c *Catalog) coldShowSeasons(ctx context.Context, show *core.Title) ([]core.Title, error) {
	read := func() ([]core.Title, error) {
		items, derived, err := c.showSeasonsFromMirror(ctx, show, true)
		if err == nil && (derived || len(items) == 0 && show.ChildCount > 0) {
			c.repairShowSeasonsLater(ctx, show.Key, derived)
		}
		return items, err
	}
	items, err := read()
	if err != nil {
		return nil, err
	}

	if !core.CompleteEpisodeList(ctx, show.Key) {
		running, loadErr := c.loadSeasonsLater(ctx, show.Key.TMDB(), nil)
		if len(items) == 0 {
			if running || errors.Is(loadErr, core.ErrNotAvailable) {
				// Nothing to list yet: the seasons have no date, or other
				// series load first. An app must ask again, not take the
				// empty list for the answer.
				core.ReportDetailPending(ctx, show.Key, "seasons", "episodes")
				return items, ctx.Err()
			}
			return read()
		}
		for _, item := range items {
			if !item.SeasonSummaryOnly {
				continue
			}
			if running || loadErr != nil {
				core.ReportDetailPending(ctx, show.Key, "episodes")
				return items, ctx.Err()
			}
			// The job completed between the first read and admission.
			return read()
		}
	}
	return items, nil
}

func (c *Catalog) repairShowSeasonsLater(ctx context.Context, key core.RatingKey, derived bool) {
	id := key.TMDB()
	refresh := showRefreshKey(id)
	c.hydrateMu.Lock()
	coolingDown := c.now().Before(c.seasonRepairAfter[id])
	c.hydrateMu.Unlock()
	if coolingDown || c.refreshMissed(refresh) {
		return
	}
	_ = c.hydrate(ctx, refresh, 0, func(bg context.Context) error {
		c.hydrateMu.Lock()
		now := c.now()
		if now.Before(c.seasonRepairAfter[id]) || c.refreshMissed(refresh) {
			c.hydrateMu.Unlock()
			return nil
		}
		c.hydrateMu.Unlock()
		defer func() {
			// Publish the cooldown before releasing the shared show flight,
			// even if the snapshot was already fresh or the fetch failed.
			c.hydrateMu.Lock()
			defer c.hydrateMu.Unlock()
			now := c.now()
			for showID, until := range c.seasonRepairAfter {
				if !now.Before(until) {
					delete(c.seasonRepairAfter, showID)
				}
			}
			if c.seasonRepairAfter == nil {
				c.seasonRepairAfter = make(map[int64]time.Time)
			}
			c.seasonRepairAfter[id] = now.Add(refreshMissTTL)
		}()
		if !derived {
			// A fresh provider snapshot can legitimately have no listable
			// seasons. Check inside the flight in case another read just
			// published that snapshot.
			stored, err := c.loadByKey(bg, key)
			if err != nil || c.showFresh(stored) {
				return err
			}
		}
		return c.fetchShowDetails(bg, id)
	})
}

func (c *Catalog) showSeasonsFromMirror(ctx context.Context, show *core.Title, includeSummaries bool) ([]core.Title, bool, error) {
	items, err := c.seasonsOfShowMode(ctx, show.Key.TMDB(), includeSummaries)
	if err != nil || show.Key.Allocated() || show.ManualType != "" {
		return items, false, err
	}
	derived, err := c.seasonsFromStoredEpisodes(ctx, *show, nil)
	if err != nil {
		return nil, false, err
	}
	seen := make(map[int]bool, len(items)+len(derived))
	merged := items[:0]
	for _, group := range [][]core.Title{items, derived} {
		for _, item := range group {
			if !seen[item.Season] {
				seen[item.Season] = true
				merged = append(merged, item)
			}
		}
	}
	sort.Slice(merged, func(i, j int) bool { return merged[i].Season < merged[j].Season })
	return merged, len(derived) > 0, nil
}

// Legacy mirrors can have episodes without a season row. Build the missing
// season metadata in memory, using the same release and pin gates as its
// episode page. A stored season row remains authoritative.
func (c *Catalog) seasonsFromStoredEpisodes(ctx context.Context, show core.Title, season *int) ([]core.Title, error) {
	now := c.now()
	query := `SELECT ep.season, COUNT(*), COALESCE(MIN(NULLIF(ep.season_title,'')),''),
		MIN(CASE WHEN ep.release_known=1 THEN ep.released_ts END),
		MAX(CASE WHEN ep.release_known=1 AND ep.released_ts<=? THEN ep.released_ts END),
		MAX(NULLIF(ep.added_at,0))
		FROM catalog_titles AS ep` + c.indexedBy("catalog_titles_show") + `
		WHERE ep.show_key=? AND ep.type='episode' AND ep.key<5000000000000000 AND ep.adult=0
		AND ep.season>=0 AND ep.season<1000 AND ` + c.orPlaybackPin(ctx, "ep", "(ep.release_known=1 AND ep.released_ts<=?)") + `
		AND NOT EXISTS (SELECT 1 FROM catalog_titles s WHERE s.show_key=ep.show_key AND s.season=ep.season AND s.type='season')
		AND ` + c.canonicalHeaderlessEpisodeMembership("ep", "?")
	args := []any{now.Unix(), show.Key, now.Unix(), show.Key}
	if season != nil {
		query += ` AND ep.season=?`
		args = append(args, *season)
	}
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), query+` GROUP BY ep.season ORDER BY ep.season`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	show.IDs.TMDB = show.Key.TMDB()
	var items []core.Title
	for rows.Next() {
		var summary tmdb.SeasonSummary
		var released, latestAired, storedAdded sql.NullInt64
		if err := rows.Scan(&summary.SeasonNumber, &summary.EpisodeCount, &summary.Name, &released, &latestAired, &storedAdded); err != nil {
			return nil, err
		}
		title := seasonToTitle(show, summary)
		if released.Valid {
			title.Released = time.Unix(released.Int64, 0).UTC()
			title.Year = title.Released.Year()
		}
		if latestAired.Valid {
			title.AddedAt = time.Unix(latestAired.Int64, 0).UTC()
		} else if storedAdded.Valid {
			title.AddedAt = time.Unix(storedAdded.Int64, 0).UTC()
		}
		title.LeafCount = title.ChildCount
		items = append(items, title)
	}
	return items, rows.Err()
}

// Use raw row presence to decide whether publication can wait. Release and
// viewer policy are applied independently when projecting the stored page.
func (c *Catalog) hasStoredShowChildren(ctx context.Context, key core.RatingKey) (bool, error) {
	return reqmemo.Do(ctx, fmt.Sprintf("catalog:stored-show-children:%p:%d", c, key), func() (bool, error) {
		var held bool
		err := c.metadataReader(ctx).QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM catalog_titles`+
			c.indexedBy("catalog_titles_show")+` WHERE show_key=? AND type IN ('season','episode') AND key<5000000000000000)`, key).Scan(&held)
		return held, err
	})
}

// Compare every aired, addressable season against its own committed mirror.
func (c *Catalog) showEpisodeListState(ctx context.Context, key core.RatingKey) (ready, hasEpisodes, summaryOnly, discoverSpecials bool, err error) {
	var detail sql.NullBool
	var missing bool
	missingSpecials := c.specialsNotFound(key.TMDB())
	err = c.metadataReader(ctx).QueryRowContext(ctx, `SELECT
		(SELECT detail FROM catalog_titles WHERE key=?),
		EXISTS (SELECT 1 FROM catalog_titles`+c.indexedBy("catalog_titles_show")+`
			WHERE show_key=? AND type='episode' AND key<5000000000000000),
		EXISTS (SELECT 1 FROM catalog_titles s`+c.indexedBy("catalog_titles_show_seasons")+`
			WHERE s.show_key=? AND s.type='season' AND s.season>=0 AND s.season<1000
			AND s.key<5000000000000000 AND s.manual_type=''
			AND s.released_ts<=? AND s.child_count>0
			AND NOT (s.season=0 AND (s.released_ts=0 OR ?<>0) AND EXISTS
				(SELECT 1 FROM catalog_titles sh WHERE sh.key=s.show_key AND sh.detail=1))
			AND (s.detail=0 OR s.child_count>(SELECT COUNT(*) FROM catalog_titles e`+c.indexedBy("catalog_titles_show")+`
				WHERE e.show_key=s.show_key AND e.season=s.season AND e.type='episode'
				AND e.key<5000000000000000))),
		EXISTS (SELECT 1 FROM catalog_titles WHERE key=? AND type='season' AND manual_type=''
			AND (released_ts=0 OR ?<>0) AND detail=0 AND child_count>0)`,
		key, key, key, c.now().Unix(), missingSpecials, core.SeasonKey(key.TMDB(), 0), missingSpecials).
		Scan(&detail, &hasEpisodes, &missing, &discoverSpecials)
	return (detail.Bool || hasEpisodes) && !missing, hasEpisodes, detail.Valid && !detail.Bool, discoverSpecials, err
}

// A title and its children share one cold wait within the response.
func (c *Catalog) waitForShowPublication(ctx context.Context, key core.RatingKey, fetch func(context.Context) error) error {
	type result struct{ err error }
	wait, _ := reqmemo.Do(ctx, fmt.Sprintf("catalog:show-publication:%p:%d", c, key), func() (result, error) {
		discovery := ctx.Value(deferAiredCountsKey{}) == true
		if core.CompleteEpisodeList(ctx, key) && (discovery || core.ColdPublicationWait(ctx) > 0) {
			return result{err: c.waitForTVPublication(ctx, showRefreshKey(key.TMDB()), fetch)}, nil
		}
		return result{err: c.waitForPublication(ctx, showRefreshKey(key.TMDB()), fetch)}, nil
	})
	return wait.err
}

func (c *Catalog) showAfterColdWait(ctx context.Context, key core.RatingKey, fillErr error) (*core.Title, error) {
	if errors.Is(fillErr, context.Canceled) {
		return nil, fillErr
	}
	stored, err := c.loadByKey(ctx, key)
	if err == nil {
		return &stored.t, nil
	}
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return nil, err
	}
	if errors.Is(fillErr, core.ErrDetailPending) {
		return nil, errors.Join(core.ErrNotAvailable, fillErr)
	}
	if fillErr != nil {
		return nil, coldPublicationError(fillErr)
	}
	return nil, core.ErrNotFound
}

func (c *Catalog) seasonTitleFromMirror(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	title, err := c.StoredTitle(ctx, key)
	if title != nil && title.ShowTitle != "" {
		return title, nil
	}
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return title, err
	}
	show := core.Title{Key: key.Parent()}
	parent, err := c.StoredTitle(ctx, show.Key)
	if err == nil {
		show = *parent
	} else if !errors.Is(err, core.ErrNotFound) {
		return nil, err
	}
	if title != nil {
		title.ShowTitle = show.Title
		return title, nil
	}
	season := key.Season()
	items, err := c.seasonsFromStoredEpisodes(ctx, show, &season)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		// The season row may have been committed after the initial read.
		return c.StoredTitle(ctx, key)
	}
	return &items[0], nil
}

func (c *Catalog) indexedSeasonSummaries() string {
	return ` FROM catalog_titles` + c.indexedBy("catalog_titles_show") + ` WHERE type='season' AND show_key=?`
}

// The discovery job owns show seasons and episodes. A completed season must
// not inherit pending work belonging to the show's other seasons.
func (c *Catalog) reportDetailPending(ctx context.Context, key core.RatingKey) {
	if key.Kind() != core.KindShow && key.Kind() != core.KindSeason {
		return
	}
	c.hydrateMu.Lock()
	running := c.seasonLoading[key.TMDB()] != nil
	show := c.hydrating[showRefreshKey(key.TMDB())]
	season := c.hydrating[seasonRefreshKey(key.TMDB(), key.Season())]
	showFlight := show != nil && !show.isPublished()
	seasonFlight := season != nil && !season.isPublished()
	c.hydrateMu.Unlock()
	if key.Kind() == core.KindShow {
		if showFlight {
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

// A chunk may be stored before the season has been published.
func (c *Catalog) seasonPublished(ctx context.Context, key core.RatingKey) (bool, error) {
	var published bool
	err := c.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM catalog_titles WHERE key=? AND detail=1)`, key).Scan(&published)
	return published, err
}

func (c *Catalog) ensureSeasonPage(ctx context.Context, key core.RatingKey) error {
	// Keep the outcome, including a pending fill, for this request.
	// A parent metadata lookup and its children share one wait.
	type result struct{ err error }
	page, _ := reqmemo.Do(ctx, fmt.Sprintf("catalog:ensure-season-page:%p:%d", c, key), func() (result, error) {
		return result{err: c.fillSeasonPage(ctx, key, true)}, nil
	})
	return page.err
}

func (c *Catalog) fillSeasonPage(ctx context.Context, key core.RatingKey, serveStored bool) error {
	if !c.TMDBConfigured() {
		return nil
	}
	ready, err := c.seasonPageReady(ctx, key)
	if err != nil {
		return err
	}
	if ready {
		c.refreshOpenSeason(ctx, key)
		return nil
	}
	refresh := seasonRefreshKey(key.TMDB(), key.Season())
	fetch := func(bg context.Context) error {
		ready, err := c.seasonPageReady(bg, key)
		if ready || err != nil {
			return err
		}
		return c.writeSeasonPage(bg, key)
	}
	miss := c.refreshMissError(refresh)
	if miss != nil || (serveStored && c.showPublicationFailed(key.TMDB())) {
		if serveStored {
			if available, readErr := c.seasonPublished(ctx, key); available || readErr != nil {
				return readErr
			}
		}
		if miss != nil {
			return coldPublicationError(miss)
		}
	}
	// An explicit season page needs the completed local episode mirror.
	err = c.waitForPublication(ctx, refresh, fetch)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, context.Canceled) {
		return err
	}

	// A background refresh can race the deadline or finish with an error
	// after publishing the data. Read the committed state before replying.
	ready, readErr := c.seasonPageReady(ctx, key)
	if ready || readErr != nil {
		return readErr
	}
	if serveStored {
		if available, readErr := c.seasonPublished(ctx, key); available || readErr != nil {
			return readErr
		}
	}
	if err == nil {
		return core.ErrNotAvailable
	}
	return coldPublicationError(err)
}

// Refresh a warm on-demand page through the same bounded flight as a cold
// fill. Keep serving its mirrored rows while TMDB catches up.
func (c *Catalog) refreshOpenSeason(ctx context.Context, key core.RatingKey) {
	if key.Allocated() || c.refreshMissed(seasonRefreshKey(key.TMDB(), key.Season())) {
		return
	}
	var detailAt int64
	var active, missingAir bool
	err := c.db.QueryRowContext(ctx, `SELECT season.detail_at,
		(season.season>0 AND LOWER(series.status)='returning series' AND series.child_count<=season.season),
		EXISTS(SELECT 1 FROM catalog_titles ep
		 LEFT JOIN catalog_episode_provider_air p ON p.key=ep.key
		 WHERE ep.show_key=series.key AND ep.season=season.season AND ep.type='episode'
		 AND ep.key<5000000000000000 AND ep.manual_type='' AND p.key IS NULL)
		FROM catalog_titles season JOIN catalog_titles series ON series.key=?
		WHERE season.key=? AND season.manual_type=''`, key.Parent(), key).Scan(&detailAt, &active, &missingAir)
	// Earlier cold fills mirrored episodes without their provider-air rows.
	// Refresh them through the shared season flight, including finished seasons.
	if err != nil || (!missingAir && (!active || !c.activeSeasonDatesDue(ctx, key, time.Unix(detailAt, 0)))) {
		return
	}
	if show, err := c.StoredTitle(ctx, key.Parent()); err == nil {
		var opts seasonRefreshOptions
		if detailAt != 0 {
			// time.Unix(0, 0) is not the zero time: only a real snapshot counts as observed.
			opts.observedDetailAt = time.Unix(detailAt, 0)
		}
		_ = c.refreshSeason(ctx, key.TMDB(), show, key.Season(), false, opts)
	}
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
	if err := c.storeColdSeasonDetails(ctx, &show, d); err != nil {
		return err
	}
	signalHydrationPublication(ctx)
	// Prepare scene numbering as on the regular season refresh path, so
	// Play can use the cached crosswalk as soon as it has been built.
	if !core.MetadataRefreshRequested(ctx) {
		c.cacheReleaseCrosswalk(ctx, &show, tmdbAired)
	}
	return nil
}

// Publish the season and all its episodes together. Cold show discovery
// shares this writer with an explicit season open.
func (c *Catalog) storeColdSeasonDetails(ctx context.Context, show *core.Title, d *tmdb.SeasonDetails) error {
	season := seasonToTitle(*show, tmdbSeasonSummary(d))
	var episodes []core.Title
	for _, ep := range d.Episodes {
		if !episodeKeyFits(ep.SeasonNumber, ep.EpisodeNumber) {
			continue
		}
		row := episodeToTitle(*show, d.Name, ep)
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
