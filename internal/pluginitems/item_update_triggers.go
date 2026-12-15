package pluginitems

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

// UPDATE OF tests the columns named in the statement. The WHEN predicate
// separately tests the stored values before maintenance touches derived rows.
func triggerColumnsChanged(pg bool, columns string) string {
	operator := " IS NOT "
	if pg {
		operator = " IS DISTINCT FROM "
	}
	comparisons := strings.Split(columns, ",")
	for i, column := range comparisons {
		column = strings.TrimSpace(column)
		comparisons[i] = "OLD." + column + operator + "NEW." + column
	}
	return strings.Join(comparisons, " OR ")
}

const numericFacetGuardMigrationVersion = 63
const collectionMissingRankRepairVersion = 66

func init() {
	const columns = collectionItemSortColumns + ",rating_level"
	changed := triggerColumnsChanged(false, columns)
	store.Register("pluginitems", numericFacetGuardMigrationVersion, "SELECT 1;")
	store.RegisterDialect("pluginitems", numericFacetGuardMigrationVersion, store.SQLite,
		numericFacetTriggers(false, true)+`
DROP TRIGGER IF EXISTS plugin_collection_item_update;
CREATE TRIGGER plugin_collection_item_update AFTER UPDATE OF `+columns+` ON plugin_items
WHEN CASE WHEN (`+changed+`) THEN
	EXISTS(SELECT 1 FROM plugin_collection_items WHERE source_ref=OLD.item_ref)
	ELSE 0 END
BEGIN `+collectionEntryTallySubtract+updateCollectionEntry+collectionEntryTallyAdd+` END;
DROP TRIGGER IF EXISTS plugin_playlist_order_update;
CREATE TRIGGER plugin_playlist_order_update AFTER UPDATE OF `+columns+` ON plugin_items
WHEN `+changed+`
BEGIN `+updatePlaylistOrder+` END;
`)
}

// This SQLite-only migration narrows the update programs that are compiled
// into a single-column write and its downstream projection updates.
func init() {
	const version = 64
	store.Register("pluginitems", version, "SELECT 1;")
	store.RegisterDialect("pluginitems", version, store.SQLite,
		numericFacetTriggers(false, true, true)+sqliteCollectionItemUpdates()+
			sqliteCollectionFieldUpdates()+sqliteCollectionTermUpdates()+collectionFacetSchema(store.SQLite, true, true)+
			collectionRankSchema(store.SQLite, true, true, true))

	// Repair keys left by the old split triggers, including picks whose
	// previous title was too long to index. The rank row triggers maintain
	// the buckets and viewer counts for each deleted or inserted key.
	store.Register("pluginitems", collectionMissingRankRepairVersion, "SELECT 1;")
	store.RegisterDialect("pluginitems", collectionMissingRankRepairVersion, store.SQLite,
		sqliteCollectionFieldUpdates()+collectionRankSchema(store.SQLite, true, true, true)+`
DELETE FROM plugin_collection_rank_rows
WHERE ordering GLOB 'missing:*' AND v_text IS NOT (
	SELECT r.sort_title FROM plugin_collection_items r
	WHERE r.collection_id=plugin_collection_rank_rows.collection_id
		AND r.item_ref=plugin_collection_rank_rows.item_ref AND r.live=1
);
`+collectionRankMissing(store.SQLite, "SELECT * FROM plugin_collection_items WHERE live=1", "", true))
}

