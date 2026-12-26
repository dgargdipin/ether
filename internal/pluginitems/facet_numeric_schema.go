package pluginitems

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"modernc.org/sqlite"
)

// Keys preserve numeric ordering over the entire int64 and finite float64
// domains. Both engines store keys as signed integers, including for floats.
func facetFloatKey(n float64) int64 {
	if n == 0 {
		return 0
	}
	key := int64(math.Float64bits(n))
	if key < 0 {
		key ^= math.MaxInt64
	}
	return key
}

func facetKeyFloat(key int64) float64 {
	if key < 0 {
		key ^= math.MaxInt64
	}
	return math.Float64frombits(uint64(key))
}

// Version 60 was deployed on staging only. Keep its slot so a direct
// upgrade from a release never builds the old rank and prefix tables.
const numericFacetMigrationVersion = 61

func numericFacetSchema(pg bool) (tables, indexes string) {
	collation, position := "BINARY", "instr"
	memberStorage, countStorage := " WITHOUT ROWID", " WITHOUT ROWID"
	if pg {
		collation, position = `"C"`, "strpos"
		memberStorage, countStorage = "", ""
	}
	// One exact membership per item and bucket. The primary key doubles
	// as the maintenance index. Both read indexes preserve artwork order.
	tables = fmt.Sprintf(`
CREATE TABLE plugin_facet_number_member (
	library_id BIGINT NOT NULL, level TEXT NOT NULL, kind TEXT NOT NULL,
	field TEXT NOT NULL, bucket BIGINT NOT NULL, item_ref TEXT COLLATE %[1]s NOT NULL,
	released BIGINT NOT NULL, added_at BIGINT NOT NULL, year BIGINT NOT NULL, search_label TEXT NOT NULL,
	PRIMARY KEY (item_ref, field, kind, bucket)
)%[3]s;
CREATE TABLE plugin_facet_number_count (
	library_id BIGINT NOT NULL, level TEXT NOT NULL, kind TEXT NOT NULL,
	field TEXT NOT NULL, bucket BIGINT NOT NULL, cnt BIGINT NOT NULL, search_label TEXT NOT NULL,
	search_a TEXT COLLATE %[1]s GENERATED ALWAYS AS (
		CASE WHEN kind NOT IN ('int','float') THEN ''
			WHEN %[2]s(search_label,'.')=0 THEN ltrim(search_label,'-')
			ELSE ltrim(substr(search_label,1,%[2]s(search_label,'.')-1),'-') END
	) STORED,
	search_b TEXT COLLATE %[1]s GENERATED ALWAYS AS (
		CASE WHEN kind IN ('int','float') AND %[2]s(search_label,'.')>0 THEN substr(search_label,%[2]s(search_label,'.')+1)
			ELSE '' END
	) STORED,
	PRIMARY KEY (library_id, level, kind, field, bucket)
)%[4]s;
`, collation, position, memberStorage, countStorage)
	indexes = `
CREATE INDEX plugin_facet_number_newest ON plugin_facet_number_member
	(library_id, level, kind, field, bucket, released DESC, added_at DESC, year DESC, item_ref) WHERE kind<>'release-second';
CREATE INDEX plugin_facet_number_probe ON plugin_facet_number_member
	(library_id, level, kind, field, released DESC, added_at DESC, year DESC, item_ref, bucket) WHERE kind<>'release-second';
CREATE INDEX plugin_facet_number_by_count ON plugin_facet_number_count
	(library_id, level, kind, field, cnt DESC, bucket);
CREATE INDEX plugin_facet_number_word_a ON plugin_facet_number_count
	(library_id, level, kind, field, search_a, bucket, cnt) WHERE search_a<>'';
CREATE INDEX plugin_facet_number_word_b ON plugin_facet_number_count
	(library_id, level, kind, field, search_b, bucket, cnt) WHERE search_b<>'';
`
	return tables, indexes
}

const numericFacetMemberInsert = `INSERT INTO plugin_facet_number_member
	(library_id,level,kind,field,bucket,item_ref,released,added_at,year,search_label) `

