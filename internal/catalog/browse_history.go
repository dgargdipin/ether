package catalog

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const sqliteEpisodeHistoryTitles = "catalog_titles e NOT INDEXED CROSS JOIN catalog_titles t NOT INDEXED ON t.key=e.show_key"

// browseHistoryPage puts dated watch history first, followed by never-viewed
// titles in catalogue order. The history index bounds the first walk to this
// viewer; state changes are read afresh for every request.
func (c *Catalog) browseHistoryPage(ctx context.Context, q core.BrowseQuery, where string, args []any, alias string, offset, limit int) ([]core.Title, error) {
	from := "catalog_titles t" + c.browseIndexHint(q.Filter)
	historyJoin := " CROSS JOIN catalog_titles t"
	historyLink := "t.key=w.rating_key"
	if alias != "t" {
		from = "catalog_titles " + alias + " JOIN catalog_titles t ON t.key=" + alias + ".show_key"
		historyJoin = " CROSS JOIN catalog_titles " + alias + " CROSS JOIN catalog_titles t"
		historyLink = alias + ".key=w.rating_key AND t.key=" + alias + ".show_key"
	}
	items := []core.Title{}
	count := 0
	read := c.queryTitles
	if alias == "e" {
		read = c.queryPagedTitles
	}
	if q.SortViewerID > 0 {
		dir, index := "ASC", "state_watch_last_viewed_asc"
		if q.Desc {
			dir, index = "DESC", "state_watch_last_viewed"
		}
		order := "w.last_viewed_at " + dir + browseSecondaryOrder(alias, q.Filter.Type, q.SecondarySorts)
		if alias == "t" {
			order += ", t.sort_title ASC"
		}
		key := alias + ".key"
		watchFrom := "state_watch w"
		if alias == "t" {
			if store.DialectOf(c.db) == store.Postgres {
				historyJoin = " CROSS JOIN LATERAL (SELECT * FROM catalog_titles WHERE key=w.rating_key LIMIT 1) t"
				historyLink = "1=1"
			} else {
				watchFrom += c.indexedBy(index)
				historyJoin = " CROSS JOIN catalog_titles t NOT INDEXED"
			}
		} else if alias == "e" && store.DialectOf(c.db) == store.SQLite {
			// A cold jump past the watched run uses this join twice: once
			// to read the page and once to locate the start of unplayed
			// episodes. Keep both reads on episode and parent rowids.
			watchFrom += c.indexedBy(index)
			historyJoin = " CROSS JOIN " + sqliteEpisodeHistoryTitles
			historyLink = "e.key=w.rating_key"
			key = "w.rating_key"
		} else if alias == "e" {
			// Resume history can belong to an unplayed episode. Drive from
			// the viewer's dated rows, with point lookups in either case.
			historyJoin = postgresEpisodeKeyJoins("w.rating_key")
			historyLink = "1=1"
			key = "w.rating_key"
		}
		order += ", " + key + " ASC"
		fromHistory := " FROM " + watchFrom + historyJoin + " WHERE w.user_id=? AND w.last_viewed_at>0 AND " + historyLink + " AND " + where
		a := append([]any{q.SortViewerID}, args...)
		if alias == "s" {
			if err := store.ScanRead(ctx, c.sqliteCatalogueReader(ctx), "SELECT COUNT(*)"+fromHistory, a, &count); err != nil {
				return nil, err
			}
		}
		if alias != "s" || offset < count {
			query := "SELECT " + prefixedCols(alias) + ", w.last_viewed_at" + fromHistory + " ORDER BY " + order + " LIMIT ? OFFSET ?"
			if alias == "t" {
				// Retain history's title tie order while delaying wide rows
				// until after a numeric jump through the viewer's index.
				outerOrder := "p.last_viewed_at " + dir + browseSecondaryOrder(alias, q.Filter.Type, q.SecondarySorts) + ", t.sort_title ASC, t.key ASC"
				query = "SELECT " + prefixedCols("t") + ", p.last_viewed_at FROM (SELECT t.key,w.last_viewed_at" +
					fromHistory + " ORDER BY " + order + " LIMIT ? OFFSET ?) p JOIN catalog_titles t ON t.key=p.key ORDER BY " + outerOrder
			}
			rows, err := c.queryHistoryTitles(ctx, alias == "e", query, append(a, limit, offset)...)
			if err != nil {
				return nil, err
			}
			items = append(items, rows...)
			if len(items) == limit {
				return items, nil
			}
			if alias != "s" {
				// A short page locates the end of the dated run. Only an
				// empty deep page needs its exact length to translate the
				// offset into the never-viewed run.
				count = offset + len(items)
				if offset > 0 && len(items) == 0 {
					if err := store.ScanRead(ctx, c.sqliteCatalogueReader(ctx), "SELECT COUNT(*)"+fromHistory, a, &count); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	if len(items) < limit && offset+len(items) >= count {
		skip := max(0, offset-count)
		q.SortLastViewed = false
		q.Desc = false
		order := browseOrder(q)
		if alias != "t" {
			order = storedChildOrder(alias, q)
			if alias == "e" && len(q.SecondarySorts) == 0 && q.Filter.IncludeKeys == nil {
				from = "catalog_titles " + alias + c.episodeOrderIndex(q)
				probe, vals, err := c.storedEpisodesProbeWhere(ctx, q.Filter)
				if err != nil {
					return nil, err
				}
				where, args = probe, vals
			}
		}
		a := append([]any{}, args...)
		predicate := ""
		if q.SortViewerID > 0 {
			predicate = " AND NOT EXISTS (SELECT 1 FROM state_watch w WHERE w.user_id=? AND w.rating_key=" + alias + ".key AND w.last_viewed_at>0 LIMIT 1 OFFSET 0)"
			a = append(a, q.SortViewerID)
		}
		a = append(a, limit-len(items), skip)
		rows, err := read(ctx, "SELECT "+prefixedCols(alias)+" FROM "+from+" WHERE "+where+predicate+" ORDER BY "+order+browseKeyOrder(alias, q)+" LIMIT ? OFFSET ?", a...)
		if err != nil {
			return nil, err
		}
		items = append(items, rows...)
	}
	return items, nil
}
