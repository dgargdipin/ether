package catalog

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// AllowsLocalTitleRanks reports whether catalogue rules can use the complete
// admitted local membership ordered by the persisted title key.
func (c *Catalog) AllowsLocalTitleRanks(f core.Filter, viewer int64) bool {
	return localLibrarySource(f) != "" &&
		c.libraryViewerPolicy(f, viewer, false).Passive() &&
		c.libraryViewerPolicy(f, viewer, true).Passive()
}

// CachedAdmittedLocalTitles hydrates catalogue keys already selected by local
// membership and policy. A matched file supplies release admission; cached
// titles still go through the adult and season checks.
func (c *Catalog) CachedAdmittedLocalTitles(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	return c.cachedProjectedTitles(ctx, keys, c.visibleLocalTitle)
}

// LocalLibraryTitles checks local membership and browse policy for a set of
// keys, then hydrates the admitted keys from title snapshots.
func (c *Catalog) LocalLibraryTitles(ctx context.Context, f core.Filter, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	if len(keys) == 0 || localLibrarySource(f) == "" {
		return map[core.RatingKey]core.Title{}, nil
	}
	f.IncludeKeys = keys
	matched, err := c.matchTitleKeys(ctx, c.metadataReader(ctx), f)
	if err != nil {
		return nil, err
	}
	admitted := make([]core.RatingKey, 0, len(matched))
	for key := range matched {
		admitted = append(admitted, key)
	}
	return c.CachedAdmittedLocalTitles(ctx, admitted)
}

// LocalSearchMemberships finds local matches in the bounded title search
// window. The caller must apply each library's viewer policy before exposing
// the titles. Membership probes use the key-first partial index from localmedia.
func (c *Catalog) LocalSearchMemberships(ctx context.Context, query string, sources []string, limit int) (map[string]map[core.RatingKey]float64, error) {
	if len(sources) == 0 || limit <= 0 {
		return nil, nil
	}
	sq := parseSearchQuery(query)
	var keys []core.RatingKey
	var scores map[core.RatingKey]float64
	if c.searchIndex(ctx, !noReadWait(ctx)) != nil {
		keys, scores, _ = c.searchKeys(sq, true, true, max(limit*3, 30), true)
	} else {
		// The normal cold-search fallback is shared across all libraries.
		items, err := c.searchLiteral(ctx, query, "'movie','show'", 0, limit*2, true, true, true, false, nil, false)
		if err != nil {
			return nil, err
		}
		scores = make(map[core.RatingKey]float64, len(items))
		for i := range items {
			keys = append(keys, items[i].Key)
			scores[items[i].Key] = scoreSearchText(sq, &items[i])
		}
	}
	out := make(map[string]map[core.RatingKey]float64)
	for batch := range store.Chunks(keys, 200) {
		args := make([]any, 0, len(batch)+len(sources))
		for _, key := range batch {
			args = append(args, key)
		}
		for _, source := range sources {
			args = append(args, source)
		}
		rows, err := c.db.QueryContext(ctx, `SELECT key, source_id FROM libraries_catalogue_members
			WHERE key IN (`+placeholders(len(batch))+`) AND source_id LIKE 'local:%'
			AND source_id IN (`+placeholders(len(sources))+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var key core.RatingKey
			var source string
			if err := rows.Scan(&key, &source); err != nil {
				rows.Close()
				return nil, err
			}
			if out[source] == nil {
				out[source] = make(map[core.RatingKey]float64)
			}
			out[source][key] = scores[key]
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