const numericFacetCountInsert = `INSERT INTO plugin_facet_number_count
	(library_id,level,kind,field,bucket,cnt,search_label) `

func facetDateYear(pg bool, expr string) string {
	if pg {
		return "CAST(EXTRACT(YEAR FROM to_timestamp(" + expr + ") AT TIME ZONE 'UTC') AS BIGINT)"
	}
	return "CAST(strftime('%Y', " + expr + ", 'unixepoch') AS BIGINT)"
}

func validFacetDate(expr string) string {
	return expr + " BETWEEN -30610224000 AND 253402300799 AND " + expr + " <> 0"
}

// Narrow the source to the changed item or field before projecting it. A
// declaration disambiguates zeroes, dates, durations, and empty text values.
func numericFieldSource(pg bool, where string, kinds ...string) string {
	values := "CROSS JOIN json_each(k.decl,'$.fields') d"
	key, kind := "json_extract(d.value,'$.key')", "json_extract(d.value,'$.type')"
	if pg {
		values = "CROSS JOIN LATERAL jsonb_array_elements(CAST(k.decl AS jsonb)->'fields') d(value)"
		key, kind = "d.value->>'key'", "d.value->>'type'"
	}
	decls := ""
	join := "JOIN plugin_kinds k ON k.plugin_id=i.plugin_id AND k.kind_key=i.kind_key " + values +
		" WHERE " + key + "=f.field AND f.v_text='' AND (" + where + ")"
	from := "plugin_item_fields f JOIN plugin_items i ON i.item_ref=f.item_ref " + join
	if where == "TRUE" {
		// Decode each library declaration once during a database-wide
		// backfill. Row triggers look up one item's declaration.
		decls = "decls AS MATERIALIZED (SELECT k.plugin_id,k.kind_key," + key + " AS field," + kind +
			" AS kind FROM plugin_kinds k " + values + " WHERE " + kind + " IN ('int','float','date','duration')), "
		kind = "d.kind"
		from = `plugin_item_fields f JOIN plugin_items i ON i.item_ref=f.item_ref
	JOIN decls d ON d.plugin_id=i.plugin_id AND d.kind_key=i.kind_key AND d.field=f.field WHERE f.v_text=''`
	}
	if len(kinds) > 0 {
		from += " AND " + kind + " IN ('" + strings.Join(kinds, "','") + "')"
	}
	return numericFieldProjection(pg, decls, from, kind)
}

func numericFieldProjection(pg bool, decls, from, kind string) string {
	year := "CASE WHEN " + validFacetDate("f.v_int") + " THEN " + facetDateYear(pg, "f.v_int") + " END"
	return "WITH " + decls + `fields AS (
	SELECT i.library_id,i.level,` + kind + ` AS kind,f.field,
		f.item_ref,i.released,i.added_at,i.year,f.v_int,f.v_real
	FROM ` + from + `
), facets AS (
	SELECT library_id,level,CASE WHEN facet.n=1 THEN 'date-decade' ELSE kind END AS kind,field,
		CASE kind WHEN 'int' THEN v_int
			WHEN 'float' THEN ether_facet_float_key(v_real)
			WHEN 'date' THEN CASE WHEN facet.n=1 THEN (date_year/10)*10 ELSE date_year END
			WHEN 'duration' THEN CASE WHEN v_int<600 THEN 0 WHEN v_int<1800 THEN 1
				WHEN v_int<3600 THEN 2 WHEN v_int<7200 THEN 3 ELSE 4 END
		END AS bucket,
		item_ref,released,added_at,year,
		CASE kind WHEN 'int' THEN CAST(v_int AS TEXT) WHEN 'float' THEN ether_facet_float_label(v_real) ELSE '' END AS search_label
	FROM (SELECT f.*,CASE WHEN kind='date' THEN ` + year + ` END AS date_year FROM fields f) AS dated
	CROSS JOIN (SELECT 0 AS n UNION ALL SELECT 1) facet
	WHERE (facet.n=0 OR kind='date') AND
		((kind='int' AND v_real=0) OR (kind='float' AND v_int=0) OR
		 (kind='date' AND date_year IS NOT NULL) OR (kind='duration' AND v_real=0 AND v_int>=0))
)
SELECT library_id,level,kind,field,bucket,item_ref,released,added_at,year,search_label FROM facets WHERE TRUE
ON CONFLICT(item_ref,field,kind,bucket) DO NOTHING`
}

