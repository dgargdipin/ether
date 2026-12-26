package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// The owner console's title drawer reads a show's whole episode schedule
// (aired and announced) and a movie's release timeline. These readers are
// deliberately separate from Children/Get: discovery, autoplay and playback
// must never acquire future episodes through them.

// DatedEpisode is one episode in a show's schedule. Released is zero when
// TMDB has not announced an air date.
type DatedEpisode struct {
	Key           core.RatingKey
	Season        int
	Episode       int
	Title         string
	Summary       string
	Released      time.Time
	Runtime       time.Duration
	ManualArtwork int
	Manual        bool
	Still         string
	Rating        float64
	LastEpisode   int
}

// SeasonSummary is one season of a show, announced or aired.
type SeasonSummary struct {
	Key           core.RatingKey
	ManualArtwork int
	Season        int
	Title         string
	Summary       string
	Released      time.Time
	Poster        string
	// Episodes is the mirrored episode count (TMDB lists announced
	// episodes too); Aired counts those already released.
	Episodes    int
	Aired       int
	LastEpisode int
	// Unmirrored: Episodes is TMDB's count; Aired is unknown.
	Unmirrored bool
}

// ShowSchedule is a show's seasons plus its episodes around today.
type ShowSchedule struct {
	Seasons []SeasonSummary
	// Window is every mirrored episode released from `since` onward, plus
	// announced episodes without a date, in air order.
	Window []DatedEpisode
	// Last is the most recently aired episode; Next the first announced
	// one after now (dated, or the first undated one of a later episode).
	Last, Next *DatedEpisode
}

const scheduleEpisodeCols = `key,season,episode,title,summary,air_ts,runtime_sec,still,rating,manual_artwork,manual_type`

