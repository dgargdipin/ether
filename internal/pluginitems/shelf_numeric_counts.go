package pluginitems

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

const shelfNumberCountsTable = "plugin_shelf_number_prefix_count"
const shelfNumberCountKey = "library_id,level,kind,field,prefix"
const shelfNumberKinds = "('int','float','year','rating')"
const shelfNumberShifts = "(WITH RECURSIVE shifts(n) AS (SELECT 0 UNION ALL SELECT n+4 FROM shifts WHERE n<60) SELECT n FROM shifts) sh"
const shelfNumberCountInsert = "INSERT INTO " + shelfNumberCountsTable + "(" + shelfNumberCountKey + ",cnt) "

const shelfNumberCountBackfill = shelfNumberCountInsert + `
	SELECT library_id,level,kind,field,CAST(sh.n AS TEXT)||':'||CAST(bucket >> sh.n AS TEXT),SUM(cnt)
	FROM plugin_facet_number_count CROSS JOIN ` + shelfNumberShifts + `
	WHERE kind IN ` + shelfNumberKinds + ` AND cnt<>0
	GROUP BY library_id,level,kind,field,sh.n,bucket >> sh.n;`

func init() {
	const version = 82
	store.Register("pluginitems", version, shelfNumberCountSchema(store.SQLite))
	store.RegisterDialect("pluginitems", version, store.Postgres, shelfNumberCountSchema(store.Postgres))
	const chunkedVersion = 86
	store.RegisterAfterVersion(shelfProjectionBackfill, 3, "pluginitems", chunkedVersion)
	store.Register(shelfProjectionBackfill, 3, "")
	store.RegisterPostgresChunks(shelfProjectionBackfill, 3, backfillShelfNumberCountChunk)
	store.RegisterSQLiteChunks(shelfProjectionBackfill, 3, backfillShelfNumberCountSQLiteChunk)
	store.Register("pluginitems", chunkedVersion, "")
	store.RegisterDialect("pluginitems", chunkedVersion, store.Postgres, shelfNumberChunkSchema())
	store.RegisterLocalTable(shelfNumberCountsTable)
	store.RegisterLocalTable(shelfNumberFill)
}

// SQLite fills the prefix counts after the server listens, one page of
// tallies per writer turn, in key order. A prefix row sums many tallies, so
// a page cannot be recounted on its own. The fill adds each tally once
// instead, and this one-row table records how far it has got:
//
//   - a tally at or before the recorded key has been added, and the triggers
//     keep its prefixes current;
//   - a tally after it has not, and the triggers leave it to the fill, which
//     reads it at whatever count it then has.
//
// The counts therefore always equal the sum of the tallies up to the
// recorded key. When the fill has passed the last tally it installs the
// ordinary triggers and drops this table, in the transaction that records
// the migration. A database that stops part-way, or runs an older version
// for a while, resumes from the recorded key.
const shelfNumberFill = "plugin_shelf_number_prefix_fill"

const shelfNumberFillSchema = `
CREATE TABLE ` + shelfNumberFill + ` (
	id INTEGER PRIMARY KEY CHECK (id=1), started INTEGER NOT NULL,
	library_id BIGINT NOT NULL, level TEXT NOT NULL, kind TEXT NOT NULL, field TEXT NOT NULL, bucket BIGINT NOT NULL
);
INSERT INTO ` + shelfNumberFill + `(id,started,library_id,level,kind,field,bucket) VALUES (1,0,0,'','','',0);`

const shelfNumberTallyKey = "library_id,level,kind,field,bucket"

// The SQLite fill reads this many tallies per writer turn; each adds to
// sixteen prefix rows.
const shelfNumberFillPage = 512

