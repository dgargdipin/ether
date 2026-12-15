package catalog

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// ScheduleEntry is one dated title in the owner's release calendar, read
// from the local mirror only. Playable reports whether the catalogue would
// offer it right now (released, not adult, past the home-release gate).
type ScheduleEntry struct {
	Title core.Title
	// SeasonEpisodes is the highest mirrored episode number of an
	// episode's season (TMDB lists a season's future episodes too), so
	// callers can mark a season finale.
	SeasonEpisodes int
	// PreciseAirTime distinguishes an instant from a floating calendar day.
	PreciseAirTime bool
	// ShowPoster is an episode's or season's series poster path.
	ShowPoster  string
	Playable    bool
	ReleaseKind string
}

// scheduleBatch bounds SQLite parameters per statement.
const scheduleBatch = 300

// ScheduledShows returns the dated episodes of shows released in
// [from, until), including future ones, and each episode's season size.
// Episodes inherit their show's content rating so callers can apply viewer
// policy. It never contacts TMDB: only mirrored seasons are listed (see
// RefreshSchedule).
func (c *Catalog) ScheduledShows(ctx context.Context, shows []core.RatingKey, from, until time.Time, limit int) ([]ScheduleEntry, error) {
	if len(shows) == 0 || !until.After(from) {
		return nil, nil
	}
	if limit <= 0 {
		limit = 5000
	}
	shows = uniqueRatingKeys(shows)
	var items []scheduledTitle
	for batch := range store.Chunks(shows, scheduleBatch) {
		scope, args, err := c.calendarEpisodeScope(ctx, batch)
		if err != nil {
			return nil, err
		}
		got, err := c.effectiveScheduleRows(ctx, scope+scheduledEpisodesSQL+
			` AND e.air_ts>=? AND e.air_ts<? ORDER BY e.air_ts,e.key LIMIT ?`,
			append(args, from.Unix(), until.Unix(), limit)...)
		if err != nil {
			return nil, err
		}
		items = append(items, got...)
		// Every batch is sorted by the same effective date and key. Keep
		// only the leading rows so memory is bounded by the global limit.
		slices.SortFunc(items, compareScheduledTitles)
		items = items[:min(len(items), limit)]
	}
	entries, err := c.scheduleEffectiveEntries(ctx, items)
	if err != nil {
		return nil, err
	}
	sizes, err := c.seasonSizes(ctx, entries)
	if err != nil {
		return nil, err
	}
	for i := range entries {
		entries[i].SeasonEpisodes = sizes[entries[i].Title.ParentKey]
	}
	return entries, nil
}