// Only custom numeric fields search the stored label. Envelope ratings
// format their numeric keys on read, so the database need not spell them.
const numericEnvelopeSearchLabel = "''"

type numericItemBucket struct {
	kind, key, present string
}

func numericItemBuckets(pg bool) [5]numericItemBucket {
	return [...]numericItemBucket{
		{"year", "year", "year>0"},
		{"decade", "(year/10)*10", "year BETWEEN 1000 AND 9999"},
		{"rating", "ether_facet_float_key(rating)", "rating>0"},
		{"released", facetDateYear(pg, "released"), validFacetDate("released")},
		{"release-second", "released", "released<>0"},
	}
}

func numericItemSource(pg bool, where string) string {
	if pg && where == "TRUE" {
		return numericFacetPostgresItemSource("plugin_items i")
	}
	var arms []string
	for _, facet := range numericItemBuckets(pg) {
		arms = append(arms, "SELECT library_id,level,'"+facet.kind+"','',"+facet.key+
			",item_ref,released,added_at,year,"+numericEnvelopeSearchLabel+" FROM plugin_items WHERE "+where+" AND "+facet.present)
	}
	return strings.Join(arms, "\nUNION ALL\n")
}

// Envelope lookups without a level share the exact members. Keep a second
// count for these three legacy kinds, without copying the member indexes.
func numericCountScopes(row string) string {
	return "SELECT " + row + ".library_id," + row + ".level," + row + ".kind," + row + ".field," +
		row + ".bucket," + row + ".search_label UNION ALL SELECT " + row + ".library_id,'','all-'||" +
		row + ".kind," + row + ".field," + row + ".bucket," + row + ".search_label WHERE " +
		row + ".kind IN ('year','rating','release-second')"
}

func numericFacetMemberScopes(where string) string {
	return `SELECT library_id,level,kind,field,bucket,search_label FROM plugin_facet_number_member WHERE ` + where + `
	UNION ALL
	SELECT library_id,'','all-'||kind,field,bucket,search_label FROM plugin_facet_number_member
	WHERE kind IN ('year','rating','release-second') AND (` + where + ")"
}

type numericFacetPhase struct {
	name string
	sql  string
}

func numericFacetBackfillPhases(pg bool, where string) []numericFacetPhase {
	return []numericFacetPhase{
		{"numeric facet item values", numericFacetMemberInsert + numericItemSource(pg, where) + ";"},
		{"numeric facet custom fields", numericFacetMemberInsert + numericFieldSource(pg, strings.ReplaceAll(where, "library_id", "i.library_id")) + ";"},
		{"numeric facet exact counts", numericFacetCountInsert + `
WITH scopes(library_id,level,kind,field,bucket,search_label) AS (
	` + numericFacetMemberScopes(where) + `
)
SELECT library_id,level,kind,field,bucket,COUNT(*),MIN(search_label)
FROM scopes GROUP BY library_id,level,kind,field,bucket;
`},
		{"numeric facet page blocks", numericFacetBlockBackfill(where)},
	}
}

func numericFacetPhaseSQL(phases []numericFacetPhase) string {
	var ddl strings.Builder
	for _, phase := range phases {
		ddl.WriteString(phase.sql)
		ddl.WriteByte('\n')
	}
	return ddl.String()
}

func numericFacetMigration(dialect store.Dialect) []numericFacetPhase {
	pg := dialect == store.Postgres
	tables, indexes := numericFacetSchema(pg)
	prepare := dropStagingNumericFacets(pg) + numericFacetFunctions(pg) + tables + numericFacetBlocksSchema
	phases := []numericFacetPhase{{"numeric facet schema", prepare}}
	if pg {
		// An upgrade can reach here before autoanalyze has ever run on the
		// source tables, or after earlier migrations have changed them.
		phases = append(phases, numericFacetPhase{"numeric facet source statistics", pgItemBackfillStats})
	}
	phases = append(phases, numericFacetBackfillPhases(pg, "TRUE")...)
	phases = append(phases,
		numericFacetPhase{"numeric facet indexes", indexes},
		numericFacetPhase{"numeric facet triggers", numericFacetMemberTriggers(dialect, false) +
			numericFacetBlockTriggers(dialect, false) + numericFacetTriggers(pg, false)})
	if pg {
		phases = append(phases, numericFacetPhase{"numeric facet statistics",
			"ANALYZE plugin_facet_number_member; ANALYZE plugin_facet_number_count; ANALYZE plugin_facet_number_block;"})
	}
	return phases
}

