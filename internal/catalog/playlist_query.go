package catalog

import (
	"context"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// playlistSelectionSQL builds only identities and their source rank. The
// saved limit applies before parent deduplication and request filters; no
// source title is hydrated until its final page has been selected.
func (c *Catalog) playlistSelectionSQL(ctx context.Context, source core.BrowseQuery, cap int, rank bool) (string, []any, error) {
	alias, from, where, args, err := c.playlistPredicate(ctx, source.Filter)
	if err != nil {
		return "", nil, err
	}
	columns := alias + ".key, " + alias + ".show_key, " + alias + ".season"
	if !rank && cap <= 0 {
		return "SELECT " + columns + ", 0 AS ordinal FROM " + from + " WHERE " + where, args, nil
	}
	from, order := c.playlistOrder(ctx, source, alias, from, false)
	selectSQL := "SELECT " + columns + ", ROW_NUMBER() OVER(ORDER BY " + order + ") AS ordinal FROM " + from + " WHERE " + where + " ORDER BY " + order
	if cap > 0 {
		selectSQL += " LIMIT ?"
		args = append(args, cap)
	}
	return selectSQL, args, nil
}

func (c *Catalog) playlistPredicate(ctx context.Context, filter core.Filter) (alias, from, where string, args []any, err error) {
	alias, from = "t", "catalog_titles t"
	switch filter.Type {
	case core.TypeEpisode:
		alias = "e"
		from = "catalog_titles e JOIN catalog_titles t ON t.key=e.show_key"
		where, args, err = c.storedEpisodesWhere(ctx, filter)
	case core.TypeSeason:
		alias = "s"
		from = "catalog_titles s JOIN catalog_titles t ON t.key=s.show_key"
		where, args, err = c.storedSeasonsWhere(ctx, filter, false)
	default:
		where, args, err = c.browseWhere(ctx, filter)
	}
	return
}

func (c *Catalog) playlistOrder(ctx context.Context, source core.BrowseQuery, alias, from string, requestSort bool) (string, string) {
	var order string
	if len(source.SortTerms) != 0 {
		compiled := c.compileBrowseSort(ctx, source, alias, from)
		from, order = compiled.from, strings.Join(compiled.expressions, ", ")
		if requestSort {
			order = strings.Join(compiled.expressions[:len(source.SortTerms)], ", ") + ", " + alias + ".key ASC"
		}
	} else {
		order = browseOrder(source)
		if alias != "t" {
			order = storedChildOrder(alias, source)
		}
		if source.SortLastViewed {
			dir := "ASC"
			if source.Desc {
				dir = "DESC"
			}
			order = fmt.Sprintf("CASE WHEN EXISTS(SELECT 1 FROM state_watch w WHERE w.user_id=%d AND w.rating_key=%s.key AND w.last_viewed_at>0) THEN 0 ELSE 1 END, (SELECT w.last_viewed_at FROM state_watch w WHERE w.user_id=%d AND w.rating_key=%s.key) %s, ", source.SortViewerID, alias, source.SortViewerID, alias, dir) + order
		}
		order += browseKeyOrder(alias, source)
	}
	return from, order
}

func (*Catalog) BrowsePlaylistInSQL() bool { return true }

func (c *Catalog) browsePlaylist(ctx context.Context, q core.BrowseQuery) (core.Page, error) {
	source := *q.PlaylistSource
	source.Filter = c.viewerPaging(ctx, source.Filter)
	source.Offset = q.Offset

	projection := "key"
	if source.Filter.Type == core.TypeEpisode {
		switch q.Filter.Type {
		case core.TypeShow:
			projection = "show_key"
		case core.TypeSeason:
			projection = "CAST(" + fmt.Sprint(int64(core.KindSeason)*1_000_000_000_000_000) + " + (show_key % 1000000000000000)*10000 + season AS BIGINT)"
		}
	}
	q.Filter = c.viewerPaging(ctx, q.Filter)
	alias, from, where, vals, err := c.playlistPredicate(ctx, q.Filter)
	if err != nil {
		return core.Page{}, err
	}
	order := "p.ordinal"
	if len(q.SortTerms) > 0 {
		from, order = c.playlistOrder(ctx, q, alias, from, true)
	}
	join := " FROM projected p JOIN " + strings.Replace(from, "catalog_titles "+alias, "catalog_titles "+alias+" ON "+alias+".key=p.selected_key", 1) + " WHERE " + where
	selection := func(rank bool) (string, []any, error) {
		sql, args, err := c.playlistSelectionSQL(ctx, source, q.PlaylistSourceLimit, rank)
		if err != nil {
			return "", nil, err
		}
		projected := "SELECT key AS selected_key, ordinal FROM members"
		if projection != "key" {
			projected = "SELECT " + projection + " AS selected_key, MIN(ordinal) AS ordinal FROM members GROUP BY " + projection
		}
		return "WITH members AS (" + sql + "), projected AS (" + projected + ") ", append(args, vals...), nil
	}
	if source.Filter.Type == q.Filter.Type && q.PlaylistSourceLimit <= 0 {
		// Without a saved limit or parent projection the two predicates
		// share a row. Let the planner use the catalogue's existing indexes.
		_, _, sourceWhere, sourceArgs, err := c.playlistPredicate(ctx, source.Filter)
		if err != nil {
			return core.Page{}, err
		}
		if len(q.SortTerms) == 0 && (!q.PlaylistSummaryOnly || q.PlaylistLimit > 0) {
			from, order = c.playlistOrder(ctx, source, alias, from, false)
		}
		join = " FROM " + from + " WHERE (" + sourceWhere + ") AND (" + where + ")"
		selection = func(bool) (string, []any, error) {
			return "", append(append([]any{}, sourceArgs...), vals...), nil
		}
	}

	// Ranking is only needed for an aggregate when a limit changes membership
	// in source order. The data query ranks the source to preserve stored order.
	prefix, args, err := selection(q.PlaylistLimit > 0 && len(q.SortTerms) == 0)
	if err != nil {
		return core.Page{}, err
	}
	runtime := alias + ".runtime_sec"
	aggregate := "SELECT COUNT(*), COALESCE(SUM(" + runtime + "), 0)" + join
	if q.PlaylistLimit > 0 {
		aggregate = "SELECT COUNT(*), COALESCE(SUM(runtime_sec), 0) FROM (SELECT " + runtime + " AS runtime_sec" + join + " ORDER BY " + order + " LIMIT ?) limited"
		args = append(args, q.PlaylistLimit)
	}
	var page core.Page
	if err = c.db.QueryRowContext(ctx, prefix+aggregate, args...).Scan(&page.Total, &page.PlaylistDurationSec); err != nil {
		return core.Page{}, err
	}
	if q.PlaylistSummaryOnly || q.Offset >= page.Total {
		return page, nil
	}
	prefix, args, err = selection(len(q.SortTerms) == 0)
	if err != nil {
		return core.Page{}, err
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	limit = min(limit, 1000, page.Total-max(q.Offset, 0))
	page.Items, err = c.queryPagedTitles(ctx, prefix+"SELECT "+prefixedCols(alias)+join+" ORDER BY "+order+" LIMIT ? OFFSET ?", append(args, limit, max(q.Offset, 0))...)
	return page, err
}
