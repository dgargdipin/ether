package pluginitems

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

const numericFacetSQLiteReleaseRepairVersion = 69

func init() {
	store.Register("pluginitems", numericFacetSQLiteReleaseRepairVersion, "SELECT 1;")
	// Match each release-second member to its source by item_ref and only
	// write stale metadata. The bucket and scope still have the same counts.
	store.RegisterDialect("pluginitems", numericFacetSQLiteReleaseRepairVersion, store.SQLite,
		sqliteNumericItemUpdateTriggers(true)+`
UPDATE plugin_facet_number_member AS m SET added_at=i.added_at,year=i.year
FROM plugin_items AS i
WHERE m.kind='release-second' AND m.item_ref=i.item_ref
	AND (m.added_at IS NOT i.added_at OR m.year IS NOT i.year);
`)
}

func sqliteNumericItemUpdateTriggers(batch bool) string {
	var ddl strings.Builder
	moved := triggerColumnsChanged(false, numericFacetMoveColumns)
	for _, change := range sqliteNumericItemUpdates() {
		ddl.WriteString(numericFacetSourceTrigger(false, batch, "plugin_facet_number_item_"+change.column,
			"plugin_items", "UPDATE OF "+change.column,
			triggerColumnsChanged(false, change.column)+" AND NOT ("+moved+")", change.body))
	}
	return ddl.String()
}

// Each direct SQLite UPDATE compiles only the affected facet mutations. A
// combined UPDATE runs the independent projections against the same NEW row.
func sqliteNumericItemUpdates() []struct{ column, body string } {
	const member = "plugin_facet_number_member"
	const remove = "DELETE FROM " + member + " WHERE item_ref=OLD.item_ref AND field='' AND "
	refreshOrder := func(column string) string {
		return "UPDATE " + member + " SET " + column + "=NEW." + column +
			" WHERE item_ref=NEW.item_ref AND " + column + " IS NOT NEW." + column + ";"
	}
	selectValue := func(kind, value, present string) string {
		return "SELECT NEW.library_id,NEW.level,'" + kind + "',''," + value +
			",NEW.item_ref,NEW.released,NEW.added_at,NEW.year," + numericEnvelopeSearchLabel + " WHERE " + present
	}
	oldReleaseYear := "CASE WHEN " + validFacetDate("OLD.released") + " THEN " + facetDateYear(false, "OLD.released") + " END"
	newReleaseYear := "CASE WHEN " + validFacetDate("NEW.released") + " THEN " + facetDateYear(false, "NEW.released") + " END"
	releaseYearChanged := "(" + oldReleaseYear + ") IS NOT (" + newReleaseYear + ")"
	const decadeChanged = "(OLD.year/10 IS NOT NEW.year/10 OR OLD.year NOT BETWEEN 1000 AND 9999 OR NEW.year NOT BETWEEN 1000 AND 9999)"
	return []struct{ column, body string }{
		{"year", remove + "(kind='year' OR (kind='decade' AND " + decadeChanged + "));" +
			numericFacetMemberInsert + selectValue("year", "NEW.year", "NEW.year>0") + " UNION ALL " +
			selectValue("decade", "(NEW.year/10)*10", "NEW.year BETWEEN 1000 AND 9999 AND "+decadeChanged) + ";" + refreshOrder("year")},
		{"released", remove + "(kind='release-second' OR (kind='released' AND " + releaseYearChanged + "));" +
			numericFacetMemberInsert + selectValue("release-second", "NEW.released", "NEW.released<>0") + " UNION ALL " +
			selectValue("released", newReleaseYear, validFacetDate("NEW.released")+" AND "+releaseYearChanged) + ";" + refreshOrder("released")},
		{"rating", remove + "kind='rating';" +
			numericFacetMemberInsert + selectValue("rating", "ether_facet_float_key(NEW.rating)", "NEW.rating>0") + ";"},
		{"added_at", refreshOrder("added_at")},
	}
}
