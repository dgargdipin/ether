package catalog

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// MediaBrowserFacetFilter reads movie rating facets for live label shares on
// SQLite by grouping the admitted keys from the same scope as browse pages.
func (c *Catalog) MediaBrowserFacetFilter(ctx context.Context, f core.Filter, facet string) ([]core.FacetValue, error) {
	if facet != "contentRating" || store.DialectOf(c.db) != store.SQLite || f.Type != core.TypeMovie ||
		len(f.IncludeCollectionNames) != 1 || core.IndexedFacetReads(ctx) || f.IncludeKeys != nil ||
		c.browseIndexHint(f) != "" {
		return c.FacetFilter(ctx, f, facet)
	}
	if strings.TrimSpace(f.IncludeCollectionNames[0]) == "" {
		return c.FacetFilter(ctx, f, facet)
	}
	filter := c.viewerPaging(ctx, f)
	read := func(ctx context.Context) ([]core.FacetValue, error) {
		return c.readLabelledMovieRatings(ctx, filter)
	}
	if store.CatalogueRead(ctx) {
		return read(ctx)
	}
	key := browseCountRead{c.facetCacheKey(filter, facet), c.writeGen.Load(), c.minuteBucket()}
	values, err := c.facetReads.Do(ctx, key, read)
	return slices.Clone(values), err
}

func (c *Catalog) readLabelledMovieRatings(ctx context.Context, f core.Filter) ([]core.FacetValue, error) {
	filter := f
	filter.IncludeCollectionNames, filter.ExcludeCollectionNames = nil, nil
	now := c.now().Unix()
	conds, args, err := c.browseConditions(ctx, filter, false, browseAllTiers, c.config(), now, false, false, nil)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(conds, browsableTitlePredicate) || !slices.Contains(conds, "t.adult=0") {
		// This call is already inside the facet read for this key.
		return c.countFacet(ctx, f, "contentRating")
	}

	scope := c.sqliteMovieLabelScope(f, strings.Join(conds, " AND "), args, now)
	query := scope.with + " SELECT t.content_rating, COUNT(*), MIN(t.content_rating_rank)" +
		scope.from + scope.where + " AND t.content_rating<>'' GROUP BY t.content_rating"
	db := c.metadataReader(ctx)
	rows, err := readSQLiteMovieLabels(query, func(query string) (*store.ReadRows, error) {
		return store.QueryRead(ctx, db, query, scope.args...)
	})
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type rankedRating struct {
		value core.FacetValue
		rank  int
	}
	var ratings []rankedRating
	for rows.Next() {
		var r rankedRating
		if err := rows.Scan(&r.value.Key, &r.value.Count, &r.rank); err != nil {
			return nil, err
		}
		r.value.Title = r.value.Key
		ratings = append(ratings, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Sort the grouped values in the same order as the generic count.
	slices.SortFunc(ratings, func(a, b rankedRating) int {
		if n := cmp.Compare(a.rank, b.rank); n != 0 {
			return n
		}
		return strings.Compare(a.value.Key, b.value.Key)
	})
	out := make([]core.FacetValue, 0, len(ratings))
	for _, r := range ratings {
		out = append(out, r.value)
	}
	return out, nil
}
