package catalog

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

func moviePopularityUnion(q core.BrowseQuery, filters []core.Filter) bool {
	if q.Sort != core.SortPopularity || !q.Desc || q.SortLastViewed || q.AfterKey != 0 ||
		len(q.SecondarySorts) != 0 || len(q.SortTerms) != 0 {
		return false
	}
	var broad, restricted bool
	for _, f := range filters {
		if f.Type != core.TypeMovie || f.IncludeKeys != nil {
			return false
		}
		if hasRestrictedCatalogueSources(f.CatalogueSources) {
			restricted = true
		} else {
			broad = true
		}
	}
	return broad && restricted
}

// moviePopularityRankPage reads live values from the popularity index. The
// catalogue rank lags a day behind them.
func (c *Catalog) moviePopularityRankPage(where string, values []any, prefix int) (string, []any) {
	// Keep the full admission predicate inside the ordered read. In
	// PostgreSQL an exposed library OR can choose a bitmap and sort before
	// LIMIT, even when a prefix of the live index supplies the page.
	from := " FROM catalog_titles t" + c.indexedBy(titlePopularIndex) +
		" WHERE t.type='movie' AND t.type IN ('movie','show') AND t.adult=0" +
		" AND CASE WHEN " + strings.TrimPrefix(where, " WHERE ") + " THEN TRUE ELSE FALSE END"
	var parts []string
	var args []any
	for _, op := range []string{">", "<", "="} {
		// Keep zero in its own range so missing popularity sorts last and
		// a long zero run never separates positive and negative reads.
		parts = append(parts, "SELECT * FROM (SELECT t.key AS rating_key, NULLIF(t.popularity,0) AS sort_value, t.sort_title"+
			from+" AND t.popularity"+op+"0 ORDER BY t.popularity DESC,t.key ASC LIMIT ?) p")
		args = append(append(args, values...), prefix)
	}
	return strings.Join(parts, " UNION ALL "), args
}
