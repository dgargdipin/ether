package catalog

import (
	"context"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// CachedAiredEpisodes returns locally stored, aired, non-adult episodes in
// descending air-date order. A zero show key selects all shows. It performs
// no network access or viewer filtering; callers must enforce viewer policy
// before applying their final limit.
func (c *Catalog) CachedAiredEpisodes(ctx context.Context, show core.RatingKey, offset, limit int) (core.Page, error) {
	return c.cachedAiredEpisodes(ctx, show, offset, limit, true)
}

func (c *Catalog) cachedAiredEpisodes(ctx context.Context, show core.RatingKey, offset, limit int, count bool) (core.Page, error) {
	if show != 0 && show.Kind() != core.KindShow || offset < 0 {
		return core.Page{}, errors.New("catalog: invalid aired episode query")
	}
	if limit <= 0 {
		limit = 50
	}
	limit = min(limit, 500)
	asOf := c.now()
	where := `t.type='episode' AND t.adult=0 AND t.release_known=1 AND t.show_key<>0 AND t.released_ts<=?`
	args := []any{asOf.Unix()}
	from := "catalog_titles t"
	if show != 0 {
		from += c.indexedBy("catalog_titles_episode_aired")
		where += ` AND t.show_key=?`
		args = append(args, int64(show))
	} else if !count {
		from += c.indexedBy("catalog_titles_episode_release")
	}
	var total int
	if count {
		if err := store.ScanRead(ctx, c.metadataReader(ctx), `SELECT COUNT(*) FROM `+from+` WHERE `+where, args, &total); err != nil {
			return core.Page{}, err
		}
	}
	query := `SELECT ` + prefixedCols("t") + ` FROM ` + from + ` WHERE ` + where + ` ORDER BY t.released_ts DESC,t.key ASC LIMIT ? OFFSET ?`
	if show == 0 && store.DialectOf(c.db) == store.Postgres {
		// Seek and page in the covering index before loading the full titles.
		query = `SELECT ` + prefixedCols("t") + ` FROM (
			SELECT t.key,t.released_ts FROM catalog_titles t WHERE ` + where + `
			ORDER BY t.released_ts DESC,t.key ASC LIMIT ? OFFSET ?
		) page JOIN catalog_titles t ON t.key=page.key ORDER BY page.released_ts DESC,page.key ASC`
	}
	items, err := c.queryTitles(ctx, query, append(append([]any{}, args...), limit, offset)...)
	if err != nil {
		return core.Page{}, err
	}
	if err := c.applyAirAddedTimes(ctx, items, asOf); err != nil {
		return core.Page{}, err
	}
	if !count && len(items) < limit {
		return core.Page{Items: items, Total: offset + len(items), TotalExact: true}, nil
	}
	return core.Page{Items: items, Total: total}, nil
}

// CachedAiredEpisodesMany reads the same newest-first window and total for
// each requested show. The requested show keys are bound as a set.
func (c *Catalog) CachedAiredEpisodesMany(ctx context.Context, shows []core.RatingKey, limit int) (map[core.RatingKey]core.Page, error) {
	out := make(map[core.RatingKey]core.Page, len(shows))
	if limit <= 0 {
		limit = 50
	}
	limit = min(limit, 500)
	var keys []core.RatingKey
	seen := map[core.RatingKey]bool{}
	for _, show := range shows {
		if show == 0 || show.Kind() != core.KindShow {
			return nil, errors.New("catalog: invalid aired episode query")
		}
		if !seen[show] {
			seen[show] = true
			keys = append(keys, show)
			out[show] = core.Page{Items: []core.Title{}}
		}
	}
	asOf := c.now()
	const where = `t.type='episode' AND t.adult=0 AND t.release_known=1 AND t.released_ts<=?`
	from := "catalog_titles t" + c.indexedBy("catalog_titles_episode_aired")
	if len(keys) == 0 {
		return out, nil
	}
	member, bound := c.keyMembership("t.show_key", false, keys)
	args := append([]any{asOf.Unix()}, bound...)
	scope := " FROM " + from + " WHERE " + where + " AND " + member
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), "SELECT t.show_key,COUNT(*)"+scope+" GROUP BY t.show_key", args...)
	if err != nil {
		return nil, err
	}
	found := false
	for rows.Next() {
		var show int64
		var total int
		if err := rows.Scan(&show, &total); err != nil {
			rows.Close()
			return nil, err
		}
		page := out[core.RatingKey(show)]
		page.Total = total
		out[core.RatingKey(show)] = page
		found = true
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	if !found {
		return out, nil
	}
	// Rank only keys in the selected shows. Load wide title rows and their
	// facts after the per-show window has been applied.
	query := "WITH ranked AS (SELECT t.key, ROW_NUMBER() OVER (" +
		"PARTITION BY t.show_key ORDER BY t.released_ts DESC,t.key ASC) AS ordinal" + scope + ") " +
		"SELECT " + prefixedCols("t") + " FROM ranked r JOIN catalog_titles t ON t.key=r.key" +
		" WHERE r.ordinal<=? ORDER BY t.show_key,t.released_ts DESC,t.key ASC"
	items, err := c.queryTitles(ctx, query, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	if err := c.applyAirAddedTimes(ctx, items, asOf); err != nil {
		return nil, err
	}
	for _, item := range items {
		page := out[item.ShowKey]
		page.Items = append(page.Items, item)
		out[item.ShowKey] = page
	}
	return out, nil
}
