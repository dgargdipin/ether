package catalog

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func (c *Catalog) usePostgresPlexRecentMovies(ctx context.Context, q core.BrowseQuery) bool {
	f := q.Filter
	return core.PlexHomeRecentlyAdded(ctx) && store.DialectOf(c.db) == store.Postgres &&
		f.Type == core.TypeMovie && f.KnownAddedDate && len(f.IncludeCollectionNames) > 0 &&
		f.IncludeKeys == nil && f.CollectionMembers == 0 && len(f.CatalogueSources) == 0 &&
		!f.LocalOnly && !f.LocalFileAdded && f.Studio == "" && len(f.Studios) == 0 &&
		!q.NoTotal && !core.BoundedItemTotals(ctx) && q.Sort == core.SortAdded && q.Desc &&
		q.AfterKey == 0 && !q.SortLastViewed && len(q.SecondarySorts) == 0 && len(q.SortTerms) == 0 &&
		!q.ListDisplayFacts && !q.ListPolicyFacts && q.ListRows == nil && core.RankingCandidatesFrom(ctx) == nil
}

// Each statement matches the live labels before probing the rest of the
// viewer's policy. The count and page use the same membership, and the page
// reads full title rows only after sorting and applying the requested window.
func (c *Catalog) postgresPlexRecentMovies(ctx context.Context, f core.Filter, cfg config.Catalog, nowTS int64, offset, limit int) (core.Page, error) {
	cte, bind := c.postgresReleasedMovieKeys(f.IncludeCollectionNames)
	// Preserve the deny checks, Plex rating overlay and the full browse policy
	// on each candidate. Grant keys can include titles of other media types.
	f.IncludeCollectionNames = nil
	conditions, args, err := c.browseConditions(ctx, f, false, browseAllTiers, cfg, nowTS, false, false, nil)
	if err != nil {
		return core.Page{}, err
	}
	from := ` FROM recent_labelled candidate
		CROSS JOIN LATERAL (SELECT t.key,t.released_ts FROM catalog_titles t
			WHERE t.key=candidate.key AND ` + strings.Join(conditions, " AND ") + ` OFFSET 0) visible`
	bind = append(bind, args...)

	page := core.Page{Items: []core.Title{}, TotalExact: true}
	if err := store.ScanRead(ctx, c.sqliteCatalogueReader(ctx), cte+" SELECT COUNT(*)"+from, bind, &page.Total); err != nil {
		return core.Page{}, err
	}
	if offset >= page.Total {
		return page, nil
	}

	query := cte + `, recent_page AS (
		SELECT visible.key,visible.released_ts` + from + `
		ORDER BY visible.released_ts DESC, visible.key ASC LIMIT ? OFFSET ?
	)
	SELECT ` + prefixedCols("t") + ` FROM recent_page p
	CROSS JOIN LATERAL (SELECT * FROM catalog_titles WHERE key=p.key OFFSET 0) t
	ORDER BY p.released_ts DESC, p.key ASC`
	items, err := c.queryPagedTitles(ctx, query, append(bind, limit, offset)...)
	if err != nil {
		return core.Page{}, err
	}
	if err := c.applyBrowseAddedTimes(ctx, items, c.now()); err != nil {
		return core.Page{}, err
	}
	if items != nil {
		page.Items = items
	}
	return page, nil
}