func backfillShelfNumberCountSQLiteChunk(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
	var at shelfNumberCursor
	var started bool
	if err := tx.QueryRowContext(ctx, "SELECT started,"+shelfNumberTallyKey+" FROM "+shelfNumberFill+" WHERE id=1").Scan(
		&started, &at.Library, &at.Level, &at.Kind, &at.Field, &at.Bucket); err != nil {
		return cursor, false, err
	}
	after, bounds := "", []any(nil)
	if started {
		after, bounds = "("+shelfNumberTallyKey+")>(?,?,?,?,?)", []any{at.Library, at.Level, at.Kind, at.Field, at.Bucket}
	}
	page := "SELECT " + shelfNumberTallyKey + " FROM plugin_facet_number_count"
	if after != "" {
		page += " WHERE " + after
	}
	// The page ends at its last tally, or at the last tally of all.
	var last shelfNumberCursor
	err := tx.QueryRowContext(ctx, page+" ORDER BY "+shelfNumberTallyKey+" LIMIT 1 OFFSET ?", append(bounds[:len(bounds):len(bounds)], shelfNumberFillPage-1)...).Scan(
		&last.Library, &last.Level, &last.Kind, &last.Field, &last.Bucket)
	if errors.Is(err, sql.ErrNoRows) {
		err = tx.QueryRowContext(ctx, page+" ORDER BY library_id DESC,level DESC,kind DESC,field DESC,bucket DESC LIMIT 1", bounds...).Scan(
			&last.Library, &last.Level, &last.Kind, &last.Field, &last.Bucket)
	}
	if errors.Is(err, sql.ErrNoRows) {
		// Every tally is counted: the ordinary triggers take over.
		_, err := tx.ExecContext(ctx, shelfNumberCountTriggers(store.SQLite, false)+"DROP TABLE "+shelfNumberFill+";")
		return cursor, err == nil, err
	}
	if err != nil {
		return cursor, false, err
	}
	where := "(" + shelfNumberTallyKey + ")<=(?,?,?,?,?)"
	args := []any{last.Library, last.Level, last.Kind, last.Field, last.Bucket}
	if after != "" {
		where, args = after+" AND "+where, append(bounds[:len(bounds):len(bounds)], args...)
	}
	if _, err := tx.ExecContext(ctx, shelfNumberCountInsert+`
		SELECT library_id,level,kind,field,CAST(sh.n AS TEXT)||':'||CAST(bucket >> sh.n AS TEXT),SUM(cnt)
		FROM plugin_facet_number_count CROSS JOIN `+shelfNumberShifts+`
		WHERE `+where+` AND kind IN `+shelfNumberKinds+` AND cnt<>0
		GROUP BY library_id,level,kind,field,sh.n,bucket >> sh.n
		ON CONFLICT(`+shelfNumberCountKey+`) DO UPDATE SET cnt=`+shelfNumberCountsTable+`.cnt+excluded.cnt`, args...); err != nil {
		return cursor, false, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE "+shelfNumberFill+" SET started=1,library_id=?,level=?,kind=?,field=?,bucket=? WHERE id=1",
		last.Library, last.Level, last.Kind, last.Field, last.Bucket); err != nil {
		return cursor, false, err
	}
	next, err := json.Marshal(last)
	return string(next), false, err
}

// Each tally contributes either its whole current count or only its delta.
// The flag and the aggregate change together while PostgreSQL holds the
// source row lock. An ordinary write can initialize the row before the
// backfill reaches it, and the backfill then has nothing to add.
func shelfNumberChunkSchema() string {
	const source = "plugin_facet_number_count"
	return `
DROP TRIGGER IF EXISTS plugin_facet_number_count_shelf_prefix_add ON ` + source + `;
DROP TRIGGER IF EXISTS plugin_facet_number_count_shelf_prefix_change ON ` + source + `;
DROP TRIGGER IF EXISTS plugin_facet_number_count_shelf_prefix_remove ON ` + source + `;
DO $$
BEGIN
	IF EXISTS (SELECT 1 FROM schema_migrations WHERE component='plugin_shelf_projection_backfill' AND version=3) THEN
		ALTER TABLE ` + source + ` ADD COLUMN shelf_prefix_counted BOOLEAN NOT NULL DEFAULT TRUE;
	ELSE
		ALTER TABLE ` + source + ` ADD COLUMN shelf_prefix_counted BOOLEAN NOT NULL DEFAULT FALSE;
		ALTER TABLE ` + source + ` ALTER COLUMN shelf_prefix_counted SET DEFAULT TRUE;
		TRUNCATE ` + shelfNumberCountsTable + `;
	END IF;
END $$;
CREATE OR REPLACE FUNCTION plugin_facet_number_count_shelf_prefix_sync() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE weight BIGINT;
BEGIN
	IF TG_OP='DELETE' THEN
		IF OLD.shelf_prefix_counted AND OLD.cnt<>0 AND OLD.kind IN ` + shelfNumberKinds + ` THEN
			` + shelfNumberDelta("OLD", "-OLD.cnt", true) + `
		END IF;
		RETURN NULL;
	END IF;
	IF NEW.kind NOT IN ` + shelfNumberKinds + ` THEN
		RETURN NULL;
	END IF;
	weight := NEW.cnt;
	IF TG_OP='UPDATE' AND OLD.shelf_prefix_counted THEN
		weight := weight-OLD.cnt;
	END IF;
	IF weight<>0 THEN
		` + shelfNumberDelta("NEW", "weight", true) + `
	END IF;
	RETURN NULL;
END $$;
CREATE OR REPLACE FUNCTION plugin_facet_number_count_shelf_prefix_mark() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	NEW.shelf_prefix_counted := TRUE;
	RETURN NEW;
END $$;
DROP TRIGGER IF EXISTS plugin_facet_number_count_shelf_prefix_mark ON ` + source + `;
CREATE TRIGGER plugin_facet_number_count_shelf_prefix_mark
	BEFORE UPDATE OF cnt,shelf_prefix_counted ON ` + source + `
	FOR EACH ROW WHEN (NOT OLD.shelf_prefix_counted AND NEW.kind IN ` + shelfNumberKinds + `)
	EXECUTE FUNCTION plugin_facet_number_count_shelf_prefix_mark();
DROP TRIGGER IF EXISTS plugin_facet_number_count_shelf_prefix_sync ON ` + source + `;
CREATE TRIGGER plugin_facet_number_count_shelf_prefix_sync
	AFTER INSERT OR UPDATE OF cnt,shelf_prefix_counted OR DELETE ON ` + source + `
	FOR EACH ROW EXECUTE FUNCTION plugin_facet_number_count_shelf_prefix_sync();`
}

