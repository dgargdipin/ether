package catalog

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A parent equality must lead the ordering index. Walking the global sort
// index for one show (or season) can exhaust it before finding a full page.
func episodeParentOrderIndex(f core.Filter, index string) string {
	if f.EpisodeSeasonKey != 0 {
		return index + "_by_season"
	}
	if f.EpisodeShowKey != 0 {
		return index + "_by_show"
	}
	return index
}

func (c *Catalog) indexedEpisodeWindow(ctx context.Context, index, where string, args []any, order string, offset, limit int) ([]core.Title, error) {
	// Keep the offset walk on keys and hydrate only the selected window.
	if store.DialectOf(c.db) == store.Postgres {
		return c.readEpisodeRanges(ctx, "catalog_titles e", where, args, order, []consoleSeekRange{{}}, offset, limit, false)
	}
	window := "SELECT e.key FROM catalog_titles e" + c.indexedBy(index) +
		" WHERE " + where + " ORDER BY " + order + " LIMIT ?"
	bind := append(append([]any(nil), args...), limit)
	if offset > 0 {
		window += " OFFSET ?"
		bind = append(bind, offset)
	}
	// The LIMIT in the joined subquery prevents SQLite from flattening the
	// key window into the hydration query.
	query := "SELECT " + prefixedCols("e") + " FROM (" + window +
		") keys CROSS JOIN catalog_titles e WHERE e.key=keys.key ORDER BY " + order
	return c.queryPagedTitles(ctx, query, bind...)
}

func (c *Catalog) indexedEpisodeReleaseWindow(ctx context.Context, q core.BrowseQuery, where string, args []any, offset, limit int) ([]core.Title, error) {
	index, order := "catalog_episode_release_asc", "(e.released_ts=0), e.released_ts ASC, e.key DESC"
	if q.Desc {
		index, order = "catalog_episode_release_desc", "(e.released_ts=0), e.released_ts DESC, e.key ASC"
	}
	return c.indexedEpisodeWindow(ctx, episodeParentOrderIndex(q.Filter, index), where, args, order, offset, limit)
}

var episodeScopedOrders = []struct{ index, columns string }{
	{"catalog_episode_key", "key"},
	{"catalog_titles_episode_name_asc", "sort_title,key"},
	{"catalog_titles_episode_name_desc", "sort_title DESC,key"},
	{"catalog_titles_episode_date_asc", "released_ts,key"},
	{"catalog_titles_episode_date_desc", "released_ts DESC,key"},
	{"catalog_episode_release_asc", "(released_ts=0),released_ts,key DESC"},
	{"catalog_episode_release_desc", "(released_ts=0),released_ts DESC,key"},
	{"catalog_episode_seek_sequence", "season,episode,key"},
	{"catalog_episode_seek_popularity_asc", "popularity,key"},
	{"catalog_episode_seek_popularity_desc", "popularity DESC,key"},
	{"catalog_episode_seek_rating_asc", "rating,key"},
	{"catalog_episode_seek_rating_desc", "rating DESC,key"},
	{"catalog_episode_seek_runtime_sec_asc", "runtime_sec,key"},
	{"catalog_episode_seek_runtime_sec_desc", "runtime_sec DESC,key"},
	{"catalog_episode_seek_year_asc", "year,key"},
	{"catalog_episode_seek_year_desc", "year DESC,key"},
	{"catalog_episode_seek_fetched_at_asc", "fetched_at,key"},
	{"catalog_episode_seek_fetched_at_desc", "fetched_at DESC,key"},
	{"catalog_titles_rating_order_asc", "(content_rating_rank = 0),content_rating_rank,key"},
	{"catalog_titles_rating_order_desc", "(content_rating_rank = 0),content_rating_rank DESC,key"},
	{"catalog_episode_show_title_asc", "episode_show_sort_title,key"},
	{"catalog_episode_show_title_desc", "episode_show_sort_title DESC,key"},
	{"catalog_episode_show_title_tie_asc", "episode_show_sort_title,sort_title,key"},
	{"catalog_episode_show_title_tie_desc", "episode_show_sort_title DESC,sort_title DESC,key"},
}

var episodeParentIndexPrefixes = []struct{ suffix, columns string }{
	{"_by_show", "show_key,"},
	{"_by_season", "show_key,season,"},
}

func init() {
	const component = "catalog_episode_parent_order"
	store.RegisterAfter(component, "catalog_episode_show_sort")
	var schema strings.Builder
	for _, order := range episodeScopedOrders {
		for _, parent := range episodeParentIndexPrefixes {
			columns := order.columns
			if parent.suffix == "_by_season" {
				columns = strings.TrimPrefix(columns, "season,")
			}
			schema.WriteString("CREATE INDEX " + order.index + parent.suffix + " ON catalog_titles(" +
				parent.columns + columns + ") WHERE type='episode' AND adult=0;\n")
		}
	}
	schema.WriteString(`
CREATE INDEX catalog_episode_release_asc ON catalog_titles((released_ts=0),released_ts,key DESC)
 WHERE type='episode' AND adult=0;
CREATE INDEX catalog_episode_release_desc ON catalog_titles((released_ts=0),released_ts DESC,key)
 WHERE type='episode' AND adult=0;
CREATE INDEX catalog_episode_count_keys ON catalog_titles(key, show_key, season, released_ts)
 WHERE type='episode' AND adult=0 AND show_key<>0;
CREATE INDEX catalog_episode_parent_count ON catalog_titles(show_key, season, key, released_ts)
 WHERE type='episode' AND adult=0 AND show_key<>0;
CREATE INDEX catalog_episode_parent_admission ON catalog_titles(type,key) WHERE type='show';
CREATE INDEX catalog_episode_parent_airing ON catalog_titles(show_key, released_ts, key)
 WHERE type='episode' AND adult=0 AND season>0 AND release_known=1;
`)
	store.Register(component, 1, schema.String())
	// PostgreSQL: catalog_episode_seek_sequence_by_season is the same index as catalog_episode_seek_sequence_by_show (the season prefix
	// repeats a column of the sequence order), on every episode; every write
	// to the table kept both. PostgreSQL takes no index hints, so it goes,
	// concurrently and after the server listens on a populated database.
	store.RegisterPostgresIndexDrop(component, 2, "catalog_episode_seek_sequence_by_season")
}
