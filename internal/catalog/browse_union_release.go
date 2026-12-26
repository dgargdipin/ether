package catalog

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

func planTitleUnionRelease(q core.BrowseQuery, plan *titleUnionPlan, scopes []titleUnionCountScope, filters []core.Filter, countIndex string) {
	for _, scope := range scopes {
		f := scope.filter
		if (f.Type != core.TypeMovie && f.Type != core.TypeShow) || f.IncludeKeys != nil {
			return
		}
	}
	// The mixed catalogue route has both broad release rules and owned
	// membership. Leave other scopes on their existing access paths.
	var mixed bool
	var ranks []titleUnionSource
	var countParts []string
	var countArgs []any
	for _, typ := range []core.MediaType{core.TypeMovie, core.TypeShow} {
		var predicates []string
		var args []any
		var broad, restricted bool
		for _, scope := range scopes {
			if scope.filter.Type != typ {
				continue
			}
			predicates = append(predicates, "("+scope.where+")")
			args = append(args, scope.args...)
			if hasRestrictedCatalogueSources(scope.filter.CatalogueSources) {
				restricted = true
			} else {
				broad = true
			}
		}
		if len(predicates) == 0 {
			continue
		}
		predicate := "(" + strings.Join(predicates, " OR ") + ")"
		if broad && restricted {
			mixed = true
			// Evaluate the unchanged admission arms per candidate. An
			// exposed OR can build broad bitmaps before LIMIT sees a row.
			predicate = "CASE WHEN " + predicate + " THEN TRUE ELSE FALSE END"
		}
		bounds, args, _ := sharedTitleUnionBounds("", args, filters)
		from := " FROM catalog_titles t WHERE t.type='" + string(typ) + "' AND t.adult=0 AND " + predicate + bounds
		// released_ts is NOT NULL. The zero flag puts missing dates last
		// while matching the existing release page index for this type.
		orderQuery := core.BrowseQuery{Sort: q.Sort, Desc: q.Desc, Filter: core.Filter{Type: typ}}
		_, order := plexReleasePageOrder(orderQuery)
		ranks = append(ranks, titleUnionSource{
			TitleBrowseRank: core.TitleBrowseRank{
				SQL:  "SELECT t.key AS rating_key, " + core.ReleaseDateSQL("t.released_ts") + " AS sort_value, t.sort_title" + from,
				Args: args,
			},
			order: " ORDER BY " + order + browseKeyOrder("t", orderQuery),
		})
		countParts = append(countParts, "SELECT 1 FROM (SELECT 1"+from+" LIMIT ?) type_matches")
		countArgs = append(countArgs, args...)
		countArgs = append(countArgs, itemTotalCap+1)
	}
	if !mixed {
		return
	}
	// Each type reads the union of its own predicates, so overlapping
	// libraries cannot admit the same title twice. Keep the native-wide cap.
	plan.nativeRanks = ranks
	if countIndex == "" {
		plan.boundedNativeCountSQL = "SELECT COUNT(*) FROM (" + strings.Join(countParts, " UNION ALL ") + " LIMIT ?) matches"
		plan.boundedNativeCountArgs = append(countArgs, itemTotalCap+1)
	}
}