type shelfNumberCursor struct {
	Library int64  `json:"library"`
	Level   string `json:"level"`
	Kind    string `json:"kind"`
	Field   string `json:"field"`
	Bucket  int64  `json:"bucket"`
}

func backfillShelfNumberCountChunk(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
	var after shelfNumberCursor
	if cursor != "" {
		if err := json.Unmarshal([]byte(cursor), &after); err != nil {
			return cursor, false, err
		}
	}
	const key = "library_id,level,kind,field,bucket"
	const chunkSize = 64
	query := "SELECT " + key + " FROM plugin_facet_number_count"
	var args []any
	if cursor != "" {
		query += " WHERE (" + key + ")>(?,?,?,?,?)"
		args = append(args, after.Library, after.Level, after.Kind, after.Field, after.Bucket)
	}
	rows, err := tx.QueryContext(ctx, query+" ORDER BY "+key+" LIMIT ?", append(args, chunkSize)...)
	if err != nil {
		return cursor, false, err
	}
	var keys []shelfNumberCursor
	var libraries []int64
	for rows.Next() {
		var k shelfNumberCursor
		if err := rows.Scan(&k.Library, &k.Level, &k.Kind, &k.Field, &k.Bucket); err != nil {
			rows.Close()
			return cursor, false, err
		}
		keys = append(keys, k)
		libraries = append(libraries, k.Library)
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(keys) == 0 {
		return cursor, len(keys) == 0, err
	}
	// Follow the live numeric writer's lock order before modifying tally
	// keys and their shared prefix rows. Locks last only for this page.
	for _, library := range slices.Compact(libraries) {
		if _, err := tx.ExecContext(ctx, "SELECT "+numericFacetLockSQL("CAST(? AS BIGINT)"), library); err != nil {
			return cursor, false, err
		}
	}
	encoded, err := json.Marshal(keys)
	if err != nil {
		return cursor, false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE plugin_facet_number_count t SET shelf_prefix_counted=TRUE
		WHERE (t.library_id,t.level,t.kind,t.field,t.bucket) IN (
			SELECT library,level,kind,field,bucket FROM json_to_recordset(CAST(? AS JSON))
				AS wanted(library BIGINT,level TEXT,kind TEXT,field TEXT,bucket BIGINT))
		AND NOT t.shelf_prefix_counted AND t.kind IN `+shelfNumberKinds, string(encoded)); err != nil {
		return cursor, false, err
	}
	next, err := json.Marshal(keys[len(keys)-1])
	return string(next), false, err
}

func shelfNumberCountSchema(d store.Dialect) string {
	const ddl = `CREATE TABLE ` + shelfNumberCountsTable + ` (
		library_id BIGINT NOT NULL, level TEXT NOT NULL, kind TEXT NOT NULL, field TEXT NOT NULL,
		prefix TEXT NOT NULL, cnt BIGINT NOT NULL,
		PRIMARY KEY (` + shelfNumberCountKey + `)
	);`
	if d == store.SQLite {
		// The counts start empty and are filled after the server listens.
		return ddl + shelfNumberFillSchema + shelfNumberCountTriggers(d, true)
	}
	return ddl + shelfNumberCountTriggers(d, false)
}

// shelfNumberCountTriggers keeps the prefix counts current with the numeric
// tallies. While SQLite is still filling the counts, a tally the fill has not
// reached is left to it (shelfNumberFill).
func shelfNumberCountTriggers(d store.Dialect, filling bool) string {
	const source = "plugin_facet_number_count"
	counted := func(row string) string {
		if !filling {
			return ""
		}
		return " AND EXISTS (SELECT 1 FROM " + shelfNumberFill + " c WHERE c.started=1 AND (" +
			row + ".library_id," + row + ".level," + row + ".kind," + row + ".field," + row + ".bucket)<=(c.library_id,c.level,c.kind,c.field,c.bucket))"
	}
	return collectionDerivedTrigger(d, source, "INSERT", "shelf_prefix_add", "NEW.cnt<>0 AND NEW.kind IN "+shelfNumberKinds+counted("NEW"), shelfNumberDelta("NEW", "NEW.cnt", false)) +
		collectionDerivedTrigger(d, source, "UPDATE OF cnt", "shelf_prefix_change", "NEW.cnt<>OLD.cnt AND NEW.kind IN "+shelfNumberKinds+counted("NEW"), shelfNumberDelta("NEW", "NEW.cnt-OLD.cnt", true)) +
		collectionDerivedTrigger(d, source, "DELETE", "shelf_prefix_remove", "OLD.cnt<>0 AND OLD.kind IN "+shelfNumberKinds+counted("OLD"), shelfNumberDelta("OLD", "-OLD.cnt", true))
}

func shelfNumberDelta(row, value string, subtract bool) string {
	write := shelfNumberCountInsert + "SELECT " + row + ".library_id," + row + ".level," +
		row + ".kind," + row + ".field,CAST(sh.n AS TEXT)||':'||CAST(" + row + ".bucket >> sh.n AS TEXT)," +
		value + " FROM " + shelfNumberShifts + " WHERE TRUE ORDER BY sh.n" +
		" ON CONFLICT(" + shelfNumberCountKey + ") DO UPDATE SET cnt=" + shelfNumberCountsTable + ".cnt+excluded.cnt;"
	if subtract {
		write += "DELETE FROM " + shelfNumberCountsTable + " WHERE library_id=" + row + ".library_id AND level=" + row +
			".level AND kind=" + row + ".kind AND field=" + row + ".field AND cnt=0 AND prefix IN (" +
			"SELECT CAST(sh.n AS TEXT)||':'||CAST(" + row + ".bucket >> sh.n AS TEXT) FROM " + shelfNumberShifts + ");"
	}
	return write
}

// The range cover has at most two blocks per digit value at every depth.
// Summing those indexed prefix counts gives the exact bucket weights without
// reading the individual values or the intervening tally blocks.
func (t facetNumberTally) shelfRangeCounts(ctx context.Context, db queryer, buckets []tallyFacetBucket) error {
	var tuples []string
	var args []any
	for idx, bucket := range buckets {
		for _, seek := range shelfRangePrefixes(bucket.lo, bucket.hi, t.kind, t.field) {
			tuples = append(tuples, "(CAST(? AS INTEGER),CAST(? AS TEXT))")
			args = append(args, idx, seek.value)
		}
	}
	if len(tuples) == 0 {
		return nil
	}
	query := "WITH wanted(idx,prefix) AS (VALUES " + strings.Join(tuples, ",") + ") " +
		"SELECT w.idx,SUM(COALESCE(c.cnt,0)) FROM wanted w LEFT JOIN " + shelfNumberCountsTable +
		" c ON " + numericTallyScope + " AND c.prefix=w.prefix GROUP BY w.idx"
	rows, err := db.QueryContext(ctx, query, append(args, t.args()...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var idx, count int
		if err := rows.Scan(&idx, &count); err != nil {
			return err
		}
		buckets[idx].Count = count
	}
	return rows.Err()
}

// Four-bit prefixes give a bounded exact cover for a range of signed keys.
// The numeric tally keeps one count per prefix and sums the cover.
func shelfRangePrefixes(lo, hi int64, kind, field string) []shelfFacetSeek {
	const sign = uint64(1) << 63
	if lo > hi {
		return nil
	}
	start, end := uint64(lo)^sign, uint64(hi)^sign
	var seeks []shelfFacetSeek
	for {
		var shift uint
		for shift < 60 {
			size := uint64(1) << (shift + 4)
			if start&(size-1) != 0 || size-1 > end-start {
				break
			}
			shift += 4
		}
		value := strconv.FormatUint(uint64(shift), 10) + ":" + strconv.FormatInt(int64(start^sign)>>shift, 10)
		seeks = append(seeks, shelfFacetSeek{kind: "range-" + kind, field: field, value: value})
		step := uint64(1) << shift
		if end-start < step {
			return seeks
		}
		start += step
	}
}