// seasonSizes seeks the last mirrored episode of the seasons represented in
// the calendar. The finale badge needs the full season's highest episode
// number, including undated and future episodes outside the requested window.
func (c *Catalog) seasonSizes(ctx context.Context, entries []ScheduleEntry) (map[core.RatingKey]int, error) {
	var episodes []core.Title
	var shows []core.RatingKey
	seen := map[core.RatingKey]bool{}
	for _, entry := range entries {
		t := entry.Title
		if t.Type == core.TypeEpisode && t.ShowKey != 0 && t.ParentKey.Kind() == core.KindSeason && !seen[t.ParentKey] {
			seen[t.ParentKey] = true
			episodes = append(episodes, t)
			shows = append(shows, t.ShowKey)
		}
	}
	chosen, err := c.readShowOrders(ctx, shows)
	if err != nil {
		return nil, err
	}
	out := make(map[core.RatingKey]int, len(episodes))
	// Six parameters per season, under SQLite's parameter limit.
	for batch := range store.Chunks(episodes, 100) {
		values := make([]string, len(batch))
		args := make([]any, 0, 6*len(batch))
		for i, t := range batch {
			choice := chosen[t.ShowKey]
			layout := flagInt(choice.order.Source != "" && providerLayout(&choice.title, choice.order))
			values[i] = "(CAST(? AS BIGINT),CAST(? AS BIGINT),CAST(? AS BIGINT),CAST(? AS TEXT),CAST(? AS TEXT),CAST(? AS BIGINT))"
			args = append(args, t.ShowKey, t.ParentKey, t.ParentKey.Season(), choice.order.Source, choice.order.Kind, layout)
		}
		rows, err := c.db.QueryContext(ctx, c.seasonSizesQuery(strings.Join(values, ",")), args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var key core.RatingKey
			var size int
			if err := rows.Scan(&key, &size); err != nil {
				rows.Close()
				return nil, err
			}
			out[key] = size
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (c *Catalog) seasonSizesQuery(values string) string {
	return `WITH target_seasons(show_key,season_key,season,provider,order_kind,uses_layout) AS (VALUES ` + values + `)
	SELECT x.season_key, COALESCE(CASE WHEN x.uses_layout=0 THEN (
		SELECT e.episode FROM catalog_titles e` + c.indexedBy("catalog_titles_show") + `
		WHERE e.show_key=x.show_key AND e.season=x.season AND e.season>0
		  AND e.type='episode' AND e.key<5000000000000000
		  AND 3000000000000000+e.show_tmdb*10000+e.season=x.season_key
		ORDER BY e.episode DESC LIMIT 1
	) ELSE (
		SELECT MAX((
			SELECT e.episode FROM catalog_order_episodes e
			WHERE e.show_key=s.show_key AND e.provider=s.provider AND e.order_kind=s.order_kind AND e.season=s.season
			  AND EXISTS (SELECT 1 FROM catalog_titles t WHERE t.key=e.episode_key LIMIT 1 OFFSET 0)
			ORDER BY e.episode DESC LIMIT 1
		))
		FROM catalog_order_seasons s
		WHERE s.season_key=x.season_key AND s.show_key=x.show_key
		  AND s.provider=x.provider AND s.order_kind=x.order_kind AND s.season>0
	) END, 0) FROM target_seasons x`
}

// ScheduledPremieres returns announced seasons whose effective first
// episode has no known air date.
func (c *Catalog) ScheduledPremieres(ctx context.Context, shows []core.RatingKey, from, until time.Time) ([]ScheduleEntry, error) {
	if len(shows) == 0 || !until.After(from) {
		return nil, nil
	}
	var items []scheduledTitle
	for batch := range store.Chunks(uniqueRatingKeys(shows), scheduleBatch) {
		scope, args, err := c.calendarEpisodeScope(ctx, batch)
		if err != nil {
			return nil, err
		}
		got, err := c.effectiveScheduleRows(ctx, scope+c.scheduledPremieresSQL("")+
			` AND air.air_ts>=? AND air.air_ts<?`, append(args, from.Unix(), until.Unix())...)
		if err != nil {
			return nil, err
		}
		items = append(items, got...)
	}
	return c.scheduleEffectiveEntries(ctx, items)
}

// ScheduledMovies returns the given movies released in [from, until).
func (c *Catalog) ScheduledMovies(ctx context.Context, keys []core.RatingKey, from, until time.Time) ([]ScheduleEntry, error) {
	if len(keys) == 0 || !until.After(from) {
		return nil, nil
	}
	var items []core.Title
	for start := 0; start < len(keys); start += scheduleBatch {
		batch := keys[start:min(start+scheduleBatch, len(keys))]
		args := make([]any, 0, len(batch)+2)
		for _, k := range batch {
			args = append(args, int64(k))
		}
		args = append(args, from.Unix(), until.Unix())
		got, err := c.scheduleRows(ctx, `SELECT `+titleCols+` FROM catalog_titles WHERE type='movie' AND adult=0 AND key IN (`+placeholders(len(batch))+`) AND released_ts>=? AND released_ts<?`, args...)
		if err != nil {
			return nil, err
		}
		items = append(items, got...)
	}
	return c.scheduleEntries(ctx, items)
}

// PopularScheduledMovies returns the most popular mirrored movies released
// in [from, until), most popular first.
func (c *Catalog) PopularScheduledMovies(ctx context.Context, from, until time.Time, limit int) ([]ScheduleEntry, error) {
	if !until.After(from) || limit <= 0 {
		return nil, nil
	}
	items, err := c.scheduleRows(ctx, `SELECT `+titleCols+` FROM catalog_titles WHERE type='movie' AND adult=0 AND release_known=1 AND released_ts>=? AND released_ts<? AND popularity>0 ORDER BY popularity DESC, key LIMIT ?`, from.Unix(), until.Unix(), limit)
	if err != nil {
		return nil, err
	}
	return c.scheduleEntries(ctx, items)
}

func (c *Catalog) scheduleRows(ctx context.Context, q string, args ...any) ([]core.Title, error) {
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

type scheduleShowMeta struct {
	title, contentRating, enforcementRating string
	certifications                          map[string]string
	adult                                   bool
	poster, backdrop                        string
}

func (c *Catalog) scheduleShowParents(ctx context.Context, items []core.Title) (map[core.RatingKey]*scheduleShowMeta, error) {
	seen := map[core.RatingKey]bool{}
	var keys []any
	for i := range items {
		if k := items[i].ShowKey; k != 0 && !seen[k] {
			seen[k] = true
			keys = append(keys, int64(k))
		}
	}
	if len(keys) == 0 {
		return nil, nil
	}
	shows := make(map[core.RatingKey]*scheduleShowMeta, len(keys))
	for start := 0; start < len(keys); start += scheduleBatch {
		batch := keys[start:min(start+scheduleBatch, len(keys))]
		rows, err := c.db.QueryContext(ctx, `SELECT key, title, content_rating, enforcement_rating, certifications, adult, poster, backdrop FROM catalog_titles WHERE key IN (`+placeholders(len(batch))+`)`, batch...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var key int64
			var adult int
			var certsRaw string
			var meta scheduleShowMeta
			if err := rows.Scan(&key, &meta.title, &meta.contentRating, &meta.enforcementRating, &certsRaw, &adult, &meta.poster, &meta.backdrop); err != nil {
				rows.Close()
				return nil, err
			}
			meta.adult = adult != 0
			meta.certifications = decodeCertifications(certsRaw)
			shows[core.RatingKey(key)] = &meta
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return shows, nil
}

// GenresOf reads only the stored genre tags of non-adult mirrored titles.
// Calendar taste scoring uses it to avoid full title hydration (credits,
// trailers, aired counts) for hundreds of followed shows and movies.
func (c *Catalog) GenresOf(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey][]string, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	out := make(map[core.RatingKey][]string, len(keys))
	for start := 0; start < len(keys); start += scheduleBatch {
		batch := keys[start:min(start+scheduleBatch, len(keys))]
		args := make([]any, len(batch))
		for i, k := range batch {
			args[i] = int64(k)
		}
		rows, err := c.db.QueryContext(ctx, `SELECT g.key, g.genre FROM catalog_genres g JOIN catalog_titles t ON t.key = g.key WHERE t.adult=0 AND g.key IN (`+placeholders(len(batch))+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var key int64
			var genre string
			if err := rows.Scan(&key, &genre); err != nil {
				rows.Close()
				return nil, err
			}
			rk := core.RatingKey(key)
			out[rk] = append(out[rk], genre)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (c *Catalog) scheduleEntries(ctx context.Context, items []core.Title) ([]ScheduleEntry, error) {
	return c.hydrateScheduleEntries(ctx, items, nil)
}

func (c *Catalog) hydrateScheduleEntries(ctx context.Context, items []core.Title, schedule []scheduledTitle) ([]ScheduleEntry, error) {
	if len(items) == 0 {
		return nil, nil
	}
	if err := c.hydrateVisibilityFacts(ctx, items); err != nil {
		return nil, err
	}
	if err := c.ProjectEpisodeTitles(ctx, items); err != nil {
		return nil, err
	}

	shows, err := c.scheduleShowParents(ctx, items)
	if err != nil {
		return nil, err
	}
	out := make([]ScheduleEntry, 0, len(items))
	for i := range items {
		t := items[i]
		if schedule != nil && t.Type != core.TypeMovie {
			applyScheduleCoordinate(&t, schedule[i])
		}
		if show := shows[t.ShowKey]; show != nil {
			if t.ContentRating == "" {
				t.ContentRating = show.contentRating
			}
			if t.EnforcementRating == "" {
				t.EnforcementRating = show.enforcementRating
			}
			if len(t.ContentRatings) == 0 && len(show.certifications) > 0 {
				t.ContentRatings = show.certifications
			}
			if show.adult {
				t.Adult = true
			}
			if t.ShowTitle == "" {
				t.ShowTitle = show.title
			}
			if t.BackdropPath == "" {
				t.BackdropPath = show.backdrop
			}
		}
		if t.Adult {
			continue
		}
		e := ScheduleEntry{Title: t, Playable: c.visibleTitle(&t)}
		if schedule != nil {
			e.PreciseAirTime = schedule[i].precise != 0
		}
		if t.Type == core.TypeEpisode && !t.EpisodeAirDate.IsZero() {
			e.Title.Released = t.EpisodeAirDate
		}

		if show := shows[t.ShowKey]; show != nil {
			e.ShowPoster = show.poster
		}
		out = append(out, e)
	}
	return out, nil
}

// scheduleQuietAfter is how long after its last episode an ended or
// cancelled show stops being refreshed for the calendar.
const scheduleQuietAfter = 60 * 24 * time.Hour

type scheduleRefreshKey struct{}

func scheduleRefresh(ctx context.Context) bool {
	strict, _ := ctx.Value(scheduleRefreshKey{}).(bool)
	return strict
}

// RefreshSchedule mirrors a followed show's current and announced seasons,
// so the calendar can list their episodes without contacting TMDB on its
// request path. Fresh shows and seasons cost no request (Get's TTLs apply:
// an hour for a returning series' newest season); a settled show is left
// alone.
func (c *Catalog) RefreshSchedule(ctx context.Context, show core.RatingKey) error {
	if show.Kind() != core.KindShow {
		return nil
	}
	ctx = context.WithValue(ctx, scheduleRefreshKey{}, true)
	parent, err := c.storedTitle(ctx, show)
	if err == nil {
		effective, err := c.effectiveEpisodeOrder(ctx, parent)
		if err != nil {
			return err
		}
		if !parent.Adult && providerLayout(parent, effective.Order) {
			return c.refreshProviderSchedule(ctx, parent, effective.Order)
		}
	}
	if !c.MetadataSources().Get(core.MetadataTMDB).Configured() {
		return nil
	}

	t, err := c.getShow(ctx, show.TMDB())
	if err != nil {
		return err
	}
	if t.Adult {
		return nil
	}
	ended := strings.EqualFold(t.Status, "Ended") || strings.EqualFold(t.Status, "Canceled")
	if ended && !t.LastAirDate.IsZero() && c.now().Sub(t.LastAirDate) > scheduleQuietAfter {
		return nil
	}
	rows, err := c.db.QueryContext(ctx, `SELECT season, released_ts FROM catalog_titles WHERE type='season' AND show_key=? AND season>0 ORDER BY season DESC LIMIT 2`, int64(show))
	if err != nil {
		return err
	}
	type season struct {
		n        int
		released int64
	}
	var seasons []season
	for rows.Next() {
		var s season
		if err := rows.Scan(&s.n, &s.released); err != nil {
			rows.Close()
			return err
		}
		seasons = append(seasons, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(seasons) == 0 {
		return nil
	}
	// The newest season always; the one before it too while the newest has
	// not premiered, because that is the season still airing.
	want := []int{seasons[0].n}
	if len(seasons) > 1 && (seasons[0].released == 0 || seasons[0].released > c.now().Unix()) {
		want = append(want, seasons[1].n)
	}
	var refreshErr error
	for _, n := range want {
		if !episodeKeyFits(n, 0) {
			continue
		}
		if _, err := c.fetchSeason(ctx, show.TMDB(), n); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			refreshErr = errors.Join(refreshErr, err)
		}
	}
	return refreshErr
}
