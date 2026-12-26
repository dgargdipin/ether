package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// settledReleaseAge is how long after theatrical/series release a movie or an
// ended TV show's detailed metadata (credits, keywords, runtime, certification)
// is mostly stable. A detail read checks it infrequently between change feeds.
const (
	settledReleaseAge  = 90 * 24 * time.Hour
	settledDetailTTL   = 180 * 24 * time.Hour
	activeSeasonTTL    = time.Hour
	caughtUpRefreshTTL = 15 * time.Minute
	// refreshMissTTL is how long a failed metadata read is not retried.
	// Library lists call Get per row; without this, one outage becomes one
	// network wait per title.
	refreshMissTTL = time.Minute
)

func showRefreshKey(id int64) string  { return fmt.Sprintf("show:%d", id) }
func movieRefreshKey(id int64) string { return fmt.Sprintf("movie:%d", id) }
func seasonRefreshKey(id int64, season int) string {
	return fmt.Sprintf("season:%d:%d", id, season)
}

type refreshFailure struct {
	at  time.Time
	err error
}

func (c *Catalog) refreshMissed(key string) bool {
	return c.refreshMissError(key) != nil
}

func (c *Catalog) refreshMissError(key string) error {
	c.refreshMissMu.Lock()
	defer c.refreshMissMu.Unlock()
	failure, ok := c.refreshMiss[key]
	if !ok {
		return nil
	}
	ttl := refreshMissTTL
	// A missing Specials season can later appear, but polling for it every
	// minute keeps otherwise warm shows doing unnecessary provider work.
	missingSpecials := strings.HasPrefix(key, "season:") && strings.HasSuffix(key, ":0") && errors.Is(failure.err, core.ErrNotFound)
	if missingSpecials {
		ttl = activeSeasonTTL
	}
	if c.now().Sub(failure.at) >= ttl {
		if !missingSpecials {
			delete(c.refreshMiss, key)
		}
		return nil
	}
	return failure.err
}

// Keep the last confirmed miss available to episode lists during revalidation.
func (c *Catalog) specialsNotFound(showID int64) bool {
	c.refreshMissMu.Lock()
	defer c.refreshMissMu.Unlock()
	return errors.Is(c.refreshMiss[seasonRefreshKey(showID, 0)].err, core.ErrNotFound)
}

func (c *Catalog) clearRefreshMiss(key string) {
	c.refreshMissMu.Lock()
	delete(c.refreshMiss, key)
	c.refreshMissMu.Unlock()
}

func (c *Catalog) noteRefreshMiss(key string, err error) {
	c.refreshMissMu.Lock()
	defer c.refreshMissMu.Unlock()
	if c.refreshMiss == nil {
		c.refreshMiss = map[string]refreshFailure{}
	}
	c.refreshMiss[key] = refreshFailure{at: c.now(), err: err}
}

func (c *Catalog) fresh(st *storedTitle) bool {
	return c.now().Before(c.freshUntil(st))
}

// freshUntil is when fresh(st) turns false; zero when it already is false for
// want of details.
func (c *Catalog) freshUntil(st *storedTitle) time.Time {
	// detailAt, not fetchedAt: summary upserts from sync, lists and search
	// refresh fetchedAt and would otherwise keep popular titles' details
	// (seasons, credits, release dates) from ever being refetched.
	if st == nil || !st.detail || st.detailAt.IsZero() {
		return time.Time{}
	}
	now := c.now()
	if st.t.Released.After(now) {
		return st.detailAt.Add(min(c.staleAfter, 6*time.Hour))
	}
	ttl := c.staleAfter
	settled := !st.t.Released.IsZero() && now.Sub(st.t.Released) > settledReleaseAge
	switch st.t.Type {
	case core.TypeMovie:
		if settled {
			ttl = max(ttl, settledDetailTTL)
		}
	case core.TypeShow:
		if settled && (strings.EqualFold(st.t.Status, "Ended") || strings.EqualFold(st.t.Status, "Canceled")) {
			ttl = max(ttl, settledDetailTTL)
		}
	}
	return st.detailAt.Add(ttl)
}

// Get returns a title from the mirror, fetching on demand when missing/stale.
func (c *Catalog) Get(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	if season, ok := c.preparedExportSeason(ctx, key); ok {
		return season, nil
	}
	t, err := c.getVisibleTitle(ctx, key)
	if t != nil {
		c.kickMovieYears([]core.Title{*t})
	}
	return t, err
}

func (c *Catalog) getVisibleTitle(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	key, err := c.ResolveTitleAlias(ctx, key)
	if err != nil {
		return nil, err
	}
	t, err := c.get(ctx, key)
	if err == nil {
		err = c.projectSingle(ctx, t)
	}
	// A season none of whose episodes has aired is not listed (seasonsOfShow)
	// and must not open directly either.
	if err == nil && !c.getVisible(ctx, t) {
		return nil, core.ErrNotFound
	}
	return t, err
}

func (c *Catalog) getVisible(ctx context.Context, t *core.Title) bool {
	return t != nil && (c.visibleTitle(t) || c.hasPinnedChild(ctx, t) || c.ArrLibraryDownloaded(ctx, t.Key))
}

// upcomingMovie permits metadata browsing only; playback still enforces release availability.
func (c *Catalog) upcomingMovie(t *core.Title) bool {
	return t != nil && c.config().ShowUpcomingMovies && t.Type == core.TypeMovie && t.IsFutureRelease(c.now())
}

func (c *Catalog) visibleTitle(t *core.Title) bool {
	return c.visibleTitleAt(context.Background(), t)
}

func (c *Catalog) visibleTitleAt(ctx context.Context, t *core.Title) bool {
	now, cfg := c.now(), c.config()
	return c.visibleLocalTitle(t) && (core.DetailCollectionPolicy(ctx) && t.Type == core.TypeMovie || c.HasPlaybackPin(t.Key) || c.upcomingMovie(t) ||
		(selectedEpisodeReleased(t, now) && (cfg.ReleaseMode != config.ModeDigital || c.homeVisibleAt(ctx, t, now, cfg.HomeReleaseOffsetDays))))
}

func (c *Catalog) visibleLocalTitle(t *core.Title) bool {
	return t != nil && !t.Adult && (t.Type != core.TypeSeason || listableSeason(t, c.now()))
}

// CachedGet serves the stored title with the same visibility gates as Get.
// An eligible legacy movie year can be corrected in the background.
func (c *Catalog) CachedGet(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	t, err := c.CachedTitle(ctx, key)
	if err != nil {
		return nil, err
	}
	if !c.visibleTitleAt(ctx, t) && !c.hasPinnedChild(ctx, t) && !c.ArrLibraryDownloaded(ctx, t.Key) {
		return nil, core.ErrNotFound
	}
	if !noReadWait(ctx) {
		c.kickMovieYears([]core.Title{*t})
	}
	return t, nil
}

func (c *Catalog) StoredTitle(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	return c.projectStoredTitle(ctx, key, false)
}

func (c *Catalog) projectStoredTitle(ctx context.Context, key core.RatingKey, refresh bool) (*core.Title, error) {
	t, err := c.storedTitleRead(ctx, key, refresh)
	if err != nil {
		return nil, err
	}
	if err := c.projectSingle(ctx, t); err != nil {
		return nil, err
	}
	return t, nil
}

func (c *Catalog) storedTitle(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	return c.storedTitleRead(ctx, key, false)
}

func (c *Catalog) storedTitleRead(ctx context.Context, key core.RatingKey, refresh bool) (*core.Title, error) {
	key, err := c.ResolveTitleAlias(ctx, key)
	if err != nil {
		return nil, err
	}
	st, err := c.readStoredTitle(ctx, key, false, refresh)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			if summary, ok := c.summaryTitle(key); ok {
				return &summary, nil
			}
		}
		return nil, err
	}
	return &st.t, nil
}