func refillNumericFacets(ctx context.Context, tx *sql.Tx) error {
	if store.RestoreDialect(ctx) != store.Postgres {
		return backfillNumericFacets(ctx, tx, store.SQLite, "TRUE")
	}
	tables := []string{"plugin_facet_number_member", "plugin_facet_number_count", numericFacetBlockTable}
	statements := []string{"TRUNCATE " + strings.Join(tables, ",")}
	for _, phase := range numericFacetBackfillPhases(true, "TRUE") {
		statements = append(statements, phase.sql)
	}
	if hasTableTx(ctx, tx, store.Postgres, shelfNumberCountsTable) {
		tables = append(tables, shelfNumberCountsTable)
		statements = append(statements, "TRUNCATE "+shelfNumberCountsTable+";", shelfNumberCountBackfill)
	}
	return store.RebuildPostgresRestoreTables(ctx, tx, tables, statements...)
}

// BackfillFixtureNumericFacets builds the derived rows for a newly loaded
// fixture library. The fixture must suspend the numeric source insert
// triggers while loading that library.
func BackfillFixtureNumericFacets(ctx context.Context, tx *sql.Tx, libraryID core.LibraryID) error {
	return backfillNumericFacets(ctx, tx, store.SQLite, fmt.Sprintf("library_id=%d", libraryID))
}

// Take this lock before truncating facet tables or suspending restore triggers.
// The search upgrade takes it before locking any item rows, one batch at a time.
const postgresFacetRebuildLock = "plugin-numeric-facet-rebuild"

func backfillNumericFacets(ctx context.Context, tx *sql.Tx, dialect store.Dialect, where string) error {
	pg := dialect == store.Postgres
	if pg {
		// The search upgrade can also build a people index concurrently.
		// Avoid waiting for its table lock while it waits on older snapshots.
		if _, err := tx.ExecContext(ctx, "ANALYZE (SKIP_LOCKED) plugin_items,plugin_item_fields,plugin_kinds;"); err != nil {
			return err
		}
	}

	// Restore resumes triggers before calling hooks. The set-based backfill
	// already builds every derived row, so suspend just its insert triggers.
	ddl := dropNumericTrigger(pg, "plugin_facet_number_member_add", "plugin_facet_number_member") +
		dropNumericTrigger(pg, "plugin_facet_number_count_number_blocks_add", "plugin_facet_number_count")
	batch := hasTableTx(ctx, tx, dialect, numericFacetBatchTable)
	memberTriggers := numericFacetMemberTriggers(dialect, batch)
	if pg && hasTableTx(ctx, tx, dialect, numericFacetPendingTable) {
		memberTriggers = numericFacetPostgresMemberTriggers()
	}
	_, err := tx.ExecContext(ctx, ddl+numericFacetPhaseSQL(numericFacetBackfillPhases(pg, where))+memberTriggers+numericFacetBlockTriggers(dialect, batch))
	return err
}

func numericFacetDelta(row string, delta int) string {
	if delta < 0 {
		const match = "library_id=%[1]s.library_id AND level=%[2]s AND kind=%[3]s AND field=%[1]s.field AND bucket=%[1]s.bucket"
		remove := func(level, kind, extra string) string {
			key := fmt.Sprintf(match, row, level, kind) + extra
			return "UPDATE plugin_facet_number_count SET cnt=cnt-1 WHERE " + key + ";" +
				"DELETE FROM plugin_facet_number_count WHERE " + key + " AND cnt=0;"
		}
		return remove(row+".level", row+".kind", "") +
			remove("''", "'all-'||"+row+".kind", " AND "+row+".kind IN ('year','rating','release-second')")
	}
	return numericFacetCountInsert + `
WITH scopes(library_id,level,kind,field,bucket,search_label) AS (` + numericCountScopes(row) + `)
SELECT library_id,level,kind,field,bucket,1,search_label FROM scopes WHERE TRUE
ON CONFLICT(library_id,level,kind,field,bucket) DO UPDATE SET cnt=plugin_facet_number_count.cnt+1;
`
}

