package pluginitems

import "strings"

// The exact-field index is shared by all libraries. A locally rare value can
// still have a large posting list, so bound the index probe by its actual
// number of hits rather than trusting the library tally or PG estimates.
const textFacetProbeLimit = "513"

func (p browseQueryPlan) postgresTextFacetPage(cols, where string, whereArgs []any, order string, limit int) (string, []any) {
	driver := p.driver
	probes := make([]string, 0, len(driver.textValues))
	args := make([]any, 0, 2*len(driver.textValues)+2*(len(whereArgs)+len(driver.existsArgs))+2)
	for _, value := range driver.textValues {
		// Equality on the first two index keys allows item_ref order and LIMIT
		// to be served by plugin_item_fields_exact. Check the full text under
		// the item-ref probe below, so hash collisions cannot admit an item.
		probes = append(probes, `(SELECT f.item_ref FROM plugin_item_fields f
	WHERE f.field = ? AND md5(f.v_text) = md5(?)
	ORDER BY f.item_ref LIMIT `+textFacetProbeLimit+`)`)
		args = append(args, driver.textField, value)
	}

	predicate := where + driver.existsSQL
	args = append(args, whereArgs...)
	args = append(args, driver.existsArgs...)
	args = append(args, limit)
	args = append(args, whereArgs...)
	args = append(args, driver.existsArgs...)
	args = append(args, limit)

	// The extra hit switches strategies before deduplication or item joins.
	// The two uncorrelated guards let PG skip the inactive branch entirely.
	return `WITH _hits AS MATERIALIZED (
	SELECT item_ref FROM (` + strings.Join(probes, " UNION ALL ") + `) hits LIMIT ` + textFacetProbeLimit + `
), _fits AS (
	SELECT COUNT(*) < ` + textFacetProbeLimit + ` AS in_budget FROM _hits
), _refs AS (
	SELECT DISTINCT item_ref FROM _hits WHERE (SELECT in_budget FROM _fits)
)
SELECT * FROM (
	(SELECT ` + cols + `
	FROM _refs r CROSS JOIN LATERAL (
		SELECT ` + cols + ` FROM plugin_items i
		WHERE i.item_ref = r.item_ref AND ` + predicate + ` LIMIT 1
	) i ORDER BY ` + order + ` LIMIT ?)
	UNION ALL
	(SELECT ` + cols + ` FROM plugin_items i
	WHERE (SELECT NOT in_budget FROM _fits) AND ` + predicate + `
	ORDER BY ` + order + ` LIMIT ?)
) i ORDER BY ` + order, args
}
