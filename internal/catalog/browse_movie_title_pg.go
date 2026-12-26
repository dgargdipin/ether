package catalog

import (
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func (c *Catalog) usePostgresMovieTitlePage(q core.BrowseQuery, conditions []string, clientPage bool) bool {
	f := q.Filter
	return clientPage && store.DialectOf(c.db) == store.Postgres &&
		f.Type == core.TypeMovie && q.Sort == core.SortTitle && !q.Desc && len(q.SecondarySorts) == 0 && q.AfterKey == 0 &&
		!f.LocalOnly && f.CollectionMembers == 0 && len(f.CatalogueSources) == 0 && f.IncludeKeys == nil &&
		f.Studio == "" && len(f.Studios) == 0 && len(f.StudioFilters) == 0 &&
		slices.Contains(conditions, browsableTitlePredicate) && slices.Contains(conditions, "t.adult=0")
}

func (c *Catalog) postgresMovieTitlePage(conditions []string) string {
	conditions = slices.Clone(conditions)
	// Keep adult in the index order (titleBrowseIndex) using single-value
	// range bounds. The generic sort_title index cannot provide this order
	// across all media.
	conditions[slices.Index(conditions, "t.adult=0")] = "t.adult BETWEEN 0 AND 0"
	if i := slices.Index(conditions, manualLibraryPredicate); i >= 0 {
		// Both manual columns are non-null. Only overrides need to be looked up,
		// and the sparse manual index can answer the probe for ordinary rows.
		conditions[i] = `NOT EXISTS (SELECT 1 FROM catalog_titles mt WHERE mt.key=t.key
			AND mt.manual_type<>'' AND mt.manual_library<>? LIMIT 1 OFFSET 0)`
	}
	where := strings.Join(conditions, " AND ")
	// Keep an unwatched test attached to the title being visited. Pulling it
	// up into an anti-join can make PostgreSQL scan and sort the whole library.
	unwatched, _ := c.watchedPredicateSQL("t", 0, core.TypeMovie, 0, false)
	where = strings.ReplaceAll(where, unwatched, strings.TrimSuffix(unwatched, ")")+" LIMIT 1 OFFSET 0)")
	return `WITH movie_page AS (
		SELECT t.key,t.sort_title FROM catalog_titles t WHERE ` + where + `
		ORDER BY t.adult ASC,t.sort_title ASC,t.key ASC LIMIT ? OFFSET ?
	)
	SELECT ` + prefixedCols("t") + ` FROM movie_page p
	CROSS JOIN LATERAL (SELECT * FROM catalog_titles WHERE key=p.key OFFSET 0) t
	ORDER BY p.sort_title ASC,p.key ASC`
}
