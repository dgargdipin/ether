package pluginitems

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// artistWatchAncestors starts with the viewer's completed plays, then resolves
// only those items and their ancestors. An unplayed library contributes no rows.
func artistWatchAncestors(libraryID core.LibraryID, viewerID int64) (string, []any) {
	ordinaryBase := core.PluginKeyOffset
	virtualBase := ordinaryBase - core.PluginKeyBase + core.PluginPartKeyBase
	return `WITH RECURSIVE viewer_plays AS (
		SELECT rating_key, view_count FROM state_watch
		WHERE user_id = ? AND view_count > 0 AND rating_key > ? AND rating_key < ?
	), watched_ancestors(ref, parent_ref, played_ref, plays) AS (
		SELECT i.item_ref, i.parent_ref, w.rating_key, w.view_count
		FROM viewer_plays w JOIN plugin_items i ON i.seq = w.rating_key - CAST(? AS BIGINT)
		WHERE i.library_id = ?
		UNION
		SELECT i.item_ref, i.parent_ref, w.rating_key, w.view_count
		FROM viewer_plays w
		JOIN plugin_item_parts p ON p.seq = w.rating_key - CAST(? AS BIGINT)
		JOIN plugin_items i ON i.item_ref = p.item_ref
		WHERE i.library_id = ?
		UNION
		SELECT i.item_ref, i.parent_ref, w.rating_key, w.view_count
		FROM viewer_plays w
		JOIN plugin_items i ON i.seq = (w.rating_key - CAST(? AS BIGINT)) / CAST(? AS BIGINT)
		WHERE w.rating_key >= ? AND i.library_id = ?
		UNION
		SELECT p.item_ref, p.parent_ref, w.played_ref, w.plays
		FROM watched_ancestors w JOIN plugin_items p ON p.item_ref = w.parent_ref
		WHERE p.library_id = ?
	)`, []any{viewerID, ordinaryBase, virtualBase + core.PluginPartMaxSeq*core.PluginPartStride,
		ordinaryBase, libraryID, ordinaryBase, libraryID,
		virtualBase, core.PluginPartStride, virtualBase + core.PluginPartStride, libraryID, libraryID}
}

// BrowseMusicArtists orders stored artist rows before projecting a page.
func (s *Service) BrowseMusicArtists(ctx context.Context, q BrowseQuery, search string, sortBy core.SortOrder, desc bool, albumLevel string, offset int) (BrowsePage, error) {
	limit := min(max(q.Limit, 1), MaxBrowseLimit)
	tally, err := s.browseTallyProbe(ctx, q, "", q.Level)
	if err != nil {
		return BrowsePage{}, err
	}
	plan, err := s.buildBrowsePlan(ctx, q, "", q.Level, "sort_title", "str", desc, false, limit, tally)
	if err != nil || plan.empty {
		return BrowsePage{}, err
	}
	where, args := plan.fullWhereAndArgs()
	if len(tokenizeSearchQuery(search)) > 0 {
		tally.totalExact = false
		where, args = appendMusicSearch(where, args, search, store.DialectOf(s.db) == store.Postgres)
	}
	direction := "ASC"
	if desc {
		direction = "DESC"
	}
	var prefix, metric string
	var prefixArgs, metricArgs []any
	switch sortBy {
	case core.SortPlayCount:
		prefix, prefixArgs = artistWatchAncestors(q.LibraryID, q.ViewerID)
		prefix += `, artist_plays AS (
			SELECT ref, SUM(plays) AS plays
			FROM (SELECT DISTINCT ref, played_ref, plays FROM watched_ancestors) played
			GROUP BY ref
		) `
		metric = `COALESCE((SELECT plays FROM artist_plays p WHERE p.ref = i.item_ref), 0)`
	case core.SortAlbumCount:
		metric = `COALESCE((SELECT child_count FROM plugin_item_parent_tally t
			WHERE t.library_id = i.library_id AND t.parent_ref = i.item_ref AND t.child_level = ?), 0)`
		metricArgs = []any{albumLevel}
	}
	order := "i.sort_title " + direction + ", i.item_ref ASC"
	if metric != "" {
		order = metric + " " + direction + ", i.sort_title ASC, i.item_ref ASC"
	}
	pageArgs := append(append(append(append([]any(nil), prefixArgs...), args...), metricArgs...), limit, offset)
	items, err := s.queryItems(ctx, prefix+" SELECT "+prefixedItemCols("i.")+
		" FROM plugin_items i WHERE "+where+" ORDER BY "+order+" LIMIT ? OFFSET ?", pageArgs, true)
	if err != nil {
		return BrowsePage{}, err
	}
	total := tally.total
	if !tally.totalExact {
		err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM plugin_items i WHERE "+where, args...).Scan(&total)
		if err != nil {
			return BrowsePage{}, err
		}
	}
	return BrowsePage{Items: items, Total: total, TotalExact: true}, nil
}
