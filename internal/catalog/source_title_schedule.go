package catalog

import (
	"context"
	"sort"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func (c *Catalog) providerDrawerEpisodes(show core.RatingKey, order core.EpisodeOrder) drawerEpisodes {
	timestamp, _ := c.episodeDateSQL("e.provider", "e.air_date", "")
	return drawerEpisodes{`WITH drawer_episodes AS (
		SELECT e.episode_key AS key,e.season,e.episode,
			CASE WHEN n.key IS NOT NULL THEN t.title ELSE e.title END AS title,
			CASE WHEN s.key IS NOT NULL THEN t.summary ELSE e.summary END AS summary,
			` + timestamp + ` AS air_ts,
			CASE WHEN r.key IS NOT NULL THEN t.runtime_sec ELSE e.runtime_min*60 END AS runtime_sec,
			e.still,t.rating,t.manual_artwork,t.manual_type
		FROM catalog_order_episodes e JOIN catalog_titles t ON t.key=e.episode_key
		LEFT JOIN catalog_title_overrides n ON n.key=t.key AND n.field='title'
		LEFT JOIN catalog_title_overrides s ON s.key=t.key AND s.field='summary'
		LEFT JOIN catalog_title_overrides r ON r.key=t.key AND r.field='runtimeMinutes'` + episodeDateLockJoin + `
		WHERE e.show_key=? AND e.provider=? AND e.order_kind=? AND t.adult=0
	) `, []any{show, order.Source, order.Kind}}
}

func (c *Catalog) providerTitleSchedule(ctx context.Context, show *core.Title, order core.EpisodeOrder, since time.Time, limit int) (*ShowSchedule, error) {
	if err := c.refreshProviderSchedule(ctx, show, order); err != nil {
		return nil, err
	}
	episodes := c.providerDrawerEpisodes(show.Key, order)
	out := &ShowSchedule{}
	seasons, _, err := c.orderManifest(ctx, show.Key, order)
	if err != nil {
		return nil, err
	}
	rows, err := c.db.QueryContext(ctx, episodes.scope+drawerSeasonStats+
		`SELECT season,episodes,aired,last_episode FROM season_stats`, append(episodes.args, c.now().Unix())...)
	if err != nil {
		return nil, err
	}
	stats := map[int]SeasonSummary{}
	for rows.Next() {
		var s SeasonSummary
		if err := rows.Scan(&s.Season, &s.Episodes, &s.Aired, &s.LastEpisode); err != nil {
			rows.Close()
			return nil, err
		}
		stats[s.Season] = s
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	for _, season := range seasons {
		counts := stats[season.Season]
		if season.fetched <= 0 && counts.Episodes == 0 {
			counts.Episodes = max(season.EpisodeCount, 0)
		}
		out.Seasons = append(out.Seasons, SeasonSummary{Key: season.key, ManualArtwork: season.artwork, Season: season.Season, Title: season.Title, Summary: season.Summary,
			Released: metadataDate(season.AirDate), Poster: season.PosterPath, Episodes: counts.Episodes,
			Aired: counts.Aired, LastEpisode: counts.LastEpisode, Unmirrored: season.fetched <= 0})
	}
	sort.SliceStable(out.Seasons, func(i, j int) bool {
		a, b := out.Seasons[i].Season, out.Seasons[j].Season
		return b == 0 || a != 0 && a < b
	})
	if err := c.readDrawerWindow(ctx, out, episodes, since, limit); err != nil {
		return nil, err
	}
	return out, nil
}

func orderDateBound(t time.Time) string {
	t = t.UTC()
	if t != t.Truncate(24*time.Hour) {
		t = t.AddDate(0, 0, 1)
	}
	return t.Format(time.DateOnly)
}

func (c *Catalog) providerSeasonSchedule(ctx context.Context, show *core.Title, order core.EpisodeOrder, season int) ([]DatedEpisode, error) {
	seasons, err := c.ensureOrderManifest(ctx, show, order)
	if err != nil {
		return nil, err
	}
	if selected, ok := orderedSeason(seasons, season); ok {
		if err := c.ensureOrderSeason(ctx, show, order, selected); err != nil {
			return nil, err
		}
	}
	return c.readDrawerSeason(ctx, c.providerDrawerEpisodes(show.Key, order), season)
}
