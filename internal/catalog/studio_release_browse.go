package catalog

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// studioReleaseCandidates drives selective premiere-date listings from the studio
// membership index. Sorting the matches avoids walking the release index for
// every title in the library when few titles qualify.
func (c *Catalog) studioReleaseCandidates(ctx context.Context, q core.BrowseQuery) (string, []any) {
	f := q.Filter
	if !core.BoundedItemTotals(ctx) || q.Sort != core.SortReleased || q.AfterKey != 0 ||
		q.SortLastViewed || len(q.SortTerms) != 0 || f.MinRating <= 0 || f.MinRuntime <= 0 ||
		len(f.ContentRatings) == 0 || len(f.StudioFilters) != 0 || (f.Studio == "" && len(f.Studios) == 0) {
		return "", nil
	}
	names, args, ok := c.positiveStudioNames(f)
	if !ok {
		return "", nil
	}
	return " FROM (SELECT DISTINCT st.key FROM catalog_studios st WHERE st.studio IN (" + names +
		")) studio_matches", args
}

func (c *Catalog) browseStudioChildren(ctx context.Context, q core.BrowseQuery, source string, sourceArgs []any) (core.Page, error) {
	alias := "e"
	if q.Filter.Type == core.TypeSeason {
		alias = "s"
	}
	f := q.Filter
	// Match the child's own studio. The stored child predicates continue to
	// apply series membership and viewer policy, plus child score and runtime.
	f.Studio, f.Studios = "", nil
	officialRatings := f.ContentRatings
	f.ContentRatings = nil
	var where string
	var args []any
	var err error
	if alias == "s" {
		where, args, err = c.storedSeasonsWhere(ctx, f, false)
	} else {
		where, args, err = c.storedEpisodesWhere(ctx, f)
	}
	if err != nil {
		return core.Page{}, err
	}
	// Children inherit their series certification only when their own is absent.
	certification, certArgs := c.childVisibilityCondsOn(&core.Filter{ContentRatings: officialRatings},
		childCols{rating: alias + ".content_rating", rank: alias + ".content_rating_rank", collection: alias + ".collection_name", key: alias + ".key"})
	if alias == "s" {
		certification = append(certification, sqlBlockUncertifiedAdult(alias))
	}
	from := source + " CROSS JOIN catalog_titles " + alias + " CROSS JOIN catalog_titles t" +
		" WHERE studio_matches.key=" + alias + ".key AND t.key=" + alias + ".show_key AND " +
		where + " AND " + strings.Join(certification, " AND ")
	args = append(append(append([]any{}, sourceArgs...), args...), certArgs...)
	offset, limit := max(q.Offset, 0), q.Limit
	if limit <= 0 {
		limit = 50
	}
	total := 0
	exact := false
	if !q.NoTotal {
		total, err = countItemMatches(ctx, c.metadataReader(ctx), from, args)
		if err != nil {
			return core.Page{}, err
		}
		exact = total <= itemTotalCap
		if exact && offset >= total {
			return core.Page{Items: []core.Title{}, Total: total, TotalExact: true}, nil
		}
	}
	readLimit := limit
	if !q.NoTotal && !exact {
		readLimit++
	}
	order := storedChildOrder(alias, q) + browseKeyOrder(alias, q)
	items, err := c.queryPagedTitles(ctx, "SELECT "+prefixedCols(alias)+from+" ORDER BY "+order+" LIMIT ? OFFSET ?",
		append(args, readLimit, offset)...)
	if err != nil {
		return core.Page{}, err
	}
	if q.NoTotal {
		total = offset + len(items)
	} else if !exact {
		total = c.itemPageTotal(ctx, q.Filter.Type, total, offset, limit, len(items))
		exact = len(items) > 0 && len(items) <= limit
	}
	return core.Page{Items: items[:min(len(items), limit)], Total: total, TotalExact: exact}, nil
}
