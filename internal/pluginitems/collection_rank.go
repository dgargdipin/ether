package pluginitems

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
	"modernc.org/sqlite"
)

const collectionRankBucketSize = 128
const collectionRankGroup = "collection_id,library_id,scope,ordering"
const collectionRankGroupWhere = "collection_id=? AND library_id=? AND scope=? AND ordering=?"

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("collection_rank_integer", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		n, _ := args[0].(int64)
		return fmt.Sprintf("%016x", uint64(n)^(1<<63)), nil
	})
	sqlite.MustRegisterDeterministicScalarFunction("collection_rank_float", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		var v float64
		switch n := args[0].(type) {
		case int64:
			v = float64(n)
		case float64:
			v = n
		}
		if v == 0 {
			v = 0
		}
		bits := math.Float64bits(v)
		if bits>>63 != 0 {
			bits = ^bits
		} else {
			bits ^= 1 << 63
		}
		return fmt.Sprintf("%016x", bits), nil
	})
	store.Register("pluginitems", 47, "SELECT 1;")
	for _, dialect := range []store.Dialect{store.SQLite, store.Postgres} {
		apply := func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, collectionRankSchema(dialect)); err != nil {
				return err
			}
			return seedCollectionRanks(ctx, tx, dialect)
		}
		if dialect == store.SQLite {
			store.RegisterSQLiteApply("pluginitems", 47, apply)
		} else {
			store.RegisterPostgresApply("pluginitems", 47, apply)
		}
	}
	store.RegisterLocalTable("plugin_collection_rank_rows")
	store.RegisterLocalTable("plugin_collection_rank_buckets")
	store.RegisterLocalTable("plugin_collection_rank_builds")
	store.RegisterRestore("plugin_collection_rank", func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			d := store.RestoreDialect(ctx)
			clear := "DELETE FROM plugin_collection_rank_rows; DELETE FROM plugin_collection_rank_buckets;"
			if d == store.Postgres {
				clear = "TRUNCATE plugin_collection_rank_rows, plugin_collection_rank_buckets, " + collectionAdmission
			}
			if _, err := tx.ExecContext(ctx, clear); err != nil {
				return err
			}
			return seedCollectionRanks(ctx, tx, d, true)
		}, nil
	}, "plugin_collection_rank_rows", "plugin_collection_rank_buckets", collectionAdmission)
}

func collectionRankMatch(table, row string) string {
	var cols []string
	for _, c := range strings.Split(collectionRankGroup, ",") {
		cols = append(cols, table+"."+c+"="+row+"."+c)
	}
	return strings.Join(cols, " AND ")
}