func numericFacetLockSQL(library string) string {
	return "pg_advisory_xact_lock(hashtextextended('ether:plugin-numeric-facets:'||(" + library + ")::text,0))"
}

func numericFacetMemberTriggers(dialect store.Dialect, batch bool) string {
	// The bulk path reads exact counts before applying its deltas and uses
	// the current block boundaries. Every PostgreSQL writer takes the same
	// library lock before changing either. SQLite serializes writers itself.
	lock := func(row string) string {
		if dialect == store.Postgres {
			return "PERFORM " + numericFacetLockSQL(row+".library_id") + ";"
		}
		return ""
	}
	const member = "plugin_facet_number_member"
	pg := dialect == store.Postgres
	addWhen, add := numericFacetBatchGuard(pg, batch, "", numericFacetPendingRef("NEW"), lock("NEW")+numericFacetDelta("NEW", 1))
	subtractWhen, subtract := numericFacetBatchGuard(pg, batch, "", numericFacetPendingRef("OLD"), lock("OLD")+numericFacetDelta("OLD", -1))
	return collectionDerivedTrigger(dialect, member, "INSERT", "add", addWhen, add) +
		collectionDerivedTrigger(dialect, member, "DELETE", "subtract", subtractWhen, subtract)
}

func numericFacetSourceTrigger(pg, batch bool, name, table, op, condition, body string) string {
	row := "NEW"
	if op == "DELETE" {
		row = "OLD"
	}
	condition, body = numericFacetBatchGuard(pg, batch, condition, numericFacetPendingRef(row), body)
	ddl := dropNumericTrigger(pg, name, table)
	when := ""
	if condition != "" {
		when = "WHEN (" + condition + ")"
	}
	if pg {
		return ddl + fmt.Sprintf(`CREATE OR REPLACE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN %s RETURN NULL; END; $$;
CREATE TRIGGER %s AFTER %s ON %s FOR EACH ROW %s EXECUTE FUNCTION %s();
`, name, body, name, op, table, when, name)
	}
	return ddl + fmt.Sprintf("CREATE TRIGGER %s AFTER %s ON %s %s BEGIN %s END;\n", name, op, table, when, body)
}

const numericFacetMoveColumns = "item_ref,library_id,level,plugin_id,kind_key"
const numericFacetOrderColumns = "added_at,released,year"
const numericFacetRemoveItemMembers = "DELETE FROM plugin_facet_number_member WHERE item_ref=OLD.item_ref"

func numericFacetItemOrderTrigger(pg, batch bool) string {
	moved := triggerColumnsChanged(pg, numericFacetMoveColumns)
	reordered := triggerColumnsChanged(pg, numericFacetOrderColumns)
	ratingChanged := triggerColumnsChanged(pg, "rating")
	return numericFacetSourceTrigger(pg, batch, "plugin_facet_number_item_update", "plugin_items",
		"UPDATE OF "+numericFacetOrderColumns, "("+reordered+") AND NOT ("+moved+")",
		numericFacetRemoveItemMembers+` AND field='' AND (
					(kind='year' AND OLD.year<>NEW.year) OR
					(kind='decade' AND (OLD.year/10<>NEW.year/10 OR NEW.year NOT BETWEEN 1000 AND 9999)) OR
					(kind IN ('released','release-second') AND OLD.released<>NEW.released) OR
					(kind='rating' AND `+ratingChanged+`));`+
			numericFacetMemberInsert+numericItemSource(pg, "item_ref=NEW.item_ref")+
			" ON CONFLICT(item_ref,field,kind,bucket) DO NOTHING;"+
			"UPDATE plugin_facet_number_member SET released=NEW.released,added_at=NEW.added_at,year=NEW.year"+
			" WHERE item_ref=NEW.item_ref AND kind<>'release-second' AND"+
			" (released<>NEW.released OR added_at<>NEW.added_at OR year<>NEW.year);")
}

