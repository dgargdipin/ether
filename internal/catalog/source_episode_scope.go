package catalog

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// currentEpisodeScope limits both branches to the requested, indexed series.
// Canonical coordinates stay in their existing rows; provider coordinates are
// selected from their own order's primary key and preserve the same watch key.
func (c *Catalog) currentEpisodeScope(ctx context.Context, shows []core.RatingKey) (string, []any, error) {
	chosen, err := c.readShowOrders(ctx, shows)
	if err != nil {
		return "", nil, err
	}
	sql, args := episodeScope(shows, chosen)
	return sql, args, nil
}

func episodeScope(shows []core.RatingKey, chosen map[core.RatingKey]showOrder) (string, []any) {
	var args []any
	parts := make([]string, 0, len(shows))
	for _, show := range shows {
		choice := chosen[show]
		layout := 0
		if choice.order.Source != "" && providerLayout(&choice.title, choice.order) {
			layout = 1
		}
		parts = append(parts, "(CAST(? AS BIGINT),CAST(? AS TEXT),CAST(? AS TEXT),CAST(? AS BIGINT))")
		args = append(args, show, choice.order.Source, choice.order.Kind, layout)
	}
	// Keep chosen_orders on the outside of the canonical lookup on SQLite.
	sql := `WITH chosen_orders(show_key,provider,order_kind,uses_layout) AS (VALUES ` + strings.Join(parts, ",") + `),
 special_orders AS (SELECT DISTINCT show_key,provider,order_kind FROM chosen_orders WHERE uses_layout=1),
 ` + effectiveSpecialsCTE + `,
 scoped_episodes(key,show_key,season,episode,season_key,air_ts,air_date,uses_layout) AS (
 SELECT e.episode_key,e.show_key,e.season,e.episode,s.season_key,t.released_ts,e.air_date,CASE WHEN d.key IS NOT NULL OR o.provider='manual' THEN 0 ELSE 1 END
 FROM chosen_orders o CROSS JOIN catalog_order_episodes e
 JOIN catalog_order_seasons s ON s.show_key=e.show_key AND s.provider=e.provider AND s.order_kind=e.order_kind AND s.season=e.season
 JOIN catalog_titles t ON t.key=e.episode_key
 LEFT JOIN catalog_title_overrides d ON d.key=e.episode_key AND d.field='releaseDate'
 WHERE o.uses_layout=1 AND e.show_key=o.show_key AND e.provider=o.provider AND e.order_kind=o.order_kind
 UNION ALL
 SELECT e.key,e.show_key,e.season,e.episode,
 3000000000000000+e.show_tmdb*10000+e.season,e.released_ts,'',0
 FROM chosen_orders o CROSS JOIN catalog_titles e
 WHERE o.uses_layout=0 AND e.show_key=o.show_key AND e.type='episode' AND e.key<5000000000000000
 UNION ALL
 SELECT e.key,e.show_key,0,e.episode,e.season_key,e.released_ts,'',0
 FROM effective_specials e
 ) `
	return sql, args
}

// Read title rows by the keys emitted by the scope on SQLite.
const scopedEpisodeTitles = ` FROM scoped_episodes e CROSS JOIN catalog_titles t`

const scopedAired = `((e.uses_layout=0 AND e.air_ts<>0 AND e.air_ts<=?) OR (e.uses_layout=1 AND e.air_date<>'' AND e.air_date<=?))`
const scopedAirAfter = `((e.uses_layout=0 AND e.air_ts>?) OR (e.uses_layout=1 AND e.air_date>?))`