func scanScheduleEpisodes(rows *sql.Rows, seasonDetail bool) ([]DatedEpisode, error) {
	defer rows.Close()
	var out []DatedEpisode
	for rows.Next() {
		var runtime int64
		var released sql.NullInt64
		var e DatedEpisode
		var title, summary, still sql.NullString
		var rating sql.NullFloat64
		var manual string
		dest := []any{&e.Key, &e.Season, &e.Episode, &title, &summary, &released, &runtime, &still, &rating, &e.ManualArtwork, &manual}
		if seasonDetail {
			dest = append(dest, &e.LastEpisode)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		e.Title, e.Summary, e.Still, e.Rating = title.String, summary.String, still.String, rating.Float64
		if released.Valid {
			e.Released = time.Unix(released.Int64, 0).UTC()
		}
		e.Manual = manual == "episode"
		e.Runtime = time.Duration(runtime) * time.Second
		out = append(out, e)
	}
	return out, rows.Err()
}

type drawerEpisodes struct {
	scope string
	args  []any
}

func (c *Catalog) canonicalDrawerEpisodes(show core.RatingKey) drawerEpisodes {
	timestamp, _ := c.episodeDateSQL("''", "''", "1=1")
	return drawerEpisodes{`WITH drawer_episodes AS (
		SELECT t.key,t.season,t.episode,t.title,t.summary,` + timestamp + ` AS air_ts,
			t.runtime_sec,t.still,t.rating,t.manual_artwork,t.manual_type
		FROM catalog_titles t` + episodeDateLockJoin + `
		LEFT JOIN catalog_episode_provider_air p ON p.key=t.key
		WHERE t.show_key=? AND t.type='episode' AND t.adult=0
	) `, []any{show}}
}

const drawerSeasonStats = `, season_stats AS (
	SELECT season, COUNT(*) AS episodes, MAX(episode) AS last_episode,
		COUNT(CASE WHEN air_ts<=? THEN 1 END) AS aired
	FROM drawer_episodes GROUP BY season
) `

func (c *Catalog) drawerScheduleRows(ctx context.Context, episodes drawerEpisodes, query string, seasonDetail bool, args ...any) ([]DatedEpisode, error) {
	bind := append(append([]any(nil), episodes.args...), args...)
	rows, err := c.db.QueryContext(ctx, episodes.scope+query, bind...)
	if err != nil {
		return nil, err
	}
	return scanScheduleEpisodes(rows, seasonDetail)
}

func (c *Catalog) readDrawerWindow(ctx context.Context, out *ShowSchedule, episodes drawerEpisodes, since time.Time, limit int) error {
	const selectEpisode = `SELECT ` + scheduleEpisodeCols + ` FROM drawer_episodes WHERE season>0 AND `
	// Keep genuine manual entries. Suppress gaps in provider seasons older
	// than the newest dated season across the whole show.
	const recentAnnouncement = `air_ts IS NULL AND season >=
		COALESCE((SELECT MAX(season) FROM drawer_episodes WHERE air_ts IS NOT NULL AND season>0),0)`

	var err error
	out.Window, err = c.drawerScheduleRows(ctx, episodes, selectEpisode+
		`(air_ts>=? OR (air_ts IS NULL AND manual_type='episode') OR (`+recentAnnouncement+`))
		ORDER BY CASE WHEN air_ts IS NULL THEN 1 ELSE 0 END,air_ts,season,episode LIMIT ?`, false, unixCeil(since), limit)
	if err != nil {
		return err
	}
	now := c.now().Unix()
	last, err := c.drawerScheduleRows(ctx, episodes, selectEpisode+
		`air_ts<=? ORDER BY air_ts DESC,season DESC,episode DESC LIMIT 1`, false, now)
	if err != nil {
		return err
	}
	lastSeason, lastEpisode := 0, 0
	if len(last) > 0 {
		out.Last = &last[0]
		lastSeason, lastEpisode = out.Last.Season, out.Last.Episode
	}
	next, err := c.drawerScheduleRows(ctx, episodes, selectEpisode+
		`air_ts>? ORDER BY air_ts,season,episode LIMIT 1`, false, now)
	if err != nil {
		return err
	}
	if len(next) == 0 {
		next, err = c.drawerScheduleRows(ctx, episodes, selectEpisode+recentAnnouncement+
			` AND manual_type<>'episode' AND (season,episode)>(?,?) ORDER BY season,episode LIMIT 1`,
			false, lastSeason, lastEpisode)
		if err != nil {
			return err
		}
	}
	if len(next) > 0 {
		out.Next = &next[0]
	}
	return nil
}

func unixCeil(t time.Time) int64 {
	sec := t.Unix()
	if t.Nanosecond() != 0 {
		sec++
	}
	return sec
}

func (c *Catalog) readDrawerSeason(ctx context.Context, episodes drawerEpisodes, season int) ([]DatedEpisode, error) {
	return c.drawerScheduleRows(ctx, episodes, `SELECT `+scheduleEpisodeCols+`,MAX(episode) OVER ()
		FROM drawer_episodes WHERE season=? ORDER BY episode LIMIT 1000`, true, season)
}

// TitleShowSchedule refreshes a show's newest seasons when stale (the same
// TTLs as the calendar's background pass) and reads its schedule from the
// mirror. since bounds the episode window; limit bounds its size.
func (c *Catalog) TitleShowSchedule(ctx context.Context, show core.RatingKey, since time.Time, limit int) (*ShowSchedule, error) {
	if show.Kind() != core.KindShow {
		return nil, fmt.Errorf("%w: key %s", core.ErrNotFound, show)
	}
	if limit <= 0 || limit > 500 {
		limit = 500
	}
	st, err := c.get(ctx, show)
	if err != nil {
		return nil, err
	}
	if st.Adult {
		return nil, core.ErrNotFound
	}
	effective, err := c.effectiveEpisodeOrder(ctx, st)
	if err != nil {
		return nil, err
	}
	if providerLayout(st, effective.Order) {
		return c.providerTitleSchedule(ctx, st, effective.Order, since, limit)
	}

	// RefreshSchedule skips settled shows; a drawer must still see the
	// newest season of one nobody follows, so mirror it once if missing.
	if _, err := c.RefreshSchedule(ctx, show); err != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	out := &ShowSchedule{}
	if out.Seasons, err = c.seasonSummaries(ctx, show); err != nil {
		return nil, err
	}
	if n := len(out.Seasons); c.TMDBConfigured() && st.IDs.TMDB > 0 && n > 0 && out.Seasons[n-1].Episodes == 0 && out.Seasons[n-1].Season > 0 && episodeKeyFits(out.Seasons[n-1].Season, 0) {
		if _, ferr := c.fetchSeason(ctx, st.IDs.TMDB, out.Seasons[n-1].Season); ferr == nil {
			if out.Seasons, err = c.seasonSummaries(ctx, show); err != nil {
				return nil, err
			}
		} else if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	if err := c.readDrawerWindow(ctx, out, c.canonicalDrawerEpisodes(show), since, limit); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Catalog) seasonSummaries(ctx context.Context, show core.RatingKey) ([]SeasonSummary, error) {
	episodes := c.canonicalDrawerEpisodes(show)
	rows, err := c.db.QueryContext(ctx, episodes.scope+drawerSeasonStats+`
		SELECT s.key,s.manual_artwork,s.season,s.title,s.summary,s.released_ts,s.release_known,s.poster,s.child_count,
			COALESCE(e.episodes,0),COALESCE(e.aired,0),COALESCE(e.last_episode,0)
		FROM catalog_titles s LEFT JOIN season_stats e ON e.season=s.season
		WHERE s.type='season' AND s.show_key=? AND s.adult=0 ORDER BY s.season`, episodes.args[0], c.now().Unix(), show)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SeasonSummary
	for rows.Next() {
		var s SeasonSummary
		var title, summary, poster sql.NullString
		var released int64
		var known, listed int
		if err := rows.Scan(&s.Key, &s.ManualArtwork, &s.Season, &title, &summary, &released, &known, &poster, &listed, &s.Episodes, &s.Aired, &s.LastEpisode); err != nil {
			return nil, err
		}
		// A season nobody opened yet is not mirrored episode by episode;
		// TMDB's episode count on the season row stands in, and a season
		// that premiered before the newest one has fully aired.
		if s.Episodes == 0 && listed > 0 {
			s.Episodes = listed
			s.Unmirrored = true
		}
		s.Title, s.Summary, s.Poster = title.String, summary.String, poster.String
		if known == 1 {
			s.Released = time.Unix(released, 0).UTC()
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Specials last, the way every media server lists them.
	sort.SliceStable(out, func(i, j int) bool {
		if (out[i].Season == 0) != (out[j].Season == 0) {
			return out[j].Season == 0
		}
		return out[i].Season < out[j].Season
	})
	return out, nil
}

// TitleSeasonSchedule mirrors one season when stale and returns every
// episode TMDB lists for it, aired or announced.
func (c *Catalog) TitleSeasonSchedule(ctx context.Context, show core.RatingKey, season int) ([]DatedEpisode, error) {
	if show.Kind() != core.KindShow || season < 0 {
		return nil, fmt.Errorf("%w: season %d of %s", core.ErrNotFound, season, show)
	}
	st, err := c.get(ctx, show)
	if err != nil {
		return nil, err
	}
	if st.Adult {
		return nil, core.ErrNotFound
	}
	effective, err := c.effectiveEpisodeOrder(ctx, st)
	if err != nil {
		return nil, err
	}
	if providerLayout(st, effective.Order) {
		return c.providerSeasonSchedule(ctx, st, effective.Order, season)
	}
	if !episodeKeyFits(season, 0) {
		return nil, core.ErrNotFound
	}

	if _, err := c.fetchSeason(ctx, st.IDs.TMDB, season); err != nil && !errors.Is(err, core.ErrNotFound) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Serve whatever is mirrored when TMDB is unreachable.
	}
	return c.readDrawerSeason(ctx, c.canonicalDrawerEpisodes(show), season)
}

// ReleaseDate is one dated release of a movie in one country.
type ReleaseDate struct {
	Country       string
	Kind          string // premiere, limited, theatrical, digital, physical, tv
	Date          time.Time
	Note          string
	Certification string
}

var releaseKinds = map[int]string{1: "premiere", 2: "limited", 3: "theatrical", 4: "digital", 5: "physical", 6: "tv"}

type releaseDatesTMDB interface {
	MovieReleaseDates(ctx context.Context, id int64) (*tmdb.ReleaseDates, error)
}

// MovieReleaseTimeline returns a movie's release dates from TMDB, sorted by
// date. It contacts TMDB (the owner opened one title's release tab); there
// is no mirror of every country's premieres and TV dates.
func (c *Catalog) MovieReleaseTimeline(ctx context.Context, key core.RatingKey) ([]ReleaseDate, error) {
	if key.Kind() != core.KindMovie {
		return nil, fmt.Errorf("%w: key %s", core.ErrNotFound, key)
	}
	api, ok := c.tmdb().(releaseDatesTMDB)
	if !ok || !c.TMDBConfigured() {
		return nil, nil
	}
	id := key.TMDB()
	if title, err := c.storedTitle(ctx, key); err == nil && title.IDs.TMDB > 0 {
		id = title.IDs.TMDB
	} else if err != nil && !errors.Is(err, core.ErrNotFound) {
		return nil, err
	}
	if id <= 0 {
		return nil, nil
	}
	got, err := api.MovieReleaseDates(ctx, id)
	if err != nil {
		return nil, err
	}
	var out []ReleaseDate
	for _, country := range got.Results {
		for _, r := range country.ReleaseDate {
			kind, ok := releaseKinds[r.Type]
			if !ok {
				continue
			}
			d := tmdb.ParseDate(strings.SplitN(r.ReleaseDate, "T", 2)[0])
			if d.IsZero() {
				continue
			}
			out = append(out, ReleaseDate{Country: strings.ToUpper(country.ISO3166), Kind: kind, Date: d, Note: strings.TrimSpace(r.Note), Certification: strings.TrimSpace(r.Certification)})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].Date.Equal(out[j].Date) {
			return out[i].Date.Before(out[j].Date)
		}
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Country < out[j].Country
	})
	return out, nil
}