func collectionRankSchema(dialect store.Dialect, projected ...bool) string {
	admission := len(projected) > 0 && projected[0]
	trackOrder := len(projected) > 1 && projected[1]
	splitUpdates := len(projected) > 2 && projected[2]
	collation := "BINARY"
	var fn string
	if dialect == store.Postgres {
		collation = `"C"`
		fn = `CREATE OR REPLACE FUNCTION collection_rank_integer(n bigint) RETURNS text LANGUAGE sql IMMUTABLE AS
 $$ SELECT lpad(to_hex(n # '-9223372036854775808'::bigint),16,'0') $$;
 CREATE OR REPLACE FUNCTION collection_rank_float(n double precision) RETURNS text LANGUAGE sql IMMUTABLE AS
 $$ SELECT lpad(to_hex(CASE WHEN bits<0 THEN ~bits ELSE bits # '-9223372036854775808'::bigint END),16,'0')
 FROM (SELECT ('x'||encode(float8send(CASE WHEN n=0 THEN 0::double precision ELSE n END),'hex'))::bit(64)::bigint bits) b $$;`
	}
	ddl := fn + fmt.Sprintf(`
CREATE TABLE IF NOT EXISTS plugin_collection_rank_rows(
 collection_id BIGINT NOT NULL, library_id BIGINT NOT NULL, scope TEXT NOT NULL, ordering TEXT NOT NULL,
 sort_key TEXT COLLATE %[1]s NOT NULL,item_ref TEXT NOT NULL,v_text TEXT NOT NULL,v_int BIGINT NOT NULL,v_real DOUBLE PRECISION NOT NULL,
 PRIMARY KEY(collection_id,library_id,scope,ordering,sort_key)
);
CREATE INDEX IF NOT EXISTS plugin_collection_rank_member ON plugin_collection_rank_rows(collection_id,item_ref,ordering);
CREATE TABLE IF NOT EXISTS plugin_collection_rank_buckets(
 collection_id BIGINT NOT NULL, library_id BIGINT NOT NULL, scope TEXT NOT NULL, ordering TEXT NOT NULL,
 prefix TEXT COLLATE %[1]s NOT NULL,parent TEXT COLLATE %[1]s NOT NULL,total BIGINT NOT NULL,split INTEGER NOT NULL,
 PRIMARY KEY(collection_id,library_id,scope,ordering,prefix)
);
CREATE INDEX IF NOT EXISTS plugin_collection_rank_children ON plugin_collection_rank_buckets(collection_id,library_id,scope,ordering,parent,prefix);
CREATE INDEX IF NOT EXISTS plugin_collection_rank_empty ON plugin_collection_rank_buckets(collection_id,library_id,scope,ordering) WHERE total=0;
CREATE TABLE IF NOT EXISTS plugin_collection_rank_builds(collection_id BIGINT PRIMARY KEY);
`, collation)
	lock := func(row string) string {
		if dialect != store.Postgres {
			return ""
		}
		return fmt.Sprintf(`INSERT INTO plugin_collection_rank_buckets VALUES (%[1]s.collection_id,%[1]s.library_id,%[1]s.scope,%[1]s.ordering,'','~',0,0)
 ON CONFLICT DO NOTHING;
 UPDATE plugin_collection_rank_buckets SET total=total WHERE %[2]s AND prefix='';`, row, collectionRankMatch("plugin_collection_rank_buckets", row))
	}
	path := func(row string) string {
		return fmt.Sprintf(`WITH RECURSIVE path(prefix,parent) AS (
 SELECT CAST('' AS TEXT),CAST('~' AS TEXT)
 UNION ALL SELECT substr(%[1]s.sort_key,1,length(path.prefix)+1),path.prefix
 FROM path JOIN plugin_collection_rank_buckets b ON %[2]s AND b.prefix=path.prefix AND b.split=1)`, row, collectionRankMatch("b", row))
	}
	add := lock("NEW") + `INSERT INTO plugin_collection_rank_buckets ` + path("NEW") + `
 SELECT NEW.collection_id,NEW.library_id,NEW.scope,NEW.ordering,prefix,parent,1,0 FROM path WHERE TRUE
 ON CONFLICT(` + collectionRankGroup + `,prefix) DO UPDATE SET total=plugin_collection_rank_buckets.total+1;`
	remove := lock("OLD") + `UPDATE plugin_collection_rank_buckets SET total=total-1 WHERE ` + collectionRankMatch("plugin_collection_rank_buckets", "OLD") + `
 AND prefix IN (` + path("OLD") + ` SELECT prefix FROM path);
 DELETE FROM plugin_collection_rank_buckets WHERE ` + collectionRankMatch("plugin_collection_rank_buckets", "OLD") + ` AND total=0;`
	split := fmt.Sprintf(`INSERT INTO plugin_collection_rank_buckets
 WITH RECURSIVE keys AS MATERIALIZED (
  SELECT r.sort_key FROM plugin_collection_rank_rows r WHERE %[1]s AND r.sort_key>=NEW.prefix AND r.sort_key<NEW.prefix||'~'
 ), ends AS (
  SELECT MIN(sort_key) first,MAX(sort_key) last FROM keys
 ), shared(depth) AS (
  SELECT length(NEW.prefix) UNION ALL SELECT depth+1 FROM shared CROSS JOIN ends
  WHERE substr(first,depth+1,1)=substr(last,depth+1,1) AND depth<length(first)
 ), split_at AS (SELECT MAX(depth) depth FROM shared), children AS (
  SELECT substr(sort_key,1,depth+1) prefix,substr(sort_key,1,depth) parent,COUNT(*) total
  FROM keys CROSS JOIN split_at GROUP BY substr(sort_key,1,depth+1),substr(sort_key,1,depth)
  UNION ALL SELECT substr(first,1,shared.depth),substr(first,1,shared.depth-1),NEW.total
  FROM shared CROSS JOIN ends WHERE shared.depth>length(NEW.prefix)
 )
 SELECT NEW.collection_id,NEW.library_id,NEW.scope,NEW.ordering,prefix,parent,total,CASE WHEN total>%[2]d THEN 1 ELSE 0 END FROM children;
 UPDATE plugin_collection_rank_buckets SET split=1 WHERE %[3]s AND prefix=NEW.prefix;`, collectionRankMatch("r", "NEW"), collectionRankBucketSize, collectionRankMatch("plugin_collection_rank_buckets", "NEW"))
	if admission {
		add = rankRowAdmission(dialect, "NEW", 1, lock("NEW")) + add
		remove = rankRowAdmission(dialect, "OLD", -1, lock("OLD")) + remove +
			" DELETE FROM " + collectionAdmission + " WHERE total=0 AND " + collectionRankMatch(collectionAdmission, "OLD") + ";"
		split += rankSplitAdmission()
	}
	// Remove rows before changing their indexed key; the counting triggers
	// use the same key for insert, delete, and rebuild.
	const removeItemRanks = `DELETE FROM plugin_collection_rank_rows WHERE collection_id=OLD.collection_id AND item_ref=OLD.item_ref`
	const removeItem = removeItemRanks + ";"
	const newItem = `SELECT * FROM plugin_collection_items WHERE collection_id=NEW.collection_id AND item_ref=NEW.item_ref`
	const oldFieldItem = `SELECT * FROM plugin_collection_items WHERE collection_id=OLD.collection_id AND item_ref=OLD.item_ref`
	addMissingRanks := collectionRankMissing(dialect, newItem, "", admission)
	addItem := collectionRankEntries(dialect, newItem, admission, trackOrder) + addMissingRanks
	addNumeric := collectionRankNumeric(dialect, `SELECT * FROM plugin_collection_fields WHERE collection_id=NEW.collection_id AND item_ref=NEW.item_ref AND field=NEW.field`, admission)
	removeNumeric := `DELETE FROM plugin_collection_rank_rows WHERE collection_id=OLD.collection_id AND item_ref=OLD.item_ref AND ordering='field:'||OLD.field;`
	removeMissing := `DELETE FROM plugin_collection_rank_rows WHERE collection_id=NEW.collection_id AND item_ref=NEW.item_ref AND ordering='missing:'||NEW.field;`
	addMissing := collectionRankMissing(dialect, oldFieldItem, " AND sort.value='field:'||OLD.field", admission)
	readdNumeric := collectionRankNumeric(dialect, `SELECT * FROM plugin_collection_fields WHERE collection_id=NEW.collection_id AND item_ref=NEW.item_ref`, admission)
	rankChange := collectionRankAdmissionChanged(admission)
	if trackOrder {
		rankChange += " OR OLD.track_order<>NEW.track_order"
	}
	rankUpdateEvent := "UPDATE"
	rankUpdateWhen := `OLD.live<>NEW.live OR (NEW.live=1 AND (OLD.library_id<>NEW.library_id OR OLD.level<>NEW.level OR OLD.parent_ref<>NEW.parent_ref OR OLD.sort_title<>NEW.sort_title OR OLD.added_at<>NEW.added_at OR OLD.released<>NEW.released OR OLD.year<>NEW.year OR OLD.rating<>NEW.rating OR OLD.idx<>NEW.idx` + rankChange + `))`
	if splitUpdates {
		rebuildColumns := "live,library_id,level,parent_ref,rating"
		if admission {
			rebuildColumns += ",rating_level,score_band"
		}
		rankUpdateEvent = "UPDATE OF " + rebuildColumns
		rebuild := triggerColumnsChanged(false, rebuildColumns)
		rankUpdateWhen = "OLD.live IS NOT NEW.live OR (NEW.live=1 AND (" + rebuild + "))"
		for _, order := range collectionRankOrders(trackOrder) {
			if order == "rating" {
				// Rating also changes the score band on every ordering.
				continue
			}
			change := "NEW.live=1 AND (" + triggerColumnsChanged(false, order) + ") AND NOT (" + rebuild + ")"
			body := removeItemRanks + " AND ordering='" + order + "';" + collectionRankEntriesForOrders(dialect, newItem, admission, []string{order})
			if order == "sort_title" {
				// Missing numeric values sort by title. Present values use
				// the numeric value and item ref, so their keys stay valid.
				body += removeItemRanks + " AND ordering GLOB 'missing:*';" + addMissingRanks
			}
			ddl += collectionIncrementalTrigger(dialect, "plugin_collection_items", "UPDATE OF "+order,
				"rank_change_"+order, change, body)
		}
	}

	for _, t := range []struct{ table, event, name, when, body string }{
		{"plugin_collection_rank_rows", "INSERT", "bucket_add", "", add},
		{"plugin_collection_rank_rows", "DELETE", "bucket_remove", "", remove},
		{"plugin_collection_rank_buckets", "UPDATE OF total", "split", fmt.Sprintf("NEW.total>%d AND NEW.split=0", collectionRankBucketSize), split},
		{"plugin_collection_items", "INSERT", "rank_add", "NEW.live=1", addItem + readdNumeric},
		{"plugin_collection_items", "DELETE", "rank_remove", "OLD.live=1", removeItem},
		{"plugin_collection_items", rankUpdateEvent, "rank_change", rankUpdateWhen, removeItem + addItem + readdNumeric},
		{"plugin_collection_fields", "INSERT", "rank_add", "", removeMissing + addNumeric},
		{"plugin_collection_fields", "DELETE", "rank_remove", "", removeNumeric + addMissing},
		{"plugin_collection_fields", "UPDATE", "rank_change", "OLD.field<>NEW.field OR OLD.library_id<>NEW.library_id OR OLD.v_int<>NEW.v_int OR OLD.v_real<>NEW.v_real", removeNumeric + addMissing + removeMissing + addNumeric},
	} {
		body := t.body
		if dialect == store.Postgres {
			body = strings.ReplaceAll(body, "CAST('' AS TEXT)", `CAST('' AS TEXT) COLLATE "C"`)
			body = strings.ReplaceAll(body, "CAST('~' AS TEXT)", `CAST('~' AS TEXT) COLLATE "C"`)
		}
		if t.table == "plugin_collection_rank_buckets" {
			ddl += collectionDerivedTrigger(dialect, t.table, t.event, t.name, t.when, body)
		} else {
			ddl += collectionIncrementalTrigger(dialect, t.table, t.event, t.name, t.when, body)
		}
	}
	return ddl
}

