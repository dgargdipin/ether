package catalog

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/core"
)

// StaticMoviePlaylistPage reads ordered entries and the runtime aggregate
// of a static native movie playlist. Other sources can derive runtime or type
// from plugin data, so their existing renderer retains membership selection.
func (c *Catalog) StaticMoviePlaylistPage(ctx context.Context, userID int64, key core.RatingKey, filter core.Filter, offset, limit int) (core.Page, bool, error) {
	filter.Type = core.TypeMovie
	filter = c.viewerPaging(ctx, filter)
	where, args, err := c.browseWhere(ctx, filter)
	if err != nil {
		return core.Page{}, true, err
	}
	const from = ` FROM state_playlist_items i
 JOIN state_playlists pl ON pl.id=i.playlist_id
 LEFT JOIN catalog_titles t ON t.key=i.rating_key
 WHERE i.playlist_id=? AND pl.user_id=? AND pl.smart_uri=''`
	const nativeMovie = `t.key IS NOT NULL AND i.rating_key>=1000000000000000 AND i.rating_key<2000000000000000 AND t.runtime_sec>0`
	const membership = ` FROM state_playlist_items i
 WHERE i.playlist_id=? AND EXISTS (SELECT 1 FROM state_playlists pl
 WHERE pl.id=i.playlist_id AND pl.user_id=? AND pl.smart_uri='')`
	summary := "SELECT COUNT(*) AS total,COUNT(CASE WHEN " + nativeMovie + " AND (" + where +
		") THEN 1 END) AS admitted,COALESCE(SUM(t.runtime_sec),0) AS runtime" + from
	query := `WITH summary AS (` + summary + `), page AS (
 SELECT i.rating_key,i.item_id,i.position` + membership + ` ORDER BY i.position LIMIT ? OFFSET ?
) SELECT summary.total,summary.admitted,summary.runtime,page.rating_key,page.item_id
FROM summary LEFT JOIN page ON summary.total=summary.admitted ORDER BY page.position`
	args = append(args, key.TMDB(), userID, key.TMDB(), userID, limit, offset)
	rows, err := c.db.QueryContext(ctx, query, args...)
	if err != nil {
		return core.Page{}, true, err
	}
	defer rows.Close()
	var keys []core.RatingKey
	page := core.Page{TotalExact: true}
	for rows.Next() {
		var admitted int
		var k, id sql.NullInt64
		if err := rows.Scan(&page.Total, &admitted, &page.PlaylistDurationSec, &k, &id); err != nil {
			return core.Page{}, true, err
		}
		if page.Total != admitted {
			return core.Page{}, false, nil
		}
		if k.Valid && id.Valid {
			keys = append(keys, core.RatingKey(k.Int64))
			page.PlaylistItemIDs = append(page.PlaylistItemIDs, id.Int64)
		}
	}
	if err := rows.Err(); err != nil {
		return core.Page{}, true, err
	}
	rows.Close()
	if len(keys) == 0 {
		return page, true, nil
	}
	titles, err := c.CachedGetMany(ctx, keys)
	if err != nil {
		return core.Page{}, true, err
	}
	for _, k := range keys {
		title, found := titles[k]
		if !found {
			return core.Page{}, false, nil
		}
		page.Items = append(page.Items, title)
	}
	return page, true, nil
}