func sqliteCollectionItemUpdates() string {
	const scopeCols = "library_id,level,parent_ref"
	const picked = "EXISTS(SELECT 1 FROM plugin_collection_items WHERE source_ref=OLD.item_ref)"
	scopeChanged := triggerColumnsChanged(false, scopeCols)
	const scoreBand = "CASE WHEN NEW.rating<CAST(NEW.rating AS INTEGER) THEN CAST(NEW.rating AS INTEGER)-1 ELSE CAST(NEW.rating AS INTEGER) END"
	scopeUpdate := strings.Replace(updateCollectionEntry, "rating=NEW.rating,", "rating=NEW.rating,score_band="+scoreBand+",", 1)
	var ddl strings.Builder
	ddl.WriteString(collectionDerivedTrigger(store.SQLite, "plugin_items", "UPDATE OF "+scopeCols,
		"collection_scope_update", "CASE WHEN ("+scopeChanged+") THEN "+picked+" ELSE 0 END",
		collectionEntryTallySubtract+scopeUpdate+collectionEntryTallyAdd))
	ddl.WriteString("DROP TRIGGER IF EXISTS plugin_collection_item_update;\nDROP TRIGGER IF EXISTS plugin_playlist_order_update;\n")
	ddl.WriteString(collectionDerivedTrigger(store.SQLite, "plugin_collection_items", "UPDATE OF rating", "score_update",
		"OLD.rating IS NOT NEW.rating AND NEW.score_band IS NOT ("+scoreBand+")",
		"UPDATE plugin_collection_items SET score_band="+scoreBand+" WHERE collection_id=NEW.collection_id AND item_ref=NEW.item_ref;"))
	for _, column := range strings.Split(collectionItemSortColumns+",rating_level", ",") {
		column = strings.TrimSpace(column)
		if strings.Contains(","+scopeCols+",", ","+column+",") {
			continue
		}
		changed := triggerColumnsChanged(false, column)
		ddl.WriteString(collectionDerivedTrigger(store.SQLite, "plugin_items", "UPDATE OF "+column,
			"playlist_"+column+"_update", changed,
			"UPDATE plugin_playlist_order SET "+column+"=NEW."+column+" WHERE member_ref=NEW.item_ref;"))
		when := changed + " AND NOT (" + scopeChanged + ")"
		where := "source_ref=NEW.item_ref"
		if column == "sort_title" || column == "idx" {
			where += " AND part_key=0"
		}
		assignment := column + "=NEW." + column
		if column == "rating" {
			// The rank trigger must see the new score band in the same
			// row version as the new rating.
			assignment += ",score_band=" + scoreBand
		}
		ddl.WriteString(collectionDerivedTrigger(store.SQLite, "plugin_items", "UPDATE OF "+column,
			"collection_"+column+"_update", "CASE WHEN ("+when+") THEN "+picked+" ELSE 0 END",
			"UPDATE plugin_collection_items SET "+assignment+" WHERE "+where+";"))
	}
	return ddl.String()
}

func sqliteCollectionFieldUpdates() string {
	const fieldTable = "plugin_item_fields"
	const keyColumns = "item_ref,field,v_text,v_int"
	keyChanged := triggerColumnsChanged(false, keyColumns)
	return "DROP TRIGGER IF EXISTS plugin_collection_field_update;\n" +
		collectionDerivedTrigger(store.SQLite, fieldTable, "UPDATE OF "+keyColumns, "collection_numeric_key_update",
			"(OLD.v_text='' OR NEW.v_text='') AND ("+keyChanged+")",
			collectionFieldDelete+collectionFieldInsert) +
		collectionDerivedTrigger(store.SQLite, fieldTable, "UPDATE OF v_real", "collection_numeric_real_update",
			"NEW.v_text='' AND OLD.v_real IS NOT NEW.v_real AND NOT ("+keyChanged+")",
			collectionFieldInsert)
}

func sqliteCollectionTermUpdates() string {
	var ddl strings.Builder
	ddl.WriteString("DROP TRIGGER IF EXISTS plugin_collection_term_sort_on_update;\n")
	for _, col := range []string{"added_at", "released", "year", "rating", "idx"} {
		ddl.WriteString(collectionDerivedTrigger(store.SQLite, "plugin_collection_items", "UPDATE OF "+col,
			"term_sort_"+col+"_update", triggerColumnsChanged(false, col),
			"UPDATE plugin_collection_terms SET "+col+"=NEW."+col+
				" WHERE source_ref=NEW.source_ref AND collection_id=NEW.collection_id AND item_ref=NEW.item_ref;"))
	}
	return ddl.String()
}