func collectionRankText(dialect store.Dialect, field string) string {
	if dialect == store.Postgres {
		return "encode(convert_to(" + field + ",'UTF8'),'hex')"
	}
	return "lower(hex(" + field + "))"
}

const collectionRankRowCols = collectionRankGroup + ",sort_key,item_ref,v_text,v_int,v_real"

func collectionRankAdmissionChanged(admission bool) string {
	if admission {
		return " OR OLD.rating_level<>NEW.rating_level"
	}
	return ""
}

func collectionRankOrders(trackOrder bool) []string {
	orders := []string{"sort_title", "added_at", "released", "year", "rating", "idx"}
	if trackOrder {
		orders = append(orders, "track_order")
	}
	return orders
}

func collectionRankEntries(dialect store.Dialect, seed string, admission, trackOrder bool) string {
	return collectionRankEntriesForOrders(dialect, seed, admission, collectionRankOrders(trackOrder))
}

func collectionRankEntriesForOrders(dialect store.Dialect, seed string, admission bool, orders []string) string {
	cols, rating, join := collectionRankRowCols, "", ""
	if admission {
		cols += "," + rankRating
		rating, join = collectionRankRatingCols("r"), collectionRankRatingJoin("r")
	}
	var statements []string
	for _, ord := range orders {
		text, integer, real, key := "''", "0", "0", ""
		switch ord {
		case "sort_title", "track_order":
			text = "r." + ord
			key = collectionRankText(dialect, text)
		case "rating":
			real = "r." + ord
			key = "collection_rank_float(" + real + ")"
		default:
			integer = "r." + ord
			key = "collection_rank_integer(" + integer + ")"
		}
		statements = append(statements, `SELECT r.collection_id,r.library_id,`+
			`CASE s.n WHEN 1 THEN 'level:'||r.level WHEN 2 THEN 'root' ELSE '' END,'`+ord+`',`+key+
			`||'!'||`+collectionRankText(dialect, "r.item_ref")+`,r.item_ref,`+text+","+integer+","+real+rating+
			` FROM source r`+join+` CROSS JOIN (SELECT 0 n UNION ALL SELECT 1 UNION ALL SELECT 2) s WHERE r.live=1 AND (s.n<>2 OR r.parent_ref='')`)
	}
	return "INSERT INTO plugin_collection_rank_rows(" + cols + ") WITH source AS (" + seed + "), rank_keys(" + cols + ") AS (" +
		strings.Join(statements, " UNION ALL ") + ") SELECT * FROM rank_keys WHERE length(sort_key)<=2200 ON CONFLICT DO NOTHING;"
}

