package catalog

import (
	"context"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// LIMIT keeps PostgreSQL's lookups correlated with the viewer's rows.
// PostgreSQL can reorder ordinary joins and walk the catalogue first.
func postgresEpisodeKeyJoins(keyExpr string) string {
	return ` CROSS JOIN LATERAL (SELECT * FROM catalog_titles WHERE key=` + keyExpr + ` LIMIT 1) e
		CROSS JOIN LATERAL (SELECT * FROM catalog_titles WHERE key=e.show_key LIMIT 1) t`
}

func (c *Catalog) playedEpisodesFrom() string {
	if store.DialectOf(c.db) == store.Postgres {
		return ` FROM state_watch w` + postgresEpisodeKeyJoins("w.rating_key") + `
		WHERE w.user_id=? AND w.view_count>0 AND `
	}
	// Keep the viewer's watch rows as SQLite's outer loop.
	return ` FROM state_watch w CROSS JOIN catalog_titles e CROSS JOIN catalog_titles t ON t.key=e.show_key
		WHERE w.user_id=? AND w.view_count>0 AND e.key=w.rating_key AND `
}

// PlayedEpisodesByLastViewed pages a viewer's played episodes, most recently
// played first (or least recently first), whose series and episode pass the
// browse filter show. It joins the viewer's watch rows to the catalogue so
// both the sort and the page follow the viewer's own history, never the
// library; the SQL carries the viewer's exclusions, so a page costs the
// viewer's played set, not the catalogue's size. Only episodes with a view
// (view_count>0) are returned. showKey, when nonzero, restricts to one
// series. Ties break by key, so the order is total.
func (c *Catalog) PlayedEpisodesByLastViewed(ctx context.Context, show core.Filter, userID int64, showKey core.RatingKey, desc bool, offset, limit int) ([]core.Title, error) {
	return c.playedEpisodesByLastViewed(ctx, show, userID, showKey, desc, offset, limit, core.Title{})
}

func (c *Catalog) playedEpisodesByLastViewed(ctx context.Context, show core.Filter, userID int64, showKey core.RatingKey, desc bool, offset, limit int, after core.Title) ([]core.Title, error) {
	if show.IncludeKeys != nil && len(show.IncludeKeys) == 0 {
		return nil, nil
	}
	where, args, err := c.playedEpisodesWhere(ctx, show, showKey)
	if err != nil {
		return nil, err
	}
	const undated = "(CASE WHEN w.last_viewed_at>0 THEN 0 ELSE 1 END)"
	order, index := undated+", w.last_viewed_at ASC", "state_watch_completed_date_asc"
	columns, specs := []string{undated, "w.last_viewed_at"}, []core.SortSpec{{}, {}}
	rank := 0
	if after.LastViewedSortAt <= 0 {
		rank = 1
	}
	values := []any{rank, after.LastViewedSortAt}
	if desc {
		order, index = "w.last_viewed_at DESC", "state_watch_completed_date_desc"
		columns, specs, values = columns[1:], []core.SortSpec{{Desc: true}}, values[1:]
	}
	from := c.playedEpisodesFrom()
	if store.DialectOf(c.db) == store.SQLite {
		from = " FROM state_watch w INDEXED BY " + index + " CROSS JOIN " + sqliteEpisodeHistoryTitles +
			" WHERE w.user_id=? AND w.view_count>0 AND e.key=w.rating_key AND "
	}
	if after.Key != 0 {
		boundary := strings.LastIndex(from, " WHERE ")
		source, predicate := strings.TrimPrefix(from[:boundary], " FROM "), from[boundary+len(" WHERE "):]
		spans := browseSeekRanges(columns, specs, values, "w.rating_key", false, after.Key)
		slices.Reverse(spans)
		return c.readEpisodeSeekRanges(ctx, source, predicate+where, append([]any{userID}, args...),
			order+", w.rating_key ASC", spans, limit, true)
	}
	q := `SELECT ` + prefixedCols("e") + `, w.last_viewed_at` + from + where + `
		ORDER BY ` + order + `, w.rating_key ASC LIMIT ? OFFSET ?`
	a := append([]any{userID}, args...)
	a = append(a, limit, max(offset, 0))
	return c.queryHistoryTitles(ctx, true, q, a...)
}

// CountPlayedEpisodes counts the viewer's played episodes matching the
// series and episode predicates in show, restricted to one series when
// showKey is nonzero. Its cost follows the viewer's played set.
func (c *Catalog) CountPlayedEpisodes(ctx context.Context, show core.Filter, userID int64, showKey core.RatingKey) (int, error) {
	if show.IncludeKeys != nil && len(show.IncludeKeys) == 0 {
		return 0, nil
	}
	where, args, err := c.playedEpisodesWhere(ctx, show, showKey)
	if err != nil {
		return 0, err
	}
	var total int
	a := append([]any{userID}, args...)
	if core.BoundedItemTotals(ctx) {
		return countItemMatches(ctx, c.metadataReader(ctx), c.playedEpisodesFrom()+where, a)
	}
	err = store.ScanRead(ctx, c.metadataReader(ctx), `SELECT COUNT(*)`+c.playedEpisodesFrom()+where, a, &total)
	return total, err
}

// playedEpisodesWhere is storedEpisodesWhere plus the viewer's play (the
// caller adds w.view_count>0) and an optional single-series restriction.
func (c *Catalog) playedEpisodesWhere(ctx context.Context, show core.Filter, showKey core.RatingKey) (string, []any, error) {
	if err := c.ensureCatalogueSources(ctx, show); err != nil {
		return "", nil, err
	}
	show = c.viewerPaging(ctx, show)
	where, args, err := c.storedEpisodesWhere(ctx, show)
	if err != nil {
		return "", nil, err
	}
	if showKey != 0 {
		where += " AND t.key=?"
		args = append(args, showKey)
	}
	return where, args, nil
}

// Read played episodes from the viewer's completed rows for non-history
// sorts too. Key order can seek directly on the completed-watch index.
func (c *Catalog) playedEpisodeOrderPage(ctx context.Context, q core.BrowseQuery, after core.RatingKey, offset, limit int, byKey bool) ([]core.Title, error) {
	filter := q.Filter
	filter.Group = nil
	where, args, err := c.playedEpisodesWhere(ctx, filter, 0)
	if err != nil {
		return nil, err
	}
	order := storedChildOrder("e", q) + browseKeyOrder("e", q)
	if q.Sort == core.SortUpdated && filter.UpdatedAfter == 0 {
		where = "e.fetched_at>=? AND " + where
		args = append([]any{int64(0)}, args...)
	}

	lo, hi := episodeKeyStart, core.AllocatedEpisodeBase+core.AllocatedKeyMaxSeq
	if byKey {
		order = "w.rating_key ASC"
		if q.Sort != "" && q.Desc {
			order = "w.rating_key DESC"
			if after != 0 {
				hi, offset = int64(after), 0
			}
		} else if after != 0 {
			lo, offset = int64(after), 0
		}
	}
	where += " AND w.rating_key>? AND w.rating_key<?"
	args = append(append([]any{q.Filter.Group.UserID}, args...), lo, hi, limit, offset)
	return c.queryPagedTitles(ctx, "SELECT "+prefixedCols("e")+c.playedEpisodesFrom()+where+" ORDER BY "+order+" LIMIT ? OFFSET ?", args...)
}
