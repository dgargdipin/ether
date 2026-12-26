package catalog

import (
	"context"
	"strconv"

	"github.com/braedonsaunders/ether/internal/core"
)

// YearFacets returns distinct year or decade labels in descending order.
func (c *Catalog) YearFacets(ctx context.Context, f core.Filter, facet string) ([]core.FacetValue, error) {
	f = c.viewerPaging(ctx, f)
	where, args, err := c.browseWhere(ctx, f)
	if err != nil {
		return nil, err
	}
	if values, ok, err := c.facetFromTally(ctx, f, facet, where, args); err != nil || ok {
		for i := range values {
			values[i].Title = values[i].Key
			if facet == "decade" {
				values[i].Title += "s"
			}
		}
		return values, err
	}

	hint := ""
	if f.Type == core.TypeMovie || f.Type == core.TypeShow {
		hint = c.indexedBy(plexClientCoverName("year", true))
	}
	// Seek the next qualifying year past the previous year. The year index
	// can skip all remaining titles from a year once one passes the filter.
	// Year/decade directories only need the existence of a matching title.
	source := "SELECT t.year FROM catalog_titles t" + hint + " WHERE (" + where + ") AND t.year>0"
	const first = " ORDER BY t.year DESC LIMIT 1"
	query := "WITH RECURSIVE years(year) AS (SELECT (" + source + first + ")" +
		" UNION ALL SELECT (" + source + " AND t.year<years.year" + first + ") FROM years WHERE years.year IS NOT NULL)" +
		" SELECT year FROM years WHERE year IS NOT NULL ORDER BY year DESC"
	bindings := append(append([]any(nil), args...), args...)
	rows, err := c.db.QueryContext(ctx, query, bindings...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.FacetValue
	last := 0
	for rows.Next() {
		var year int
		if err := rows.Scan(&year); err != nil {
			return nil, err
		}
		if facet == "decade" {
			year = year / 10 * 10
		}
		if len(out) > 0 && year == last {
			continue
		}
		last = year
		label := strconv.Itoa(year)
		title := label
		if facet == "decade" {
			title += "s"
		}
		out = append(out, core.FacetValue{Key: label, Title: title})
	}
	return out, rows.Err()
}