func collectionRankNumeric(dialect store.Dialect, seed string, admission bool) string {
	cols, rating, join := collectionRankRowCols, "", ""
	if admission {
		cols += "," + rankRating
		rating, join = collectionRankRatingCols("r"), collectionRankRatingJoin("r")
	}
	// Each kind declares a numeric field's type once. Floats and integers
	// retain their distinct ordering and integer precision.
	fields := `JOIN json_each(k.decl,'$.fields') d ON json_extract(d.value,'$.key')=f.field
 JOIN json_each(k.decl,'$.browse.sorts') ds ON ds.value='field:'||f.field`
	floatType := `json_extract(d.value,'$.type')='float'`
	if dialect == store.Postgres {
		fields = `JOIN LATERAL jsonb_array_elements(CAST(k.decl AS jsonb)->'fields') d(value) ON d.value->>'key'=f.field
 JOIN LATERAL jsonb_array_elements_text(CAST(k.decl AS jsonb)->'browse'->'sorts') ds(value) ON ds.value='field:'||f.field`
		floatType = `d.value->>'type'='float'`
	}
	return `INSERT INTO plugin_collection_rank_rows(` + cols + `) WITH source AS (` + seed + `)
 SELECT f.collection_id,f.library_id,CASE s.n WHEN 1 THEN 'level:'||r.level WHEN 2 THEN 'root' ELSE '' END,'field:'||f.field,
 (CASE WHEN ` + floatType + ` THEN collection_rank_float(f.v_real) ELSE collection_rank_integer(f.v_int) END)||'!'||` + collectionRankText(dialect, "f.item_ref") + `,
 f.item_ref,'',f.v_int,f.v_real` + rating + `
 FROM source f JOIN plugin_collection_items r ON r.collection_id=f.collection_id AND r.item_ref=f.item_ref` + join + `
 JOIN plugin_kinds k ON k.library_id=f.library_id ` + fields + `
 CROSS JOIN (SELECT 0 n UNION ALL SELECT 1 UNION ALL SELECT 2) s WHERE r.live=1 AND (s.n<>2 OR r.parent_ref='')
 ON CONFLICT DO NOTHING;`
}

