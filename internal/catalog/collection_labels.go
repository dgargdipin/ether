package catalog

import (
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/sharefilter"
	"github.com/braedonsaunders/ether/internal/store"
)

func (c *Catalog) hasLiveCollectionLabels(f core.Filter) bool {
	return (len(f.IncludeCollectionNames) > 0 || len(f.ExcludeCollectionNames) > 0 ||
		(f.ChildVisibility != nil && (len(f.ChildVisibility.IncludeCollectionNames) > 0 || len(f.ChildVisibility.ExcludeCollectionNames) > 0)))
}

// postgresLabelledMovieRankPage finds the eligible title keys before visiting
// the rank table. A sparse share can otherwise walk the entire rank index
// and make a random catalogue lookup for every movie to fill even page one.
// Collection names on the title have no matching index, so consider every
// eligible name in one pass, alongside the live tag and owner collection
// grants. Only matching keys seek into the current rank copy.
func (c *Catalog) postgresLabelledMovieRankPage(f core.Filter, cfg config.Catalog, where string, args []any) (string, []any) {
	allow := sharefilter.PostgresBrowseLabelSQL(f.IncludeCollectionNames, false, c.ownerCollectionLabels)
	ctes, joins := allow.CTEs, allow.Joins
	cteArgs := allow.CTEArgs
	where += " AND " + allow.Predicate
	args = append(args, allow.PredicateArgs...)
	if len(f.ExcludeCollectionNames) > 0 {
		deny := sharefilter.PostgresBrowseLabelSQL(f.ExcludeCollectionNames, true, c.ownerCollectionLabels)
		ctes += ", " + deny.CTEs
		cteArgs = append(cteArgs, deny.CTEArgs...)
		joins += deny.Joins
		where += " AND " + deny.Predicate
		args = append(args, deny.PredicateArgs...)
	}
	// Keep the rank-copy guards and its stored order from rankKeysQuery.
	rankGuard := " AND browsable=1"
	if cfg.ShowUpcomingMovies && f.RuleVisibility == "" || localLibrarySource(f) != "" {
		rankGuard = ""
	}
	query := `WITH ` + ctes + `, page AS (
		SELECT candidate.key AS page_key, r.page_rank AS page_rk
		FROM (SELECT t.key FROM catalog_titles t` + joins + ` WHERE ` + where + ` OFFSET 0) candidate
		CROSS JOIN LATERAL (SELECT CAST(rk AS DOUBLE PRECISION) AS page_rank FROM catalog_rank
			WHERE key=candidate.key AND type='movie' AND adult=0` + rankGuard + ` OFFSET 0) r
		ORDER BY r.page_rank ASC, candidate.key ASC LIMIT ? OFFSET ?
	)
	SELECT ` + prefixedCols("t") + ` FROM page p JOIN catalog_titles t ON t.key=p.page_key
	ORDER BY p.page_rk ASC, p.page_key ASC`
	return query, append(cteArgs, args...)
}

func (c *Catalog) collectionLabelConds(f core.Filter, name, keySQL string, tagKeys ...string) ([]string, []any) {
	var conds []string
	var args []any
	for _, part := range []struct {
		labels []string
		deny   bool
	}{{f.IncludeCollectionNames, false}, {f.ExcludeCollectionNames, true}} {
		if len(part.labels) > 0 {
			predicate, bind := sharefilter.CollectionLabelPredicateSQL(store.DialectOf(c.db), name, keySQL, part.labels, part.deny, tagKeys...)
			conds = append(conds, predicate)
			args = append(args, bind...)
		}
	}
	return conds, args
}