// bareStoredTitle is storedTitle without hydration: the title's own row
// (identity, type, flags), none of the facts a page shows (credits, genres,
// aired counts). Background work that needs only that reads one row for
// any show, however large its cast or episode list.
func (c *Catalog) bareStoredTitle(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	key, err := c.ResolveTitleAlias(ctx, key)
	if err != nil {
		return nil, err
	}
	if cached, ok := c.storedSnapshot(ctx, key, c.writeGen.Load(), c.minuteBucket()); ok {
		return &cached.t, nil
	}
	var detailAt int64
	st, err := scanTitle(extraScan{storedTitleRead{ctx: ctx, db: c.metadataReader(ctx), key: key}, []any{&detailAt}})
	if errors.Is(err, sql.ErrNoRows) {
		if summary, ok := c.summaryTitle(key); ok {
			return &summary, nil
		}
		return nil, core.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &st.t, nil
}

// RefreshStoredTitle reads the stored row again and replaces the cached title
// after a successful read.
// Portrait bytes use it when a credit changed inside the current cache minute.
func (c *Catalog) RefreshStoredTitle(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	return c.projectStoredTitle(ctx, key, true)
}

func (c *Catalog) get(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	if key.IsTitleKey() && (key.Allocated() || c.metadataSourceDefault.Load() != nil || !c.MetadataSources().Get(core.MetadataTMDB).Configured()) {
		t, err := c.storedTitle(ctx, key)
		if err == nil {
			if t.ManualType != "" || len(c.metadataSources.Configured()) == 0 || (noReadWait(ctx) && !core.ColdDetail(ctx, t.Key)) {
				return t, nil
			}
			source, err := c.titleDetailsSource(ctx, t)
			if err != nil {
				return nil, err
			}
			if t.Key.Allocated() || source != "" && source != core.MetadataTMDB {
				return c.sourceTitleDetails(ctx, t, source, false)
			}
			key = t.Key
		} else if !errors.Is(err, core.ErrNotFound) {
			return nil, err
		} else if key.Allocated() || !c.MetadataSources().Get(core.MetadataTMDB).Configured() {
			typ := core.TypeShow
			if key.Kind() == core.KindMovie {
				typ = core.TypeMovie
			}
			return c.openSourceTitle(ctx, key, typ)
		}
	}
	if (key.Kind() == core.KindSeason || key.Kind() == core.KindEpisode) && (key.Allocated() || c.canProjectAlternateOrders()) {
		parent, show, order, err := c.orderForParent(ctx, key)
		if err != nil {
			return nil, err
		}
		if parent != nil && show != nil && providerLayout(show, order) {
			if key.Kind() == core.KindSeason && !noReadWait(ctx) {
				if season, err := c.orderSeasonByKey(ctx, show.Key, order, key); err == nil {
					if err := c.ensureOrderSeason(ctx, show, order, season); err != nil {
						return nil, err
					}
				} else if !errors.Is(err, core.ErrNotFound) {
					return nil, err
				}
			}
			return parent, nil
		}
		if key.Allocated() {
			if parent != nil {
				return parent, nil
			}
			return nil, core.ErrNotFound
		}
	}

	if noReadWait(ctx) && (key.Kind() == core.KindShow || key.Kind() == core.KindSeason || key.Kind() == core.KindEpisode) {
		defer c.reportDetailPending(ctx, key)
		if core.ColdDetail(ctx, key) {
			return c.localDetail(ctx, key)
		}
		c.loadSeasonsLater(ctx, key.TMDB(), nil)
		if key.Kind() == core.KindSeason {
			return c.seasonTitleFromMirror(ctx, key)
		}
		return c.StoredTitle(ctx, key)
	}

	switch key.Kind() {
	case core.KindMovie:
		return c.getMovie(ctx, key.TMDB())
	case core.KindShow:
		return c.readShow(ctx, key.TMDB(), true)
	case core.KindSeason:
		return c.getSeason(ctx, key)
	case core.KindEpisode:
		return c.getEpisode(ctx, key)
	default:
		return nil, fmt.Errorf("%w: key %s", core.ErrNotFound, key)
	}
}

func (c *Catalog) getMovie(ctx context.Context, id int64) (*core.Title, error) {
	key := core.MovieKey(id)
	st, err := c.loadByKey(ctx, key)
	// Without a runtime and a cast it probably came from an add-on's list, which
	// earlier releases stored as complete. Opening its page asks TMDB.
	bare := err == nil && st.detail && core.ColdDetail(ctx, key) && st.t.Runtime == 0 && len(st.t.Cast) == 0 &&
		c.now().Sub(st.detailAt) >= bareFilmPause
	if err == nil && !bare && c.fresh(st) {
		return &st.t, nil
	}
	// A list summary is a read-through fallback, never a foreground mirror.
	summary, fromList := c.listSummary(key)
	if errors.Is(err, core.ErrNotFound) && fromList {
		st = &storedTitle{t: summary}
		err = nil
	}
	if !c.TMDBConfigured() {
		if err != nil {
			return nil, err
		}
		return &st.t, nil
	}
	if c.refreshMissed(movieRefreshKey(id)) {
		if err == nil {
			return &st.t, nil
		}
		return nil, core.ErrNotFound
	}
	var fetched *core.Title
	fetch := func(ctx context.Context) error {
		d, err := c.tmdb().MovieDetails(ctx, id)
		if err != nil {
			c.emitMetadataError(key, core.TypeMovie, err)
			return err
		}
		t := c.movieDetailsToTitle(ctx, d)
		fetched = &t
		var crowd *detailExtra
		if d.Recommendations != nil {
			crowd = c.crowdExtra(ctx, key, movieCrowdTitles(c, ctx, d.Recommendations))
		}
		return c.writeDetail(ctx, t, upsertOpts{browsable: c.meetsThreshold(t), detail: true, releaseDates: d.ReleaseDates}, crowd)
	}
	haveDetails := err == nil && st.detail && !bare
	wait := c.listReadWait(haveDetails, fromList)
	hydrateCtx := ctx
	if !haveDetails && noReadWait(ctx) && core.ColdDetail(ctx, key) {
		wait = hydrateWait
		hydrateCtx = WithReadWaitBudget(ctx, hydrateWait)
	}
	if ferr := c.hydrate(hydrateCtx, movieRefreshKey(id), wait, fetch); ferr != nil {
		if err == nil {
			if !haveDetails && core.ColdDetail(ctx, key) {
				core.ReportDetailPending(ctx, key, "details")
			}
			return &st.t, nil // serve stored details while the refresh runs or after it failed
		}
		if errors.Is(ferr, errHydrating) {
			return nil, core.ErrNotFound
		}
		return nil, ferr
	}
	if fetched != nil && warmOnly(ctx) {
		return fetched, nil
	}
	st2, err := c.loadByKey(ctx, key)
	if err != nil {
		return nil, err
	}
	return &st2.t, nil
}

func (c *Catalog) emitMetadataError(key core.RatingKey, mediaType core.MediaType, err error) {
	if c == nil || c.onMetadataError == nil || err == nil {
		return
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, tmdb.ErrNoKey) || errors.Is(err, core.ErrNotFound) {
		return
	}
	c.onMetadataError(MetadataErrorEvent{
		Provider:  "tmdb",
		TitleKey:  key,
		MediaType: mediaType,
		Error:     err.Error(),
	})
}

// fetchMovieDetails fetches and stores a movie's full details.
func (c *Catalog) fetchMovieDetails(ctx context.Context, id int64) error {
	return c.fetchMovieDetailsThen(ctx, id, nil)
}

// fetchMovieDetailsThen is fetchMovieDetails that calls answered once TMDB
// has returned the details, before they are converted and stored.
func (c *Catalog) fetchMovieDetailsThen(ctx context.Context, id int64, answered func()) error {
	d, err := c.tmdb().MovieDetails(ctx, id)
	if err != nil {
		c.emitMetadataError(core.MovieKey(id), core.TypeMovie, err)
		return err
	}
	if answered != nil {
		answered()
	}
	if core.MetadataRefreshRequested(ctx) && (d == nil || d.ID != id) {
		return fmt.Errorf("catalog: invalid movie details for %d", id)
	}
	t := c.movieDetailsToTitle(ctx, d)
	var crowd *detailExtra
	if d.Recommendations != nil {
		crowd = c.crowdExtra(ctx, core.MovieKey(id), movieCrowdTitles(c, ctx, d.Recommendations))
	}
	return c.writeDetail(ctx, t, upsertOpts{browsable: c.meetsThreshold(t), detail: true, releaseDates: d.ReleaseDates}, crowd)
}

// fetchShowDetails fetches and stores a series' full details and seasons.
func (c *Catalog) fetchShowDetails(ctx context.Context, id int64) error {
	d, err := c.tmdb().TVDetails(ctx, id)
	if err != nil {
		c.emitMetadataError(core.ShowKey(id), core.TypeShow, err)
		return err
	}
	if core.MetadataRefreshRequested(ctx) && (d == nil || d.ID != id) {
		return fmt.Errorf("catalog: invalid show details for %d", id)
	}
	t := c.tvDetailsToTitle(ctx, d)
	var crowd *detailExtra
	if d.Recommendations != nil {
		crowd = c.crowdExtra(ctx, core.ShowKey(id), tvCrowdTitles(c, ctx, d.Recommendations))
	}
	return c.storeShowDetails(ctx, t, d, crowd)
}

// readWait is how long a read waits for a TMDB refresh: not at all when it
// already has stored details to serve, otherwise at most hydrateWait.
func (c *Catalog) readWait(haveDetails bool) time.Duration {
	if haveDetails {
		return 0
	}
	return hydrateWait
}

// storeShowDetails mirrors a show's details and its season summaries, so a
// season TMDB has added since the last fetch becomes listable.
func (c *Catalog) storeShowDetails(ctx context.Context, t core.Title, d *tmdb.TVDetails, extra ...*detailExtra) error {
	var seasons []core.Title
	for _, s := range d.Seasons {
		if !episodeKeyFits(s.SeasonNumber, 0) {
			continue // its episodes have no rating keys (year-numbered seasons)
		}
		seasons = append(seasons, seasonToTitle(t, s))
	}
	if err := c.dateSeasonSummaries(ctx, t, d, seasons); err != nil {
		return err
	}
	// Publish season summaries before marking the show fresh. Readers can
	// use these stubs even while the episode payloads are still loading.
	if len(seasons) > 0 {
		if err := c.upsertSeasonRows(ctx, seasons, upsertOpts{airDates: true}); err != nil {
			return err
		}
	}
	return c.writeDetail(ctx, t, upsertOpts{browsable: c.meetsThreshold(t), detail: true}, extra...)
}

// showFresh shortens a Returning Series' detail TTL to activeSeasonTTL, as
// seasonFresh does for its latest season: the show details carry the season
// list, so a premiere is listed within the hour rather than after staleAfter.
func (c *Catalog) showFresh(st *storedTitle) bool {
	return c.now().Before(c.showFreshUntil(st))
}

func (c *Catalog) showFreshUntil(st *storedTitle) time.Time {
	until := c.freshUntil(st)
	if !until.IsZero() && strings.EqualFold(st.t.Status, "Returning Series") {
		until = minTime(until, st.detailAt.Add(min(c.staleAfter, activeSeasonTTL)))
	}
	return until
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func (c *Catalog) getShow(ctx context.Context, id int64) (*core.Title, error) {
	return c.readShow(ctx, id, false)
}

func (c *Catalog) readShow(ctx context.Context, id int64, detailRead bool) (*core.Title, error) {
	key := core.ShowKey(id)
	// A list snapshot may carry title facts without detail or freshness metadata.
	st, err := c.loadStoredTitle(ctx, key, true)
	if err == nil && c.showFresh(st) {
		return &st.t, nil
	}
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return nil, err
	}
	strict := scheduleRefresh(ctx)
	held := false
	if !strict && (st == nil || !st.detail) {
		var readErr error
		held, readErr = c.hasStoredShowChildren(ctx, key)
		if readErr != nil {
			return nil, readErr
		}
		if held && st == nil {
			return nil, core.ErrNotFound
		}
	}
	// List summaries can back ordinary reads while their details refresh.
	// An explicit open uses the persisted row or waits for publication.
	var fromList bool
	if st == nil && !core.ColdDetail(ctx, key) {
		var summary core.Title
		if summary, fromList = c.listSummary(key); fromList {
			st, err = &storedTitle{t: summary}, nil
		}
	}
	if !c.TMDBConfigured() {
		if err != nil {
			return nil, err
		}
		return &st.t, nil
	}
	cold := !strict && !held && core.ColdDetail(ctx, key) && (st == nil || !st.detail)
	if miss := c.refreshMissError(showRefreshKey(id)); miss != nil {
		if cold {
			return c.showAfterColdWait(ctx, key, miss)
		}
		if err == nil && !strict {
			return &st.t, nil
		}
		return nil, coldPublicationError(miss)
	}
	var fetched *core.Title
	fetch := func(work context.Context) error {
		if cold {
			var detailed bool
			err := c.db.QueryRowContext(work, `SELECT detail FROM catalog_titles WHERE key=?`, key).Scan(&detailed)
			if err == nil && detailed {
				return nil
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		d, err := c.tmdb().TVDetails(work, id)
		if err != nil {
			c.emitMetadataError(key, core.TypeShow, err)
			return err
		}
		t := c.tvDetailsToTitle(work, d)
		fetched = &t
		var crowd *detailExtra
		if d.Recommendations != nil {
			crowd = c.crowdExtra(work, key, tvCrowdTitles(c, work, d.Recommendations))
		}
		return c.storeShowDetails(work, t, d, crowd)
	}
	if cold {
		fillErr := c.waitForShowPublication(ctx, key, fetch)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return c.showAfterColdWait(ctx, key, fillErr)
	}
	if !strict && st != nil && st.detail && core.ClientRead(ctx) {
		_ = c.hydrate(ctx, showRefreshKey(id), 0, fetch)
		return &st.t, nil
	}
	wait := c.listReadWait(held || (st != nil && st.detail), fromList)
	// A direct read of stale details can wait within the usual budget.
	// Internal show lookups and list-only summaries keep their fast path.
	if strict || (detailRead && st != nil && st.detail && !core.LocalResponse(ctx)) {
		wait = hydrateWait
	}
	var fillErr error
	if !strict && st == nil && !noReadWait(ctx) {
		fillErr = c.waitForTVPublication(ctx, showRefreshKey(id), fetch)
	} else {
		fillErr = c.hydrate(ctx, showRefreshKey(id), wait, fetch)
	}
	if fillErr != nil {
		if err == nil && !strict && ctx.Err() == nil {
			return &st.t, nil
		}
		if !strict && ctx.Err() == nil &&
			(errors.Is(fillErr, errHydrating) || errors.Is(fillErr, context.DeadlineExceeded)) {
			// The show can commit before its refresh finishes writing the
			// rest of the payload. Read it with the live request context.
			stored, readErr := c.loadByKey(ctx, key)
			if readErr == nil {
				return &stored.t, nil
			}
			if !errors.Is(readErr, core.ErrNotFound) {
				return nil, readErr
			}
		}
		if err == nil && !strict && ctx.Err() == nil {
			return &st.t, nil
		}
		return nil, coldPublicationError(fillErr)
	}
	if warmOnly(ctx) && fetched != nil {
		return fetched, nil
	}
	if !strict && detailRead && st != nil && st.detail {
		// Keep the stored snapshot selected for this read. Later reads see
		// the refreshed details once the worker has published them.
		return &st.t, nil
	}
	st2, err := c.loadByKey(ctx, key)
	if err != nil {
		return nil, err
	}
	return &st2.t, nil
}

// ensureShow returns the show title, fetching if needed.
func (c *Catalog) ensureShow(ctx context.Context, showID int64) (*core.Title, error) {
	return c.getShow(ctx, showID)
}

func (c *Catalog) getSeason(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	title, err := c.readSeason(ctx, key.TMDB(), key.Season())
	if err != nil {
		// Fall back to stored season summary.
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if stored, readErr := c.seasonTitleFromMirror(ctx, key); !errors.Is(readErr, core.ErrNotFound) {
			return stored, readErr
		}
		if core.ColdDetail(ctx, key) {
			return nil, coldPublicationError(err)
		}
		return nil, err
	}
	return title, nil
}

// seasonFresh uses a shorter TTL (1h) for the latest season of an active
// Returning Series so shows airing multiple times a week (e.g. Sun/Wed/Thu)
// pick up same-day TMDB episode/air-date additions without waiting 24h.
func (c *Catalog) seasonFresh(st *storedTitle, show *core.Title) bool {
	return c.now().Before(c.seasonFreshUntil(st, show))
}

func (c *Catalog) seasonFreshUntil(st *storedTitle, show *core.Title) time.Time {
	until := c.freshUntil(st)
	if !until.IsZero() && activeSeason(show, st.t.Season) {
		until = minTime(until, st.detailAt.Add(min(c.staleAfter, activeSeasonTTL)))
	}
	return until
}

func activeSeason(show *core.Title, season int) bool {
	return show != nil && season > 0 && season >= show.ChildCount && strings.EqualFold(show.Status, "Returning Series")
}

// A new air date invalidates a pre-air snapshot. A caught-up season keeps
// polling on opens, since the next episode might have no date or row yet.
func (c *Catalog) activeSeasonDue(detailAt time.Time, lastAired, lastScheduled int64) bool {
	now := c.now()
	if lastAired > detailAt.Unix() {
		return true
	}
	ttl := activeSeasonTTL
	if lastScheduled <= now.Unix() {
		ttl = caughtUpRefreshTTL
	}
	return now.Sub(detailAt) >= min(c.staleAfter, ttl)
}

const seasonAirDateMaxima = `COALESCE(MAX(CASE WHEN released_ts<=? THEN released_ts END),0), COALESCE(MAX(released_ts),0)`

func (c *Catalog) activeSeasonDatesDue(ctx context.Context, key core.RatingKey, detailAt time.Time) bool {
	var lastAired, lastScheduled int64
	err := c.db.QueryRowContext(ctx, `SELECT `+seasonAirDateMaxima+` FROM catalog_titles`+c.indexedBy("catalog_titles_show")+
		` WHERE type='episode' AND show_key=? AND season=? AND key<5000000000000000 AND `+knownReleaseSQL,
		c.now().Unix(), key.Parent(), key.Season()).Scan(&lastAired, &lastScheduled)
	return err == nil && c.activeSeasonDue(detailAt, lastAired, lastScheduled)
}

// fetchSeason ensures season+episodes are in the mirror, fetching TMDB when
// missing or stale. Returns the season title.
func (c *Catalog) fetchSeason(ctx context.Context, showID int64, season int) (*core.Title, error) {
	return c.fetchSeasonOpts(ctx, showID, season, false, false, false)
}

func (c *Catalog) readSeason(ctx context.Context, showID int64, season int) (*core.Title, error) {
	return c.fetchSeasonOpts(ctx, showID, season, false, false, true)
}

// fetchSeasonOpts refreshes a season; force waits for TMDB, and
// knownMirrored says the caller already holds one of its episodes.
func (c *Catalog) fetchSeasonOpts(ctx context.Context, showID int64, season int, force, knownMirrored, serveStored bool) (*core.Title, error) {
	key := core.SeasonKey(showID, season)
	showCtx := ctx
	if core.ColdDetail(ctx, key) {
		showCtx = core.WithColdDetail(ctx, key.Parent())
	}
	show, err := c.ensureShow(showCtx, showID)
	if err != nil {
		return nil, err
	}
	// If season row is fresh-detailed and episodes exist, skip network.
	// Mirrored, not aired: a fresh season whose episodes are all still
	// to air must not refetch on every read.
	// A title cached by a list can lack the detail flag and timestamp.
	stored, lerr := c.loadStoredTitle(ctx, key, true)
	mirrored := knownMirrored
	if lerr == nil && !mirrored {
		if serveStored {
			mirrored, err = c.seasonPageReady(ctx, key)
			if err != nil {
				return nil, err
			}
		} else {
			mirrored, _ = c.seasonMirrored(ctx, showID, season, max(1, stored.t.ChildCount))
		}
	}
	strict := scheduleRefresh(ctx)
	opened := !strict && (core.ColdDetail(ctx, key) || core.ColdDetail(ctx, key.Parent()))
	if !force && lerr == nil && mirrored && c.seasonFresh(stored, show) &&
		(!opened || !activeSeason(show, season) || !c.activeSeasonDatesDue(ctx, key, stored.detailAt)) {
		return &stored.t, nil
	}
	// Only a published season can serve stored episodes during a failed
	// or pending fill. Individual episode chunks do not publish a season.
	storedEpisodes := func() (*core.Title, error) {
		if !serveStored || strict {
			return nil, nil
		}
		if lerr == nil {
			if stored.detail {
				return &stored.t, nil
			}
		} else if errors.Is(lerr, core.ErrNotFound) {
			items, err := c.seasonsFromStoredEpisodes(ctx, *show, &season)
			if err != nil {
				return nil, err
			}
			if len(items) > 0 {
				return &items[0], nil
			}
		}
		return nil, nil
	}
	if !c.TMDBConfigured() {
		if lerr == nil {
			return &stored.t, nil
		}
		if fallback, err := storedEpisodes(); fallback != nil || err != nil {
			return fallback, err
		}
		return nil, lerr
	}
	miss := c.refreshMissError(seasonRefreshKey(showID, season))
	if miss != nil || (serveStored && !strict && c.showPublicationFailed(showID)) {
		if lerr == nil && stored.detail && mirrored && !strict {
			return &stored.t, nil
		}
		if fallback, err := storedEpisodes(); fallback != nil || err != nil {
			return fallback, err
		}
		if miss != nil {
			return nil, coldPublicationError(miss)
		}
	}
	// A mirrored season can be served while it refreshes. A forced refresh
	// or a read that needs the season's first publication joins the flight.
	requirePublication := force || lerr != nil || !stored.detail || !mirrored
	// A cold fill may publish while this read is waiting to enter its
	// season flight. Recheck the mirror inside the flight before fetching.
	opts := seasonRefreshOptions{missingOnly: !force && !strict && (lerr != nil || !stored.detail || !mirrored)}
	if !force && !opts.missingOnly && lerr == nil && stored.detail && mirrored {
		opts.observedDetailAt = stored.detailAt
	}
	if err := c.refreshSeason(ctx, showID, show, season, requirePublication, opts); err != nil {
		if lerr == nil && stored.detail && mirrored && !strict {
			return &stored.t, nil
		}
		if !strict && ctx.Err() == nil && (errors.Is(err, errHydrating) || errors.Is(err, core.ErrDetailPending)) {
			// A season can be published while this reader waits for its fill.
			ready, readErr := c.seasonPageReady(ctx, key)
			if readErr != nil {
				return nil, readErr
			}
			if ready {
				return c.StoredTitle(ctx, key)
			}
		}
		if ctx.Err() == nil {
			if fallback, readErr := storedEpisodes(); fallback != nil || readErr != nil {
				return fallback, readErr
			}
		}
		return nil, err
	}
	st, err := c.loadByKey(ctx, key)
	if err != nil {
		return nil, err
	}
	return &st.t, nil
}

type seasonRefreshOptions struct {
	missingOnly      bool
	coldFill         bool      // use the show-wide cold fill's season writer
	observedDetailAt time.Time // freshness observed before joining the flight
}

// refreshSeason shares the same provider fetch and mirror write across title
// reads, show-wide loads, and callers already waiting on this season.
func (c *Catalog) refreshSeason(ctx context.Context, showID int64, show *core.Title, season int, requirePublication bool, opts seasonRefreshOptions) error {
	useFresh := !scheduleRefresh(ctx) && !opts.coldFill && activeSeason(show, season)
	fetchSeason := func(ctx context.Context) error {
		key := core.SeasonKey(showID, season)
		if !opts.observedDetailAt.IsZero() {
			// Another flight may have published and exited after the caller
			// decided this season was stale, leaving no running job to join.
			var detailAt int64
			err := c.db.QueryRowContext(ctx, `SELECT detail_at FROM catalog_titles WHERE key=?`, key).Scan(&detailAt)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			// Skip only when the newer snapshot is itself fresh. One published
			// before an air date passed is still stale and must refetch.
			if err == nil && detailAt > opts.observedDetailAt.Unix() {
				newer, loadErr := c.loadByKey(ctx, key)
				if loadErr != nil {
					return loadErr
				}
				if c.seasonFresh(newer, show) && (!activeSeason(show, season) || !c.activeSeasonDatesDue(ctx, key, newer.detailAt)) {
					return nil
				}
			}
		}
		if opts.missingOnly {
			ready, err := c.seasonPageReady(ctx, key)
			if ready || err != nil {
				return err
			}
		}
		client := c.tmdb()
		fetch := client.SeasonDetails
		if fresh, ok := client.(interface {
			SeasonDetailsFresh(context.Context, int64, int) (*tmdb.SeasonDetails, error)
		}); ok && useFresh {
			// The transport cache can still hold the pre-air response.
			fetch = fresh.SeasonDetailsFresh
		}
		details, err := fetch(ctx, showID, season)
		if err != nil {
			return err
		}
		var writeErr error
		if opts.missingOnly && (opts.coldFill || ctx.Value(deferAiredCountsKey{}) == true) {
			writeErr = c.storeColdSeasonDetails(store.DetachQueryStats(ctx), show, details)
		} else {
			writeErr = c.storeSeasonDetails(ctx, show, details, false)
		}
		if writeErr != nil {
			return writeErr
		}
		if season == 0 {
			c.clearRefreshMiss(seasonRefreshKey(showID, season))
		}
		signalHydrationPublication(ctx)
		c.cacheReleaseCrosswalk(ctx, show, tmdbAired)
		return nil
	}
	refresh := seasonRefreshKey(showID, season)
	if scheduleRefresh(ctx) {
		return c.hydrate(ctx, refresh, hydrateWait, fetchSeason)
	}
	if requirePublication && !noReadWait(ctx) {
		return c.waitForTVPublication(ctx, refresh, fetchSeason)
	}
	return c.hydrate(ctx, refresh, 0, fetchSeason)
}

// storeSeasonDetails mirrors episode metadata from the season payload.
func (c *Catalog) storeSeasonDetails(ctx context.Context, show *core.Title, sd *tmdb.SeasonDetails, explicit bool) error {
	showID, season := show.IDs.TMDB, sd.SeasonNumber
	opts := upsertOpts{airDates: true, replaceMetadata: explicit}
	seasonName := sd.Name
	if seasonName == "" {
		seasonName = "Season " + itoa(season)
	}
	seasonT := seasonToTitle(*show, tmdbSeasonSummary(sd))
	eps := make([]core.Title, 0, len(sd.Episodes))
	for _, e := range sd.Episodes {
		if !episodeKeyFits(e.SeasonNumber, e.EpisodeNumber) {
			// Its rating key would decode as another title's episode.
			continue
		}
		eps = append(eps, episodeToTitle(*show, seasonName, e))
	}
	dateSeasonFromAiredEpisodes(&seasonT, eps, c.now())
	seasonT.ChildCount = len(eps)
	// The season payload supplies episode names, artwork and credits.
	// Keep the ordinary read's credit write behind initial publication.
	rows := eps
	credited := false
	if !explicit {
		rows = make([]core.Title, len(eps))
		for i, e := range eps {
			credited = credited || hasCredits(&e)
			e.Cast, e.Directors, e.Writers, e.Crew = nil, nil, nil, nil
			rows[i] = e
		}
	}
	// An unlisted season needs a header before any partial chunks can
	// commit so its rows are not mistaken for a legacy headerless mirror.
	if len(rows) > 1 {
		var headerExists bool
		if err := c.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM catalog_titles WHERE key=?)`, seasonT.Key).Scan(&headerExists); err != nil {
			return err
		}
		if !headerExists {
			if err := c.upsert(ctx, seasonT, upsertOpts{}); err != nil {
				return err
			}
		}
	}
	publish := upsertItem{t: seasonT, o: upsertOpts{detail: true, replaceMetadata: explicit}}
	if explicit {
		keys := make([]core.RatingKey, 0, len(rows))
		for _, row := range rows {
			keys = append(keys, row.Key)
		}
		err := c.upsertSeasonChunks(ctx, rows, opts, &publish, func(ctx context.Context, tx *sql.Tx) error {
			return c.removeMissingChildren(ctx, tx, show.Key, &season, keys)
		})
		if err == nil {
			c.clearRefreshMiss(seasonRefreshKey(showID, season))
		}
		return err
	}
	if err := c.upsertSeasonChunks(ctx, rows, opts, &publish, nil); err != nil {
		return err
	}
	if credited {
		_ = c.hydrate(ctx, seasonRefreshKey(showID, season)+":credits", 0, func(ctx context.Context) error {
			return c.upsertSeasonRows(ctx, eps, opts)
		})
	}
	return nil
}

// episodeKeyFits reports whether an episode's numbers fit its rating key
// (core.EpisodeKey: season < 1000, episode < 10000).
func episodeKeyFits(season, episode int) bool {
	return season >= 0 && season < 1000 && episode >= 0 && episode < 10_000
}

func tmdbSeasonSummary(sd *tmdb.SeasonDetails) tmdb.SeasonSummary {
	return tmdb.SeasonSummary{ID: sd.ID, Name: sd.Name, Overview: sd.Overview, SeasonNumber: sd.SeasonNumber,
		EpisodeCount: len(sd.Episodes), AirDate: sd.AirDate, PosterPath: sd.PosterPath, VoteAverage: sd.VoteAverage}
}

func (c *Catalog) getEpisode(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	stored, lerr := c.loadByKey(ctx, key)
	if lerr == nil && c.fresh(stored) {
		return &stored.t, nil
	}
	// A stored episode proves its season is mirrored, so the season check
	// needs no episode count.
	var fillErr error
	if errors.Is(lerr, core.ErrNotFound) && core.ColdDetail(ctx, key) {
		fillErr = c.fillSeasonPage(ctx, key.Parent(), false)
	} else {
		_, fillErr = c.fetchSeasonOpts(ctx, key.TMDB(), key.Season(), false, lerr == nil, false)
	}
	if fillErr != nil {
		if st, lerr := c.loadByKey(ctx, key); lerr == nil {
			return &st.t, nil
		}
		return nil, fillErr
	}
	st, err := c.loadByKey(ctx, key)
	if err != nil {
		return nil, err
	}
	return c.loadEpisodeExternalIDs(ctx, key, st), nil
}

// MaterializeEpisodeSeason uses the same cached season fill as getEpisode.
func (c *Catalog) MaterializeEpisodeSeason(ctx context.Context, key core.RatingKey) {
	if key.Kind() == core.KindSeason && c.TMDBConfigured() {
		_, _ = c.fetchSeason(ctx, key.TMDB(), key.Season())
	}
}

// MaterializeEpisodeIDs fills external IDs on an episode already mirrored by
// its season. It is useful when a provider identifies the episode without TMDB.
func (c *Catalog) MaterializeEpisodeIDs(ctx context.Context, key core.RatingKey) {
	if key.Kind() == core.KindEpisode {
		if st, err := c.loadByKey(ctx, key); err == nil {
			c.loadEpisodeExternalIDs(ctx, key, st)
		}
	}
}

func (c *Catalog) loadEpisodeExternalIDs(ctx context.Context, key core.RatingKey, st *storedTitle) *core.Title {
	// Best-effort episode external ids (its own IMDb id is useful to indexers).
	// A season refresh that just failed will fail these too; do not fan that
	// wait out across every episode in a list.
	refreshKey := "episode-ids:" + strconv.FormatUint(uint64(key), 10)
	if c.TMDBConfigured() && st.t.IDs.IMDB == "" && !c.refreshMissed(seasonRefreshKey(key.TMDB(), key.Season())) && !c.refreshing(seasonRefreshKey(key.TMDB(), key.Season())) && !c.refreshMissed(refreshKey) {
		stored := st.t
		fetch := func(ctx context.Context) error {
			ext, err := c.tmdb().EpisodeExternalIDs(ctx, key.TMDB(), key.Season(), key.Episode())
			if err != nil {
				return err
			}
			if ext == nil || (ext.IMDBID == "" && ext.TVDBID == 0) {
				c.noteRefreshMiss(refreshKey, core.ErrNotFound)
				return nil
			}
			t := stored
			t.IDs.IMDB = ext.IMDBID
			if ext.TVDBID != 0 {
				t.IDs.TVDB = ext.TVDBID
			}
			// Nil facets so the upsert keeps the stored rows. Keywords
			// especially: the loaded episode carries its show's (inherited
			// on read), which must not be saved as the episode's own.
			t.Cast, t.Directors, t.Writers, t.Crew = nil, nil, nil, nil
			t.Genres, t.Studios, t.Countries, t.Keywords, t.AlternativeTitles = nil, nil, nil, nil, nil
			return c.upsert(ctx, t, upsertOpts{detail: true})
		}
		if c.hydrate(ctx, refreshKey, hydrateWait, fetch) == nil {
			if st2, err := c.loadByKey(ctx, key); err == nil {
				return &st2.t
			}
		}
	}
	return &st.t
}

// seasonsOfShow lists a show's seasons that have aired: their own air date
// has passed and at least one episode has aired (queryTitles drops
// unreleased rows and applies aired counts).
func (c *Catalog) seasonsOfShow(ctx context.Context, showID int64) ([]core.Title, error) {
	return c.seasonsOfShowMode(ctx, showID, false)
}

func (c *Catalog) seasonsOfShowMode(ctx context.Context, showID int64, includeSummaries bool) ([]core.Title, error) {
	deferred, _ := ctx.Value(deferAiredCountsKey{}).(bool)
	items, err := reqmemo.Do(ctx, fmt.Sprintf("catalog:seasons:%p:%d:%d:%t:%t", c, showID, c.writeGen.Load(), deferred, includeSummaries), func() ([]core.Title, error) {
		return c.readSeasonsOfShow(ctx, showID, includeSummaries)
	})
	out := make([]core.Title, len(items))
	for i := range items {
		out[i] = cloneTitle(items[i])
	}
	return out, err
}

func (c *Catalog) readSeasonsOfShow(ctx context.Context, showID int64, includeSummaries bool) ([]core.Title, error) {
	if items, ok := c.exportChildrenFor(ctx, core.ShowKey(showID)); ok {
		return items, nil
	}
	// show_key, not show_tmdb: only show_key is indexed, and a show's
	// pages read its seasons and episodes many times.
	query := `SELECT ` + titleCols + ` FROM catalog_titles` + c.indexedBy("catalog_titles_show") + ` WHERE type='season' AND show_key=? ORDER BY season ASC`
	// With pins enabled, retain future season rows until we can check for pinned children.
	all, err := c.queryTitlesMode(ctx, c.playbackPins.Load() != nil, query, int64(core.ShowKey(showID)))
	if err != nil {
		return nil, err
	}
	out := all[:0]
	for i := range all {
		summary := includeSummaries && all[i].SeasonSummaryOnly && all[i].SeasonSummaryEpisodeCount > 0 && all[i].IsReleased(c.now())
		if !all[i].Adult && (summary || listableSeason(&all[i], c.now()) || c.hasPinnedChild(ctx, &all[i])) {
			out = append(out, all[i])
		}
	}
	return out, nil
}

// episodesOfSeason lists a season's aired episodes; queryTitles drops those
// with unknown or future air dates.
func (c *Catalog) episodesOfSeason(ctx context.Context, showID int64, season int) ([]core.Title, error) {
	if items, ok := c.exportChildrenFor(ctx, core.SeasonKey(showID, season)); ok {
		return items, nil
	}
	return c.queryTitles(ctx, `SELECT `+titleCols+` FROM catalog_titles`+c.indexedBy("catalog_titles_show")+` WHERE type='episode' AND key<5000000000000000 AND show_key=? AND season=? ORDER BY episode ASC`, int64(core.ShowKey(showID)), season)
}

const (
	seasonEpisodeScope      = `type='episode' AND key<5000000000000000 AND show_key=? AND season=? AND adult=0`
	seasonEpisodeAired      = knownReleaseSQL + ` AND released_ts<=?`
	airedSeasonEpisodeWhere = seasonEpisodeScope + " AND " + seasonEpisodeAired
)

// SeasonEpisodePage returns one window of a single catalogue season. The
// count uses the covering aired-season index; the page uses episode order
// within the requested season.
// A zero limit returns the whole season. Page limits are 1..1000.
// The first page checks season freshness, serving stored
// episodes while stale metadata refreshes. Later pages do not fetch.
func (c *Catalog) SeasonEpisodePage(ctx context.Context, show core.RatingKey, season, offset, limit int) (core.Page, error) {
	if show.Kind() != core.KindShow || season < 0 || offset < 0 || limit < 0 || limit > 1000 || (limit == 0 && offset != 0) {
		return core.Page{}, fmt.Errorf("catalog: season page out of range")
	}
	_, parent, order, err := c.orderForParent(ctx, show)
	if err != nil {
		return core.Page{}, err
	}
	if parent != nil && providerLayout(parent, order) {
		if offset == 0 {
			seasons, err := c.ensureOrderManifest(ctx, parent, order)
			if err != nil {
				return core.Page{}, err
			}
			if selected, ok := orderedSeason(seasons, season); ok {
				if err := c.ensureOrderSeason(ctx, parent, order, selected); err != nil {
					return core.Page{}, err
				}
			}
		}
		return c.orderedEpisodePage(ctx, parent, order, season, offset, limit, false)
	}
	if season >= 1000 {
		return core.Page{}, core.ErrNotFound
	}

	if noReadWait(ctx) {
		key := core.SeasonKey(show.TMDB(), season)
		defer c.reportDetailPending(ctx, key)
		if err := c.ensureSeasonPage(ctx, key); err != nil {
			return core.Page{}, err
		}
		return c.seasonEpisodeQuery(ctx, show.TMDB(), season, offset, limit)
	}
	if offset > 0 {
		return c.seasonEpisodeQuery(ctx, show.TMDB(), season, offset, limit)
	}
	_, fillErr := c.readSeason(ctx, show.TMDB(), season)
	if err := ctx.Err(); err != nil {
		return core.Page{}, err
	}
	page, err := c.seasonEpisodeQuery(ctx, show.TMDB(), season, offset, limit)
	if err != nil || page.Total > 0 || fillErr == nil {
		return page, err
	}
	if errors.Is(fillErr, core.ErrNotFound) {
		return core.Page{Items: []core.Title{}}, nil
	}
	return core.Page{}, fillErr
}

func (c *Catalog) seasonEpisodeQuery(ctx context.Context, showID int64, season, offset, limit int) (core.Page, error) {
	showKey := int64(core.ShowKey(showID))
	now := c.now().Unix()
	var total int
	from := `catalog_titles` + c.indexedBy("catalog_titles_show")
	where := airedSeasonEpisodeWhere
	countSQL := `SELECT COUNT(*) FROM catalog_titles` + c.indexedBy("catalog_titles_season_aired_count") + ` WHERE ` + airedSeasonEpisodeWhere
	countArgs := []any{showKey, season, now}
	if c.playbackPins.Load() != nil {
		const pinned = `EXISTS (SELECT 1 FROM resolver_pins p WHERE p.rating_key=catalog_titles.key)`
		where = seasonEpisodeScope + " AND ((" + seasonEpisodeAired + ") OR " + pinned + ")"
		// Air-date and pin branches are disjoint. A pin outside this
		// season never enters the query or its inputs.
		countSQL = "SELECT (" + countSQL + ") + (SELECT COUNT(*) FROM " + from +
			" WHERE " + seasonEpisodeScope + " AND NOT (" + seasonEpisodeAired + ") AND " + pinned + ")"
		countArgs = append(countArgs, showKey, season, now)
	}
	if limit == 0 {
		items, err := c.queryTitles(ctx, `SELECT `+titleCols+` FROM `+from+` WHERE `+where+` ORDER BY episode ASC`, showKey, season, now)
		return core.Page{Items: items, Total: len(items)}, err
	}

	if err := c.db.QueryRowContext(ctx, countSQL, countArgs...).Scan(&total); err != nil {
		return core.Page{}, err
	}
	if offset >= total {
		return core.Page{Items: []core.Title{}, Total: total}, nil
	}
	items, err := c.queryTitles(ctx, `SELECT `+titleCols+` FROM `+from+` WHERE `+where+` ORDER BY episode ASC LIMIT ? OFFSET ?`, showKey, season, now, limit, offset)
	if err != nil {
		return core.Page{}, err
	}
	if items == nil {
		items = []core.Title{}
	}
	return core.Page{Items: items, Total: total}, nil
}

// seasonMirrored checks whether the mirror has the advertised number of
// episodes, including episodes which have yet to air.
func (c *Catalog) seasonMirrored(ctx context.Context, showID int64, season, count int) (bool, error) {
	var exists bool
	err := c.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM catalog_titles`+c.indexedBy("catalog_titles_show")+` WHERE type='episode' AND key<5000000000000000 AND show_key=? AND season=? LIMIT 1 OFFSET ?)`, int64(core.ShowKey(showID)), season, count-1).Scan(&exists)
	return exists, err
}

// Children: seasons of a show, episodes of a season.
func (c *Catalog) Children(ctx context.Context, key core.RatingKey) ([]core.Title, error) {
	if items, ok := c.exportChildrenFor(ctx, key); ok {
		if key.Kind() == core.KindSeason {
			if _, exists := c.preparedExportSeason(ctx, key); !exists {
				return nil, core.ErrNotFound
			}
		} else if _, err := c.Get(ctx, key); err != nil {
			return nil, err
		}
		return items, nil
	}
	resolved, err := c.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	key = resolved.Key
	parent, show, order, err := c.orderForParent(ctx, key)
	if err != nil {
		return nil, err
	}
	canFallbackCanonical := show != nil && !show.Key.Allocated() && !key.Allocated() && show.IDs.TMDB > 0 && c.TMDBConfigured()
	orderSourceUnavailable := func() bool {
		src := c.metadataSources.Get(order.Source)
		return src == nil || !src.Configured()
	}
	if show != nil && providerLayout(show, order) {
		switch key.Kind() {
		case core.KindShow:
			seasons, err := c.ensureOrderManifest(ctx, show, order)
			if err != nil {
				if canFallbackCanonical && ctx.Err() == nil {
					break
				}
				return nil, err
			}
			if len(seasons) == 0 && canFallbackCanonical && orderSourceUnavailable() {
				break
			}
			retained, err := c.retainedSpecialCount(ctx, show.Key, order)
			if err != nil {
				return nil, err
			}
			out := make([]core.Title, 0, len(seasons))
			for _, season := range seasons {
				if season.Season == 0 && retained > 0 {
					season.EpisodeCount = max(season.EpisodeCount, 0) + retained
				}
				t := orderedSeasonTitle(show, order, season)
				if ((t.Released.IsZero() || t.IsReleased(c.now())) && (season.EpisodeCount != 0 || show.ManualType == "show")) || c.hasPinnedChild(ctx, &t) {
					if show.ManualType == "show" {
						t.ManualType = "season"
					}
					out = append(out, t)
				}
			}
			if _, found := orderedSeason(seasons, 0); !found && order.Source != core.MetadataTMDB && show.IDs.TMDB > 0 && !show.Key.Allocated() {
				if special, err := c.loadByKey(ctx, core.SeasonKey(show.IDs.TMDB, 0)); err == nil && c.visibleTitle(&special.t) {
					t := special.t
					t.ParentKey, t.EpisodeOrder = show.Key, order
					t.ChildCount, t.LeafCount = retained, retained
					out = append([]core.Title{t}, out...)
				} else if err != nil && !errors.Is(err, core.ErrNotFound) {
					return nil, err
				}
			}
			if err := c.hydrateShows(ctx, out); err != nil {
				return nil, err
			}
			return out, nil
		case core.KindSeason:
			manifestCtx := ctx
			if core.ColdDetail(ctx, key) {
				manifestCtx = core.WithColdDetail(ctx, show.Key)
			}
			seasons, err := c.ensureOrderManifest(manifestCtx, show, order)
			if err != nil {
				if canFallbackCanonical && ctx.Err() == nil {
					break
				}
				return nil, err
			}
			if len(seasons) == 0 && canFallbackCanonical && orderSourceUnavailable() {
				break
			}
			fallbackSeason := false
			for _, selected := range seasons {
				if selected.key == key {
					if err := c.ensureOrderSeason(ctx, show, order, selected); err != nil {
						if canFallbackCanonical && ctx.Err() == nil {
							fallbackSeason = true
							break
						}
						return nil, err
					}
					page, err := c.orderedEpisodePage(ctx, show, order, selected.Season, 0, allOrderedEpisodes, false)
					return page.Items, err
				}
			}
			if parent != nil && parent.Season == 0 && order.Source != core.MetadataTMDB && !key.Allocated() {
				page, err := c.orderedEpisodePage(ctx, show, order, 0, 0, allOrderedEpisodes, false)
				return page.Items, err
			}
			if fallbackSeason {
				break
			}
			return []core.Title{}, nil
		}
	}

	switch key.Kind() {
	case core.KindShow:
		if core.ColdDetail(ctx, key) && c.TMDBConfigured() && !key.Allocated() && resolved.ManualType == "" {
			items, err := c.coldShowSeasons(ctx, resolved)
			if err == nil && len(items) == 0 && c.reloadEmptySeries(ctx, resolved) {
				return c.coldShowSeasons(ctx, resolved)
			}
			return items, err
		}
		if !noReadWait(ctx) {
			if _, err := c.ensureShow(ctx, key.TMDB()); err != nil && !errors.Is(err, core.ErrDetailPending) {
				return nil, err
			}
		}
		items, _, err := c.showSeasonsFromMirror(ctx, resolved, false)
		if err == nil && len(items) == 0 && c.reloadEmptySeries(ctx, resolved) {
			items, _, err = c.showSeasonsFromMirror(ctx, resolved, false)
		}
		return items, err
	case core.KindSeason:
		if core.ColdDetail(ctx, key) {
			if err := c.ensureSeasonPage(ctx, key); err != nil {
				return nil, err
			}
		} else if !noReadWait(ctx) {
			if _, err := c.readSeason(ctx, key.TMDB(), key.Season()); err != nil {
				return nil, err
			}
		}
		out, err := c.episodesOfSeason(ctx, key.TMDB(), key.Season())
		if out == nil && err == nil {
			out = []core.Title{}
		}
		return out, err
	case core.KindMovie, core.KindEpisode:
		return []core.Title{}, nil
	default:
		return nil, fmt.Errorf("%w: key %s", core.ErrNotFound, key)
	}
}

// Grandchildren: all episodes of a show.
func (c *Catalog) Grandchildren(ctx context.Context, key core.RatingKey) ([]core.Title, error) {
	if key.Kind() != core.KindShow {
		if key.Kind() == core.KindSeason || key.Kind() == core.KindMovie || key.Kind() == core.KindEpisode {
			return []core.Title{}, nil
		}
		return nil, fmt.Errorf("%w: key %s", core.ErrNotFound, key)
	}
	complete := core.CompleteEpisodeList(ctx, key)
	if !complete && core.LocalResponse(ctx) && !noReadWait(ctx) {
		ctx = WithReadWaitBudget(ctx, 0)
	}
	_, show, order, err := c.orderForParent(ctx, key)
	if err != nil {
		return nil, err
	}
	if show != nil && providerLayout(show, order) {
		canFallback := !show.Key.Allocated() && show.IDs.TMDB > 0 && c.TMDBConfigured()
		src := c.metadataSources.Get(order.Source)
		srcUnavailable := src == nil || !src.Configured()
		seasons, err := c.ensureOrderManifest(ctx, show, order)
		if err != nil {
			if !canFallback || ctx.Err() != nil {
				return nil, err
			}
		} else if len(seasons) > 0 || !canFallback || !srcUnavailable {
			if !complete && noReadWait(ctx) && core.ColdDetail(ctx, key) {
				// Read the committed order in one pass. Refresh missing provider
				// episodes in a shared worker without making the list wait.
				if err := c.loadOrderedSeasonsLater(ctx, show, order, seasons); err != nil {
					return nil, coldPublicationError(err)
				}
				page, err := c.orderedEpisodePage(ctx, show, order, -1, 0, allOrderedEpisodes, false)
				return page.Items, err
			}
			seasonFailed := false
			if complete || core.ColdDetail(ctx, key) {
				if err := c.waitOrderedSeasons(ctx, show, order, seasons); err != nil {
					if errors.Is(err, core.ErrDetailPending) {
						if core.ReportPendingEpisodeList(ctx, key) {
							page, err := c.orderedEpisodePage(ctx, show, order, -1, 0, allOrderedEpisodes, false)
							return page.Items, err
						}
						return nil, showEpisodesPending(ctx, key)
					}
					if errors.Is(err, context.Canceled) || !canFallback || ctx.Err() != nil {
						return nil, err
					}
					seasonFailed = true
				}
			} else {
				for _, season := range c.pendingOrderedSeasons(order, seasons) {
					if err := c.ensureOrderSeason(ctx, show, order, season); err != nil {
						if !canFallback || ctx.Err() != nil {
							return nil, err
						}
						seasonFailed = true
						break
					}
				}
			}
			if !seasonFailed {
				page, err := c.orderedEpisodePage(ctx, show, order, -1, 0, allOrderedEpisodes, false)
				return page.Items, err
			}
		}
	}

	cold := core.ColdDetail(ctx, key) && !noReadWait(ctx)
	gen := c.writeGen.Load()
	minute := c.minuteBucket()
	c.cacheMu.RLock()
	if ent, ok := c.grandCache[key]; ok && !complete && !cold && ent.gen == gen && ent.minute == minute {
		items := make([]core.Title, len(ent.page.Items))
		for i := range ent.page.Items {
			items[i] = cloneTitle(ent.page.Items[i])
		}
		c.cacheMu.RUnlock()
		return items, nil
	}
	c.cacheMu.RUnlock()
	var seasons []core.Title
	if c.TMDBConfigured() && (complete || core.ColdDetail(ctx, key)) {
		title, err := c.Get(ctx, key)
		if err != nil {
			return nil, err
		}
		if !key.Allocated() && title.ManualType == "" {
			return c.canonicalShowEpisodeList(ctx, key)
		}
	}
	if (complete || cold) && c.TMDBConfigured() {
		// Unknown season premieres can be established by their first dated
		// episode. Future seasons are outside the aired episode listing.
		seasons, err = c.scanTitleKeys(ctx, `SELECT `+titleCols+` FROM catalog_titles`+c.indexedBy("catalog_titles_show")+
			` WHERE type='season' AND show_key=? AND released_ts<=? ORDER BY season`, int64(key), c.now().Unix())
	} else {
		seasons, err = c.Children(ctx, key)
	}
	if err != nil {
		return nil, err
	}
	if len(seasons) == 0 {
		if !c.TMDBConfigured() {
			var seasonRows int
			if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_titles`+c.indexedBy("catalog_titles_show")+` WHERE type='season' AND show_key=?`, int64(key)).Scan(&seasonRows); err == nil && seasonRows == 0 {
				out, err := c.queryTitles(ctx, `SELECT `+titleCols+` FROM catalog_titles`+c.indexedBy("catalog_titles_show")+` WHERE type='episode' AND show_key=? ORDER BY season ASC, episode ASC`, int64(key))
				if out == nil && err == nil {
					out = []core.Title{}
				}
				return out, err
			}
		} else if err := c.reportIncompleteShowEpisodes(ctx, key); err != nil {
			return nil, err
		}
		return []core.Title{}, nil
	}
	cacheable, err := c.loadSeasons(ctx, key.TMDB(), seasons)
	if err != nil {
		if !errors.Is(err, core.ErrDetailPending) || !core.ReportPendingEpisodeList(ctx, key) {
			return nil, err
		}
		cacheable = false
	}
	if !cacheable && !noReadWait(ctx) {
		if err := c.reportIncompleteShowEpisodes(ctx, key); err != nil {
			return nil, err
		}
	}
	// One membership bind keeps statement count fixed even for a series
	// with more seasons than SQLite's ordinary placeholder window.
	numbers := make([]core.RatingKey, len(seasons))
	for i, s := range seasons {
		numbers[i] = core.RatingKey(s.Season)
	}
	membership, args := c.keyMembership("season", false, numbers)
	args = append([]any{int64(key)}, args...)
	out, err := c.queryTitles(ctx, `SELECT `+titleCols+` FROM catalog_titles`+c.indexedBy("catalog_titles_show")+` WHERE type='episode' AND key<5000000000000000 AND show_key=? AND `+membership+` ORDER BY season ASC, episode ASC`, args...)
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = []core.Title{}
	}
	if cacheable && c.writeGen.Load() == gen {
		stored := make([]core.Title, len(out))
		for i := range out {
			stored[i] = cloneTitle(out[i])
		}
		c.cacheMu.Lock()
		if len(c.grandCache) >= 256 {
			c.grandCache = map[core.RatingKey]cachedBrowse{}
		}
		c.grandCache[key] = cachedBrowse{completeEpisodes: complete, page: core.Page{Items: stored, Total: len(stored)}, gen: gen, minute: minute}
		c.cacheMu.Unlock()
	}
	return out, nil
}

// ShowEpisodeListReady reports whether an indexed show page can use the
// canonical mirror without bypassing an outstanding season publication.
func (c *Catalog) ShowEpisodeListReady(ctx context.Context, key core.RatingKey) (bool, error) {
	if !c.TMDBConfigured() || key.Allocated() {
		return true, nil
	}
	ready, _, _, _, err := c.showEpisodeListState(ctx, key)
	return ready, err
}

func (c *Catalog) canonicalShowEpisodeList(ctx context.Context, key core.RatingKey) ([]core.Title, error) {
	ready, hasEpisodes, _, discoverSpecials, err := c.showEpisodeListState(ctx, key)
	if err != nil {
		return nil, err
	}
	if ready {
		if hasEpisodes || discoverSpecials {
			c.loadSeasonsLater(ctx, key.TMDB(), nil)
		}
		return c.storedShowEpisodes(ctx, key)
	}
	if noReadWait(ctx) && !core.CompleteEpisodeList(ctx, key) {
		running, loadErr := c.loadSeasonsLater(ctx, key.TMDB(), nil)
		if running || errors.Is(loadErr, core.ErrDetailPending) {
			return c.pendingCanonicalEpisodes(ctx, key)
		}
		// Discovery can finish between the state query and admission.
		ready, hasEpisodes, _, _, err := c.showEpisodeListState(ctx, key)
		if err != nil {
			return nil, err
		}
		if ready {
			return c.storedShowEpisodes(ctx, key)
		}
		if hasEpisodes {
			core.ReportPendingEpisodeList(ctx, key)
			return c.storedShowEpisodes(ctx, key)
		}
		if loadErr != nil {
			return nil, loadErr
		}
		return nil, core.ErrNotAvailable
	}
	seasons, err := c.scanTitleKeys(ctx, `SELECT `+titleCols+c.indexedSeasonSummaries()+
		` AND released_ts<=? AND season>=0 AND season<1000 AND child_count>0 ORDER BY season`, int64(key), c.now().Unix())
	if err != nil {
		return nil, err
	}
	var fillErr error
	if len(seasons) > 0 {
		_, fillErr = c.loadSeasons(ctx, key.TMDB(), seasons)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if errors.Is(fillErr, context.Canceled) {
		return nil, fillErr
	}
	ready, hasEpisodes, summaryOnly, _, err := c.showEpisodeListState(ctx, key)
	if err != nil {
		return nil, err
	}
	if ready {
		return c.storedShowEpisodes(ctx, key)
	}
	if errors.Is(fillErr, core.ErrDetailPending) {
		return c.pendingCanonicalEpisodes(ctx, key)
	}
	// A listed show can still be waiting for its first season summaries.
	// Legacy clients can display its page with an empty, pending episode list.
	awaitingSeasonSummaries := summaryOnly && len(seasons) == 0
	if (hasEpisodes || awaitingSeasonSummaries) && core.ReportPendingEpisodeList(ctx, key) {
		return c.storedShowEpisodes(ctx, key)
	}
	if fillErr != nil {
		return nil, fillErr
	}
	return nil, core.ErrNotAvailable
}

func (c *Catalog) pendingCanonicalEpisodes(ctx context.Context, key core.RatingKey) ([]core.Title, error) {
	if core.ReportPendingEpisodeList(ctx, key) {
		return c.storedShowEpisodes(ctx, key)
	}
	return nil, showEpisodesPending(ctx, key)
}

func (c *Catalog) reportIncompleteShowEpisodes(ctx context.Context, key core.RatingKey) error {
	if key.Allocated() {
		return nil
	}
	ready, _, _, _, err := c.showEpisodeListState(ctx, key)
	if err == nil && !ready {
		core.ReportPendingEpisodeList(ctx, key)
	}
	return err
}

func showEpisodesPending(ctx context.Context, key core.RatingKey) error {
	if core.CompleteEpisodeList(ctx, key) {
		return errors.Join(core.ErrNotAvailable, core.ErrDetailPending)
	}
	return core.ErrDetailPending
}

// Read episodes in the canonical season membership, including Specials and
// headerless episodes from incomplete mirrors. queryTitles applies release gates.
func (c *Catalog) storedShowEpisodes(ctx context.Context, key core.RatingKey) ([]core.Title, error) {
	items, err := c.queryTitles(ctx, `SELECT `+titleCols+` FROM catalog_titles ep`+c.indexedBy("catalog_titles_show")+
		` WHERE type='episode' AND key<5000000000000000 AND show_key=? AND `+c.canonicalEpisodeMembership("ep", "?")+
		` ORDER BY season ASC, episode ASC`, key, key)
	if items == nil && err == nil {
		items = []core.Title{}
	}
	return items, err
}

// seasonLoads bounds a show's concurrent season fetches.
const seasonLoads = 6

// loadSeasons brings a show's listed seasons into the mirror for a whole-show
// read. A season is fetched unless a season fetch has mirrored it: its season
// record is detailed and it has episodes. A mirrored season is refetched when
// stale only if it can still change: it is the latest season, it has episodes
// yet to air, or the show's refreshed summary counts more episodes than the
// mirror holds (a former latest season's final episodes). Otherwise it stays
// as mirrored until its own page or episodes are opened (fetchSeason), so a
// long-running show does not refetch every past season once its details go
// stale. Fetches run concurrently.
func (c *Catalog) loadSeasons(ctx context.Context, showID int64, seasons []core.Title) (bool, error) {
	cacheable, joinedDiscovery, err := c.loadSeasonSet(ctx, showID, seasons, true)
	if err != nil || !joinedDiscovery {
		return cacheable, err
	}
	// Discovery may have covered a smaller set. Recheck once after success.
	cacheable, _, err = c.loadSeasonSet(ctx, showID, seasons, false)
	return cacheable, err
}

func (c *Catalog) loadSeasonSet(ctx context.Context, showID int64, seasons []core.Title, joinDiscovery bool) (bool, bool, error) {
	// A season derived from stored episodes has no provider row to refresh.
	// With TMDB disabled, the stored episodes are the catalogue's answer.
	if !c.TMDBConfigured() {
		return true, false, ctx.Err()
	}
	showKey := core.ShowKey(showID)
	complete := core.CompleteEpisodeList(ctx, showKey)
	opened := complete || core.ColdDetail(ctx, showKey)
	if noReadWait(ctx) && !complete {
		// One bounded, deduplicated job owns cold season discovery. A detail
		// response must not re-read show/count metadata once per season, or
		// wait for the writes made by those refreshes.
		if err := c.reportIncompleteShowEpisodes(ctx, showKey); err != nil {
			return false, false, err
		}
		c.loadSeasonsLater(ctx, showID, seasons)
		return false, false, nil
	}
	// Apply the same active-season TTL as direct season reads. Using fresh
	// alone here kept watchlist Grandchildren reads stale for the general TTL.
	var show *core.Title
	var hydrated bool
	if st, err := c.loadByKey(ctx, showKey); err == nil {
		show, hydrated = &st.t, st.detail
	}
	missingSpecials := hydrated && errors.Is(c.refreshMissError(seasonRefreshKey(showID, 0)), core.ErrNotFound)

	type mirrored struct {
		episodes, pending        int
		lastAired, lastScheduled int64
	}
	have := map[int]mirrored{}
	rows, err := c.db.QueryContext(ctx, `SELECT season,COUNT(*),COUNT(CASE WHEN release_known=0 OR released_ts>? THEN 1 END),
		COALESCE(MAX(CASE WHEN release_known=1 AND released_ts<=? THEN released_ts END),0),
		COALESCE(MAX(CASE WHEN release_known=1 THEN released_ts END),0)
		FROM catalog_titles`+c.indexedBy("catalog_titles_show")+` WHERE type='episode' AND key<5000000000000000 AND show_key=? GROUP BY season`, c.now().Unix(), c.now().Unix(), int64(core.ShowKey(showID)))
	if err != nil {
		return false, false, err
	}
	for rows.Next() {
		var season int
		var m mirrored
		if err := rows.Scan(&season, &m.episodes, &m.pending, &m.lastAired, &m.lastScheduled); err != nil {
			rows.Close()
			return false, false, err
		}
		have[season] = m
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, false, err
	}
	type record struct {
		detailed, fresh bool
		detailAt        time.Time
		episodes        int // the latest season summary's or fetch's count
		released        int64
	}
	records := map[int]record{}
	rows, err = c.db.QueryContext(ctx, `SELECT season,detail,detail_at,child_count,released_ts FROM catalog_titles`+c.indexedBy("catalog_titles_show")+` WHERE type='season' AND show_key=?`, int64(core.ShowKey(showID)))
	if err != nil {
		return false, false, err
	}
	for rows.Next() {
		var season, detail, child int
		var detailAt, released int64
		if err := rows.Scan(&season, &detail, &detailAt, &child, &released); err != nil {
			rows.Close()
			return false, false, err
		}
		st := storedTitle{detail: detail != 0}
		st.t.Season = season
		if detailAt != 0 {
			st.detailAt = time.Unix(detailAt, 0).UTC()
		}
		records[season] = record{detailed: st.detail && detailAt != 0, fresh: c.seasonFresh(&st, show), detailAt: st.detailAt, episodes: child, released: released}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, false, err
	}
	cacheable := true
	now := c.now().Unix()
	for season, r := range records {
		if season == 0 && hydrated && (r.released == 0 || missingSpecials) {
			continue
		}
		if r.released <= now && (!r.detailed || have[season].episodes < r.episodes) {
			cacheable = false
			break
		}
	}
	latest := 0
	for _, s := range seasons {
		latest = max(latest, s.Season)
	}
	discovery := ctx.Value(deferAiredCountsKey{}) == true
	cold := core.ColdDetail(ctx, showKey) && !discovery
	var load, refresh []int
	for _, s := range seasons {
		m, ok := have[s.Season]
		r := records[s.Season]
		switch {
		case s.Season == 0 && missingSpecials:
			continue
		case discovery && r.released > now:
			continue
		case opened && r.detailed && activeSeason(show, s.Season) && c.activeSeasonDue(r.detailAt, m.lastAired, m.lastScheduled):
		case complete && r.detailed && m.episodes >= r.episodes:
			continue
		case m.episodes < r.episodes:
		case r.detailed && discovery:
			continue
		case !ok || !r.detailed:
		case r.fresh:
			continue
		case s.Season != latest && m.pending == 0 && r.episodes <= m.episodes:
			continue
		}
		if m.episodes > 0 && !r.detailed {
			// A stored fallback can render this season while its full mirror is pending.
			cacheable = false
		}
		if (cold || complete) && r.detailed && m.episodes >= r.episodes {
			refresh = append(refresh, s.Season)
			continue
		}
		load = append(load, s.Season)
	}
	if len(load) == 0 && len(refresh) == 0 {
		return cacheable, false, nil
	}
	if show == nil || (!cold && !complete) {
		var err error
		show, err = c.ensureShow(ctx, showID)
		if err != nil {
			return false, false, err
		}
	}
	for _, season := range refresh {
		if ctx.Err() == nil && c.TMDBConfigured() && !c.refreshMissed(seasonRefreshKey(showID, season)) {
			_ = c.refreshSeason(ctx, showID, show, season, false, seasonRefreshOptions{observedDetailAt: records[season].detailAt})
		}
	}
	if len(load) == 0 {
		return cacheable, false, ctx.Err()
	}
	run := func(worker context.Context) error {
		errs := make([]error, len(load))
		sem := make(chan struct{}, seasonLoads)
		var wg sync.WaitGroup
	dispatch:
		for i, season := range load {
			select {
			case sem <- struct{}{}:
			case <-worker.Done():
				break dispatch
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-sem }()
				if worker.Err() != nil {
					return
				}
				if !cold && !complete {
					_, errs[i] = c.readSeason(worker, showID, season)
					return
				}
				if !c.TMDBConfigured() {
					return
				}
				if miss := c.refreshMissError(seasonRefreshKey(showID, season)); miss != nil {
					errs[i] = coldPublicationError(miss)
					return
				}
				err := c.refreshSeason(worker, showID, show, season, true, seasonRefreshOptions{
					missingOnly: true, coldFill: true,
				})
				if err != nil {
					errs[i] = coldPublicationError(err)
				}
			}()
		}
		wg.Wait()
		if err := worker.Err(); err != nil {
			return err
		}
		// A completed failure takes precedence over another season's pending fill.
		// An unavailable season takes precedence over a missing season.
		var notFound error
		for i, err := range errs {
			switch {
			case err == nil || errors.Is(err, core.ErrDetailPending):
			case hydrated && load[i] == 0 && errors.Is(err, core.ErrNotFound):
				// The season refresh already recorded this optional miss.
				errs[i] = nil
			case errors.Is(err, core.ErrNotFound):
				if notFound == nil {
					notFound = err
				}
			default:
				return err
			}
		}
		if notFound != nil {
			return notFound
		}
		return errors.Join(errs...)
	}
	if (cold || complete) && !discovery {
		joinedDiscovery, err := c.waitColdSeasonLoad(ctx, showID, joinDiscovery, run)
		return cacheable, joinedDiscovery, err
	}
	return cacheable, false, run(ctx)
}

// NextStoredEpisode is the next regular episode already in the catalogue.
// It does not refresh the show or season from a provider. Home, library
// rows, and model builds use it so one stale show cannot stall the request.
// A special still jumps to the first regular episode, matching NextEpisode.
func (c *Catalog) NextStoredEpisode(ctx context.Context, episode core.RatingKey) (*core.Title, error) {
	next, err := c.NextStoredEpisodes(ctx, []core.RatingKey{episode})
	if err != nil {
		return nil, err
	}
	if t := next[episode]; t != nil {
		return t, nil
	}
	return nil, core.ErrNotFound
}

// NextStoredEpisodes is NextStoredEpisode for several episodes; episodes with
// no stored next episode are absent from the result. Successors are sought
// and hydrated in batches across the requested shows.
func (c *Catalog) NextStoredEpisodes(ctx context.Context, episodes []core.RatingKey) (map[core.RatingKey]*core.Title, error) {
	return c.nextStoredEpisodes(ctx, episodes, nil, nil)
}

// NextUnwatchedStoredEpisodes skips completed successors with indexed state
// probes, before selecting each show's bounded window. Home must not walk a
// long watched season one episode (and one status query) at a time.
func (c *Catalog) NextUnwatchedStoredEpisodes(ctx context.Context, uid int64, episodes []core.RatingKey) (map[core.RatingKey]*core.Title, error) {
	return c.nextStoredEpisodes(ctx, episodes, &uid, nil)
}

// HomeNextEpisodes seeks the next unfinished episode and preserves an active rewatch.
func (c *Catalog) HomeNextEpisodes(ctx context.Context, userID int64, anchors []core.RatingKey) (map[core.RatingKey]*core.Title, error) {
	return c.nextStoredEpisodes(ctx, anchors, &userID, nil, true)
}

func (c *Catalog) nextStoredEpisodes(ctx context.Context, episodes []core.RatingKey, uid *int64, load func(context.Context, []core.RatingKey) ([]core.Title, error), allowResume ...bool) (map[core.RatingKey]*core.Title, error) {
	out := map[core.RatingKey]*core.Title{}
	if c == nil || c.db == nil {
		return out, nil
	}
	if load == nil {
		load = c.storedSuccessorDetails
	}
	var keys []core.RatingKey
	for _, key := range episodes {
		if key.Kind() == core.KindEpisode {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return out, nil
	}
	var anchors map[core.RatingKey]core.Title
	var choices map[core.RatingKey]showOrder
	canProject := c.canProjectAlternateOrders()
	if canProject || slices.ContainsFunc(keys, core.RatingKey.Allocated) {
		filter, bind := c.keyMembership("key", false, keys)
		rows, err := c.scanTitleKeys(ctx, `SELECT `+titleCols+` FROM catalog_titles WHERE `+filter, bind...)
		if err != nil {
			return nil, err
		}
		shows := make([]core.RatingKey, 0, len(rows))
		anchors = make(map[core.RatingKey]core.Title, len(rows))
		for _, t := range rows {
			shows = append(shows, t.ShowKey)
			anchors[t.Key] = t
		}
		if canProject {
			choices, err = c.readShowOrders(ctx, shows)
			if err != nil {
				return nil, err
			}
		}
	}
	var windows [][]any
	for _, key := range uniqueRatingKeys(keys) {
		anchor := anchors[key]
		choice, known := choices[anchor.ShowKey]
		provider, kind, airDate := "", "", ""
		show, season, episode := anchor.ShowKey, anchor.Season, anchor.Episode
		if known && providerLayout(&choice.title, choice.order) {
			provider, kind = string(choice.order.Source), string(choice.order.Kind)
			airDate = anchor.Released.UTC().Format(time.DateOnly)
		} else if show == 0 && !key.Allocated() {
			show, season, episode = core.ShowKey(key.TMDB()), key.Season(), key.Episode()
		}
		if show != 0 {
			windows = append(windows, []any{key, show, season, episode, provider, kind, airDate})
		}
	}
	if len(windows) == 0 {
		return out, nil
	}
	return c.selectStoredSuccessors(ctx, windows, uid, len(allowResume) > 0 && allowResume[0], load)
}

// ContinueEpisodes returns the next episode in the stored effective order.
func (c *Catalog) ContinueEpisodes(ctx context.Context, episodes []core.RatingKey) (map[core.RatingKey]*core.Title, error) {
	return c.NextStoredEpisodes(ctx, episodes)
}

// scanTitleKeys reads title rows without hydrating them.
func (c *Catalog) scanTitleKeys(ctx context.Context, q string, args ...any) ([]core.Title, error) {
	rows, err := c.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Title
	for rows.Next() {
		st, err := scanTitle(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, st.t)
	}
	return out, rows.Err()
}

// NextEpisode returns the next regular episode (specials, season 0, are skipped
// as a target; calling it on a special jumps to S1E1-order sequence).
func (c *Catalog) NextEpisode(ctx context.Context, episode core.RatingKey) (*core.Title, error) {
	if episode.Kind() != core.KindEpisode {
		return nil, core.ErrNotFound
	}
	anchor, parent, order, err := c.orderForParent(ctx, episode)
	if err != nil {
		return nil, err
	}
	if anchor != nil && parent != nil && providerLayout(parent, order) {
		if err := c.projectSingle(ctx, anchor); err != nil {
			return nil, err
		}
		seasons, err := c.ensureOrderManifest(ctx, parent, order)
		if err != nil {
			return nil, err
		}
		if current, ok := orderedSeason(seasons, anchor.Season); ok {
			if err := c.ensureOrderSeason(ctx, parent, order, current); err != nil {
				return nil, err
			}
		}
		if next, err := c.NextStoredEpisode(ctx, episode); err == nil || !errors.Is(err, core.ErrNotFound) {
			return next, err
		}
		for _, season := range seasons {
			if season.Season <= anchor.Season || season.Season <= 0 {
				continue
			}
			date := metadataDate(season.AirDate)
			if !date.IsZero() && date.After(c.now()) {
				break
			}
			if err := c.ensureOrderSeason(ctx, parent, order, season); err != nil {
				return nil, err
			}
			break
		}
		return c.NextStoredEpisode(ctx, episode)
	}
	if episode.Allocated() {
		return c.NextStoredEpisode(ctx, episode)
	}

	showID, curSeason, curEp := episode.TMDB(), episode.Season(), episode.Episode()
	show, err := c.ensureShow(ctx, showID)
	if err != nil {
		return nil, err
	}
	// Same season, higher episode number (only for regular seasons).
	if curSeason > 0 {
		if _, err := c.fetchSeason(ctx, showID, curSeason); err == nil {
			eps, err := c.episodesOfSeason(ctx, showID, curSeason)
			if err != nil {
				return nil, err
			}
			for _, e := range eps {
				if e.Episode > curEp {
					ep := e
					return &ep, nil
				}
			}
			// Caught up to the end of the mirrored episodes on a Returning
			// Series: if the season has not been re-checked in the last 15
			// minutes, poll TMDB in case tonight's episode was just added.
			if show != nil && strings.EqualFold(show.Status, "Returning Series") {
				sKey := core.SeasonKey(showID, curSeason)
				if st, lerr := c.loadByKey(ctx, sKey); lerr == nil && c.now().Sub(st.detailAt) >= min(c.staleAfter, caughtUpRefreshTTL) {
					if _, ferr := c.fetchSeasonOpts(ctx, showID, curSeason, true, false, false); ferr == nil {
						if eps2, eerr := c.episodesOfSeason(ctx, showID, curSeason); eerr == nil {
							for _, e := range eps2 {
								if e.Episode > curEp {
									ep := e
									return &ep, nil
								}
							}
						}
					}
				}
			}
		}
	}
	seasons, err := c.seasonsOfShow(ctx, showID)
	if err != nil {
		return nil, err
	}
	for _, s := range seasons {
		if s.Season <= curSeason || s.Season == 0 {
			continue
		}
		if _, err := c.fetchSeason(ctx, showID, s.Season); err != nil {
			if errors.Is(err, core.ErrNotFound) {
				continue
			}
			return nil, err
		}
		eps, err := c.episodesOfSeason(ctx, showID, s.Season)
		if err != nil {
			return nil, err
		}
		for _, e := range eps {
			if e.Episode > 0 {
				ep := e
				return &ep, nil
			}
		}
	}
	return nil, core.ErrNotFound
}

// RefreshTitle updates canonical details from TMDB without a stale fallback.
func (c *Catalog) RefreshTitle(ctx context.Context, key core.RatingKey, persist bool) (*core.Title, error) {
	return c.refreshTitle(ctx, key, persist, false)
}

// RefreshTitleTree refreshes a single canonical title and its episode metadata.
func (c *Catalog) RefreshTitleTree(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	return c.refreshTitle(ctx, key, true, true)
}

func (c *Catalog) refreshTitle(ctx context.Context, key core.RatingKey, persist, tree bool) (*core.Title, error) {
	id := key.TMDB()
	if tree {
		t, err := c.storedTitle(ctx, key)
		if err != nil {
			return nil, err
		}
		if t.ManualType != "" {
			return t, nil
		}
		source, err := c.titleDetailsSource(ctx, t)
		if err != nil {
			return nil, err
		}
		alternate := false
		if t.Type == core.TypeShow {
			order, err := c.effectiveEpisodeOrder(ctx, t)
			if err != nil {
				return nil, err
			}
			alternate = providerLayout(t, order.Order)
		}
		if t.Key.Allocated() || alternate || source != "" && source != core.MetadataTMDB {
			return c.refreshSourceTree(ctx, t, source)
		}
		key = t.Key
		if t.IDs.TMDB > 0 {
			id = t.IDs.TMDB
		}
	}

	client := c.tmdb()
	if client == nil || !c.TMDBConfigured() {
		return nil, core.ErrUnsupported
	}
	var t core.Title
	switch key.Kind() {
	case core.KindMovie:
		var d *tmdb.MovieDetails
		var err error
		if fresh, ok := client.(interface {
			MovieDetailsFresh(context.Context, int64) (*tmdb.MovieDetails, error)
		}); ok {
			d, err = fresh.MovieDetailsFresh(ctx, id)
		} else {
			return nil, fmt.Errorf("catalog: fresh movie details unavailable")
		}
		if err != nil {
			return nil, err
		}
		if d == nil || d.ID != id {
			return nil, fmt.Errorf("catalog: invalid movie details for %s", key)
		}
		t = c.movieDetailsToTitle(ctx, d)
		if persist {
			if err := c.upsert(ctx, t, upsertOpts{browsable: c.meetsThreshold(t), detail: true, releaseDates: d.ReleaseDates, replaceMetadata: tree}); err != nil {
				return nil, err
			}
		}
	case core.KindShow:
		var d *tmdb.TVDetails
		var err error
		if fresh, ok := client.(interface {
			TVDetailsFresh(context.Context, int64) (*tmdb.TVDetails, error)
		}); ok {
			d, err = fresh.TVDetailsFresh(ctx, id)
		} else {
			return nil, fmt.Errorf("catalog: fresh show details unavailable")
		}
		if err != nil {
			return nil, err
		}
		if d == nil || d.ID != id {
			return nil, fmt.Errorf("catalog: invalid show details for %s", key)
		}
		t = c.tvDetailsToTitle(ctx, d)
		if persist {
			if tree {
				if err := c.refreshShowTree(ctx, client, t, d); err != nil {
					return nil, err
				}
			} else if err := c.storeShowDetails(ctx, t, d); err != nil {
				return nil, err
			}
		}
	default:
		return nil, core.ErrNotFound
	}
	if tree {
		if key.Kind() == core.KindMovie {
			c.clearRefreshMiss(movieRefreshKey(id))
		} else {
			c.clearRefreshMiss(showRefreshKey(id))
		}
	}
	if !persist {
		return &t, nil
	}
	st, err := c.loadByKey(ctx, key)
	if err != nil {
		return nil, err
	}
	return &st.t, nil
}

var _ core.AuthoritativeTitleRefresher = (*Catalog)(nil)

// List titles serve loaded summaries immediately while details hydrate behind
// the request. Other direct lookups retain their existing bounded fetch budget.
func (c *Catalog) listReadWait(details, fromList bool) time.Duration {
	if fromList {
		return 0
	}
	return c.readWait(details)
}