func numericFacetTriggers(pg, batch bool, split ...bool) string {
	splitUpdates := len(split) > 0 && split[0]
	var ddl strings.Builder
	add := func(name, table, op, condition, body string) {
		ddl.WriteString(numericFacetSourceTrigger(pg, batch, name, table, op, condition, body))
	}
	const item = "plugin_items"
	const fields = "plugin_item_fields"
	const newItem = "item_ref=NEW.item_ref"
	const newFields = "f.item_ref=NEW.item_ref"
	add("plugin_facet_number_item_insert", item, "INSERT", "", numericFacetMemberInsert+numericItemSource(pg, newItem)+";"+
		numericFacetMemberInsert+numericFieldSource(pg, newFields)+";")
	add("plugin_facet_number_item_delete", item, "DELETE", "", numericFacetRemoveItemMembers+";")

	// Scope moves replace memberships. Edits within one scope only change
	// the counters for values that moved to another bucket.
	moved := triggerColumnsChanged(pg, numericFacetMoveColumns)
	reordered := triggerColumnsChanged(pg, numericFacetOrderColumns)
	ratingChanged := triggerColumnsChanged(pg, "rating")
	add("plugin_facet_number_item_move", item, "UPDATE OF "+numericFacetMoveColumns, moved,
		numericFacetRemoveItemMembers+";"+numericFacetMemberInsert+numericItemSource(pg, newItem)+";"+
			numericFacetMemberInsert+numericFieldSource(pg, newFields)+";")
	if splitUpdates {
		ddl.WriteString(dropNumericTrigger(false, "plugin_facet_number_item_update", item))
		ddl.WriteString(sqliteNumericItemUpdateTriggers(batch))
	} else {
		add("plugin_facet_number_item_rating", item, "UPDATE OF rating", ratingChanged+" AND NOT ("+moved+" OR "+reordered+")",
			numericFacetRemoveItemMembers+" AND field='' AND kind='rating';"+
				numericFacetMemberInsert+"SELECT library_id,level,'rating','',ether_facet_float_key(rating),item_ref,released,added_at,year,"+numericEnvelopeSearchLabel+
				" FROM plugin_items WHERE "+newItem+" AND rating>0;")
		ddl.WriteString(numericFacetItemOrderTrigger(pg, batch))
	}

	const removeField = numericFacetRemoveItemMembers + " AND field=OLD.field"
	removeNewField := strings.ReplaceAll(removeField, "OLD.", "NEW.")
	insertField := numericFacetMemberInsert + numericFieldSource(pg, newFields+" AND f.field=NEW.field") + ";"
	insertOldField := numericFacetMemberInsert + numericFieldSource(pg, "f.item_ref=OLD.item_ref AND f.field=OLD.field") + ";"
	add("plugin_facet_number_field_insert", fields, "INSERT", "NEW.v_text=''", removeNewField+";"+insertField)
	add("plugin_facet_number_field_delete", fields, "DELETE", "OLD.v_text=''", removeField+";"+insertOldField)
	const fieldMoveCols = "item_ref,field"
	const fieldValueCols = "v_text,v_int,v_real"
	const numericField = "(OLD.v_text='' OR NEW.v_text='')"
	fieldMoved := triggerColumnsChanged(pg, fieldMoveCols)
	fieldChanged := triggerColumnsChanged(pg, fieldValueCols)
	updateField := removeNewField + ";" + insertField
	if splitUpdates {
		ddl.WriteString(dropNumericTrigger(false, "plugin_facet_number_field_update", fields))
		exclude := "NOT (" + fieldMoved + ")"
		for _, col := range strings.Split(fieldValueCols, ",") {
			changed := triggerColumnsChanged(false, col)
			body := updateField
			if col == "v_real" {
				// Calendar keys depend only on the integer timestamp.
				body = removeNewField + " AND kind IN ('int','float','duration');" +
					numericFacetMemberInsert + numericFieldSource(false, newFields+" AND f.field=NEW.field", "int", "float", "duration") + ";"
			}
			add("plugin_facet_number_field_"+col, fields, "UPDATE OF "+col,
				numericField+" AND "+exclude+" AND ("+changed+")", body)
			// Multi-column edits rebuild the field once. Text and integer
			// changes take priority because they affect more projections.
			exclude += " AND NOT (" + changed + ")"
		}
	} else {
		add("plugin_facet_number_field_update", fields, "UPDATE OF "+fieldValueCols,
			numericField+" AND NOT ("+fieldMoved+") AND ("+fieldChanged+")", updateField)
	}
	add("plugin_facet_number_field_move", fields, "UPDATE OF "+fieldMoveCols,
		numericField+" AND ("+fieldMoved+")",
		removeField+";"+insertOldField+removeNewField+";"+insertField)
	return ddl.String()
}

