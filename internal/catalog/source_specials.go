package catalog

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// All consumers supply the relevant shows and orders in special_orders. The
// canonical season-zero key range bounds the lookup to that show's specials.
// A watch key present anywhere in the provider order already has a position.
const effectiveSpecialsCTE = scopedSpecialsLookup + scopedSpecialsProjection

const scopedSpecialsLookup = `
 scoped_specials AS MATERIALIZED (
 SELECT o.show_key,o.provider,o.order_kind,t.key,t.episode,t.released_ts,t.adult,
 COALESCE(NULLIF(s.season_key,0),3000000000000000+h.tmdb_id*10000) AS season_key
 FROM special_orders o CROSS JOIN catalog_titles h CROSS JOIN catalog_titles t`

const scopedSpecialsProjection = `
 LEFT JOIN catalog_order_seasons s ON s.show_key=o.show_key AND s.provider=o.provider AND s.order_kind=o.order_kind AND s.season=0
 WHERE o.provider<>'tmdb' AND h.key=o.show_key AND h.tmdb_id>0 AND h.key<2900000000000000
 AND t.show_key=o.show_key AND t.type||''='episode' AND t.season=0
 AND t.key>=4000000000000000+h.tmdb_id*10000000 AND t.key<4000000000010000+h.tmdb_id*10000000
 ),
 canonical_specials AS (
 SELECT scoped_specials.*,
 MAX(episode) OVER (PARTITION BY show_key,provider,order_kind) AS canonical_max
 FROM scoped_specials
 ),
 unmatched_specials AS (
 SELECT c.*,EXISTS (SELECT 1 FROM catalog_order_episodes p
 WHERE p.show_key=c.show_key AND p.provider=c.provider AND p.order_kind=c.order_kind AND p.season=0 AND p.episode=c.episode) AS occupied
 FROM canonical_specials c
 WHERE NOT EXISTS (SELECT 1 FROM catalog_order_episodes p
 WHERE p.show_key=c.show_key AND p.provider=c.provider AND p.order_kind=c.order_kind AND p.episode_key=c.key)
 ),
 effective_specials AS (
 SELECT u.show_key,u.provider,u.order_kind,u.key,u.season_key,u.released_ts,u.adult,
 CASE WHEN u.occupied THEN
   COALESCE((SELECT MAX(p.episode) FROM catalog_order_episodes p
     WHERE p.show_key=u.show_key AND p.provider=u.provider AND p.order_kind=u.order_kind AND p.season=0 AND p.episode>u.canonical_max),u.canonical_max)
   + ROW_NUMBER() OVER (PARTITION BY u.show_key,u.provider,u.order_kind,u.occupied ORDER BY u.key)
 ELSE u.episode END AS episode
 FROM unmatched_specials u
 )`

const singleShowSpecialsCTE = `WITH special_orders(show_key,provider,order_kind) AS (
 VALUES (CAST(? AS BIGINT),CAST(? AS TEXT),CAST(? AS TEXT))
 ),` + effectiveSpecialsCTE

func (c *Catalog) retainedSpecialCount(ctx context.Context, show core.RatingKey, order core.EpisodeOrder) (int, error) {
	var count int
	err := c.db.QueryRowContext(ctx, singleShowSpecialsCTE+` SELECT COUNT(*) FROM effective_specials`, show, order.Source, order.Kind).Scan(&count)
	return count, err
}