func collectionRankMissing(dialect store.Dialect, seed, predicate string, admission bool) string {
	cols, rating, join := collectionRankRowCols, "", ""
	if admission {
		cols += "," + rankRating
		rating, join = collectionRankRatingCols("r"), collectionRankRatingJoin("r")
	}
	sorts := `CROSS JOIN json_each(k.decl,'$.browse.sorts') sort`
	if dialect == store.Postgres {
		sorts = `CROSS JOIN LATERAL jsonb_array_elements_text(CAST(k.decl AS jsonb)->'browse'->'sorts') sort(value)`
	}
	return `INSERT INTO plugin_collection_rank_rows(` + cols + `) WITH source AS (` + seed + `)
 SELECT r.collection_id,r.library_id,CASE s.n WHEN 1 THEN 'level:'||r.level WHEN 2 THEN 'root' ELSE '' END,'missing:'||substr(sort.value,7),
 ` + collectionRankText(dialect, "r.sort_title") + `||'!'||` + collectionRankText(dialect, "r.item_ref") + `,r.item_ref,r.sort_title,0,0` + rating + `
 FROM source r` + join + ` JOIN plugin_kinds k ON k.library_id=r.library_id ` + sorts + `
 CROSS JOIN (SELECT 0 n UNION ALL SELECT 1 UNION ALL SELECT 2) s
 WHERE r.live=1 AND (s.n<>2 OR r.parent_ref='') AND substr(sort.value,1,6)='field:'
 AND length(` + collectionRankText(dialect, "r.sort_title") + `)+length(` + collectionRankText(dialect, "r.item_ref") + `)+1<=2200
 AND NOT EXISTS(SELECT 1 FROM plugin_collection_fields f WHERE f.collection_id=r.collection_id AND f.item_ref=r.item_ref AND f.field=substr(sort.value,7))` + predicate + `
 ON CONFLICT DO NOTHING;`
}