func dropNumericTrigger(pg bool, name, table string) string {
	stmt := "DROP TRIGGER IF EXISTS " + name
	if pg {
		stmt += " ON " + table
	}
	return stmt + ";\n"
}

var obsoleteNumericFacetTables = []string{
	"plugin_facet_number_member", "plugin_facet_number_count", "plugin_facet_number_rank",
	"plugin_facet_number_search", "plugin_facet_number_prefix", "plugin_facet_number_shift",
}

func dropStagingNumericFacets(pg bool) string {
	var ddl strings.Builder
	if pg {
		ddl.WriteString("LOCK TABLE plugin_items, plugin_item_fields IN SHARE ROW EXCLUSIVE MODE;\n")
	}
	for _, name := range []string{"item_insert", "item_delete", "item_update", "field_insert", "field_delete", "field_update"} {
		table := "plugin_item_fields"
		if strings.HasPrefix(name, "item_") {
			table = "plugin_items"
		}
		ddl.WriteString(dropNumericTrigger(pg, "plugin_facet_number_"+name, table))
	}

	ddl.WriteString("DROP VIEW IF EXISTS plugin_facet_number_source;\n")
	for _, table := range obsoleteNumericFacetTables {
		fmt.Fprintf(&ddl, "DROP TABLE IF EXISTS %s;\n", table)
	}
	if pg {
		for _, name := range []string{"item_insert", "item_delete", "item_update", "field_insert", "field_delete", "field_update",
			"add", "subtract", "rank_add", "rank_change", "search_add", "search_change"} {
			fmt.Fprintf(&ddl, "DROP FUNCTION IF EXISTS plugin_facet_number_%s();\n", name)
		}
		ddl.WriteString("DROP FUNCTION IF EXISTS ether_facet_float_key(double precision);\n")
		ddl.WriteString("DROP FUNCTION IF EXISTS ether_facet_float_label(double precision);\n")
	}
	return ddl.String()
}

func numericFacetFunctions(pg bool) string {
	var ddl strings.Builder
	if pg {
		// Normalize minus zero before extracting the IEEE 754 bits.
		ddl.WriteString(`CREATE FUNCTION ether_facet_float_key(n double precision) RETURNS bigint
LANGUAGE SQL IMMUTABLE STRICT AS $$
	SELECT CASE WHEN n = 0 THEN 0 WHEN n < 0 THEN bits # 9223372036854775807 ELSE bits END
	FROM (SELECT ('x' || encode(float8send(n), 'hex'))::bit(64)::bigint AS bits) f
$$;
`)
		ddl.WriteString(`CREATE FUNCTION ether_facet_float_label(n double precision) RETURNS text
LANGUAGE SQL IMMUTABLE STRICT SET extra_float_digits=3 AS $$
	SELECT CASE WHEN n=0 THEN '0' WHEN strpos(decimal,'.')=0 THEN decimal
		ELSE rtrim(rtrim(decimal, '0'),'.') END
	FROM (SELECT CAST(CAST(CAST(n AS TEXT) AS NUMERIC) AS TEXT) AS decimal) f
$$;
`)
	}
	return ddl.String()
}

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("ether_facet_float_key", 1,
		func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			switch n := args[0].(type) {
			case float64:
				return facetFloatKey(n), nil
			case int64:
				return facetFloatKey(float64(n)), nil
			default:
				return nil, fmt.Errorf("unexpected facet number type %T", n)
			}
		})
	sqlite.MustRegisterDeterministicScalarFunction("ether_facet_float_label", 1,
		func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			switch n := args[0].(type) {
			case float64:
				if n == 0 {
					return "0", nil
				}
				return numericFacetLabel(n), nil
			case int64:
				return numericFacetLabel(n), nil
			default:
				return nil, fmt.Errorf("unexpected facet number type %T", n)
			}
		})

	store.Register("pluginitems", 60, "SELECT 1;")
	store.Register("pluginitems", numericFacetMigrationVersion, numericFacetPhaseSQL(numericFacetMigration(store.SQLite)))
	pgPhases := numericFacetMigration(store.Postgres)
	store.RegisterDialect("pluginitems", numericFacetMigrationVersion, store.Postgres, numericFacetPhaseSQL(pgPhases))
	store.RegisterPostgresApply("pluginitems", numericFacetMigrationVersion, func(ctx context.Context, tx *sql.Tx) error {
		// The PostgreSQL migrator shares one transaction across pending
		// versions. Restore its JIT setting before the next version runs.
		var jit string
		if err := tx.QueryRowContext(ctx, "SHOW jit").Scan(&jit); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "SET LOCAL jit=off"); err != nil {
			return err
		}
		task := fmt.Sprintf("pluginitems/%d", numericFacetMigrationVersion)
		store.WorkProgress(ctx, task, 0, len(pgPhases))
		for i, phase := range pgPhases {
			started := time.Now()
			if _, err := tx.ExecContext(ctx, phase.sql); err != nil {
				return fmt.Errorf("%s: %w", phase.name, err)
			}
			slog.InfoContext(ctx, "numeric facet migration phase", "phase", phase.name, "duration", time.Since(started))
			store.WorkProgress(ctx, task, i+1, len(pgPhases))
		}
		_, err := tx.ExecContext(ctx, "SELECT set_config('jit', ?, true)", jit)
		return err
	})
	// Older staging builds stored engine-formatted labels for ratings.
	// Normalize those rows and refresh the source triggers on both engines.
	const labelVersion = 65
	const clearEnvelopeLabels = `
UPDATE plugin_facet_number_member SET search_label='' WHERE kind='rating' AND search_label<>'';
UPDATE plugin_facet_number_count SET search_label='' WHERE kind IN ('rating','all-rating') AND search_label<>'';
`
	store.Register("pluginitems", labelVersion, numericFacetTriggers(false, true, true)+clearEnvelopeLabels)
	store.RegisterDialect("pluginitems", labelVersion, store.Postgres,
		"LOCK TABLE plugin_items, plugin_item_fields IN SHARE ROW EXCLUSIVE MODE;\n"+
			numericFacetTriggers(true, true)+clearEnvelopeLabels)

	for _, table := range obsoleteNumericFacetTables {
		store.RegisterLocalTable(table)
	}
	// Memberships, counts and paging blocks are derived from items and field
	// declarations. Rebuild them together with the target engine's keys.
	store.RegisterLocalTable("plugin_facet_number_member")
	store.RegisterLocalTable("plugin_facet_number_count")
	store.RegisterLocalTable(numericFacetBlockTable)
	store.RegisterRestore("plugin_facet_numbers", func(ctx context.Context, tx *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		// Held until the restore ends, across a PostgreSQL restore's steps.
		if err := store.LockRestoreKey(ctx, store.RestoreDialect(ctx), tx, postgresFacetRebuildLock); err != nil {
			return nil, err
		}
		return func(ctx context.Context, tx *sql.Tx) error {
			return refillNumericFacets(ctx, tx)
		}, nil
	}, "plugin_facet_number_member", "plugin_facet_number_count", numericFacetBlockTable,
		// The PostgreSQL queue is empty after commit. Replaying memberships to
		// populate these working tables would count the restored items twice.
		numericFacetPendingTable, numericFacetFlushTable, shelfNumberCountsTable)
}