func seedCollectionRanks(ctx context.Context, tx *sql.Tx, dialect store.Dialect, projected ...bool) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO plugin_collection_rank_builds SELECT DISTINCT collection_id FROM plugin_collection_items WHERE TRUE ON CONFLICT DO NOTHING`); err != nil {
		return err
	}
	admission := len(projected) > 0 && projected[0]
	if dialect == store.Postgres {
		tables := []string{"plugin_collection_items", "plugin_collection_fields", "plugin_collection_rank_builds", "plugin_kinds", "plugin_items", "plugin_item_fields"}
		if admission {
			tables = append(tables, "state_watch")
		}
		if err := analyzePostgresBackfill(ctx, tx, tables...); err != nil {
			return err
		}
	}
	return rebuildCollectionRankBuckets(ctx, tx, dialect, 0, admission)
}

func collectionRankScopeFor(q BrowseQuery) string {
	if len(q.Levels) > 1 || q.ParentRef != "" {
		// The all-level rank is usable when these levels cover the complete
		// collection. Compare bucket totals with the scoped tally below.
		return ""
	}
	if len(q.Levels) == 1 {
		return "level:" + strings.TrimSpace(q.Levels[0])
	}
	if level := strings.TrimSpace(q.Level); level != "" {
		return "level:" + level
	}
	if !q.AnyLevel {
		return "root"
	}
	return ""
}

func (s *Service) skipRankedCollection(ctx context.Context, q BrowseQuery, col, kind string, desc bool, cur browseCursor, n int, tally browseTallyInfo, plan *browseQueryPlan) (string, int, bool, error) {
	filter, known := rankedCollectionFilter(ctx, q)
	if !known && plan == nil {
		return "", 0, false, nil
	}
	scopeName := collectionRankScopeFor(q)
	if plan != nil {
		filter.plan, filter.dialect = plan, store.DialectOf(s.db)
		tally.totalExact = false
	}
	if !tally.totalExact {
		// Compare the index against the complete physical scope even when
		// the request independently applies viewer admission.
		scope := BrowseQuery{CollectionID: q.CollectionID, LibraryID: q.LibraryID, AnyLevel: scopeName != "root", Level: strings.TrimPrefix(scopeName, "level:")}
		if scopeName == "root" {
			scope.Level = ""
		}
		if plan == nil && len(q.Levels) > 1 {
			scope.Levels = q.Levels // a subset requires the precise SQL admission path
		}
		var err error
		tally, err = s.collectionBrowseTally(ctx, scope, "", scope.Level)
		if err != nil {
			return "", 0, false, err
		}
	}
	opts := &sql.TxOptions{ReadOnly: true}
	if store.DialectOf(s.db) == store.Postgres {
		opts.Isolation = sql.LevelRepeatableRead
	}
	tx, err := s.db.BeginTx(ctx, opts)
	if err != nil {
		return "", 0, false, err
	}
	defer tx.Rollback()
	group := []any{q.CollectionID, int64(q.LibraryID), scopeName, col}
	groups := [][]any{group}
	if kind == "field" {
		groups = append(groups, []any{group[0], group[1], group[2], "missing:" + strings.TrimPrefix(col, "field:")})
	}
	physical := 0
	for _, group := range groups {
		count, err := collectionRankTotal(ctx, tx, group)
		if err != nil {
			return "", 0, false, err
		}
		physical += count
	}
	if physical != tally.total {
		return "", 0, false, nil
	}

	counts := make([]int, len(groups))
	var total int
	for i, group := range groups {
		counts[i], err = filter.count(ctx, tx, group)
		if err != nil {
			return "", 0, false, err
		}
		total += counts[i]
	}
	var before int
	if cur.ItemRef != "" || cur.StartPhase {
		if cur.Sort != col || cur.Desc != desc || cur.Phase < 0 || cur.Phase >= len(groups) {
			return "", 0, false, nil
		}
		if cur.Phase == 1 {
			before = counts[0]
		}
		position, found, err := filter.position(ctx, tx, groups[cur.Phase], desc && cur.Phase == 0, cur, kind)
		if err != nil || !found {
			return "", 0, false, err
		}
		before += position
	}
	if n >= total-before {
		return "", total - before, true, nil
	}

	offset, backward := before+n-1, desc
	cursor := browseCursor{Sort: col, Desc: desc}
	if kind == "field" && before+n >= counts[0] {
		cursor.Phase = 1
		if before+n == counts[0] {
			cursor.StartPhase = true
			return encodeBrowseCursor(cursor), n, true, nil
		}
		group, offset, backward = groups[1], before+n-counts[0]-1, false
	}
	ref, value, err := collectionRankBoundary(ctx, tx, group, backward, offset, filter)
	if err != nil {
		return "", 0, false, err
	}
	if kind != "field" {
		cursor = newBrowseCursor(col, desc, ref, value)
	} else {
		cursor.ItemRef, cursor.StrVal, cursor.IntVal, cursor.FloatVal = ref, value.Str, value.Int, value.Float
	}
	return encodeBrowseCursor(cursor), n, true, nil
}

func collectionRankTotal(ctx context.Context, tx *sql.Tx, group []any) (int, error) {
	var total int
	err := tx.QueryRowContext(ctx, `SELECT total FROM plugin_collection_rank_buckets WHERE `+collectionRankGroupWhere+` AND prefix=''`, group...).Scan(&total)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return total, err
}

// The count path and leaf seek use the same read snapshot. The only
// physical OFFSET is the remaining position inside the selected leaf.
func collectionRankBoundary(ctx context.Context, tx *sql.Tx, group []any, desc bool, offset int, filter collectionRankFilter) (string, browseSortValue, error) {
	var val browseSortValue
	dir := "ASC"
	if desc {
		dir = "DESC"
	}
	parent := "~"
	for {
		buckets, err := filter.buckets(ctx, tx, group, parent, dir)
		if err != nil {
			return "", val, err
		}
		found := false
		for _, bucket := range buckets {
			if offset >= bucket.size {
				offset -= bucket.size
				continue
			}
			found = true
			if bucket.split != 0 {
				parent = bucket.prefix
				break
			}
			var ref string
			source, args := filter.rangeSQL(group, bucket.prefix, bucket.prefix+"~")
			err = tx.QueryRowContext(ctx, `SELECT k.item_ref,k.v_text,k.v_int,k.v_real`+source+
				` ORDER BY k.sort_key `+dir+` LIMIT 1 OFFSET ?`, append(args, offset)...).Scan(&ref, &val.Str, &val.Int, &val.Float)
			return ref, val, err
		}
		if !found {
			return "", val, fmt.Errorf("collection rank bucket missing for %s", group[3])
		}
	}
}
