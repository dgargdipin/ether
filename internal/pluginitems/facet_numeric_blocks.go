package pluginitems

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/braedonsaunders/ether/internal/store"
)

// A block covers up to 256 distinct keys. Frequency 0 partitions value order
// and tracks member totals for range counts. Positive frequencies partition
// the individual count ties, in the order of the count index.
const numericFacetBlockSize = 128

const numericFacetBlocksSchema = `
CREATE TABLE plugin_facet_number_block (
	library_id BIGINT NOT NULL, level TEXT NOT NULL, kind TEXT NOT NULL, field TEXT NOT NULL,
	frequency BIGINT NOT NULL, start_key BIGINT NOT NULL, n BIGINT NOT NULL, weight BIGINT NOT NULL,
	PRIMARY KEY (library_id,level,kind,field,frequency,start_key)
);
CREATE INDEX plugin_facet_number_block_by_count ON plugin_facet_number_block
	(library_id,level,kind,field,frequency DESC,start_key) WHERE frequency>0;
`

const numericFacetBlockTable = "plugin_facet_number_block"
const numericFacetBlockColumns = "library_id,level,kind,field,frequency,start_key,n,weight"
const numericFacetBlockInsert = "INSERT INTO " + numericFacetBlockTable + "(" + numericFacetBlockColumns + ") "
const numericFacetBlockMatch = "library_id=%[1]s.library_id AND level=%[1]s.level AND kind=%[1]s.kind AND field=%[1]s.field"

func init() {
	// Replace the split triggers on databases that already applied the
	// block migrations. The stored keys and counts need no backfill.
	const version = 67
	store.Register("pluginitems", version, numericFacetBlockTriggers(store.SQLite, true))
	store.RegisterDialect("pluginitems", version, store.Postgres, numericFacetBlockTriggers(store.Postgres, true))
}

func numericFacetBlockBackfill(where string) string {
	return numericFacetBlockInsert + fmt.Sprintf(`
WITH projected AS (
	SELECT library_id,level,kind,field,bucket,cnt,CASE WHEN modes.mode=0 THEN 0 ELSE cnt END AS frequency
	FROM plugin_facet_number_count
	CROSS JOIN (SELECT 0 AS mode UNION ALL SELECT 1) modes
	WHERE kind IN ('int','float','rating','year') AND (modes.mode=0 OR kind IN ('int','float')) AND (%[2]s)
), numbered AS (
	SELECT projected.*,
		(ROW_NUMBER() OVER (PARTITION BY library_id,level,kind,field,frequency ORDER BY bucket)-1)/%[1]d AS part
	FROM projected
)
SELECT library_id,level,kind,field,frequency,
	CASE WHEN part=0 THEN CAST('-9223372036854775808' AS BIGINT) ELSE MIN(bucket) END,
	COUNT(*),SUM(CASE WHEN frequency=0 THEN cnt ELSE 0 END)
FROM numbered GROUP BY library_id,level,kind,field,frequency,part;
`, numericFacetBlockSize, where)
}

func numericFacetBlockTriggers(dialect store.Dialect, batch bool) string {
	const counts = "plugin_facet_number_count"
	add := func(row, frequency, weight string) string {
		match := fmt.Sprintf(numericFacetBlockMatch, row)
		return numericFacetBlockInsert + fmt.Sprintf(`
SELECT %[1]s.library_id,%[1]s.level,%[1]s.kind,%[1]s.field,%[2]s,
	COALESCE((SELECT start_key FROM plugin_facet_number_block
		WHERE %[3]s AND frequency=%[2]s AND start_key<=%[1]s.bucket ORDER BY start_key DESC LIMIT 1),
		CAST('-9223372036854775808' AS BIGINT)),1,%[4]s
WHERE %[1]s.cnt>0 AND (%[2]s=0 OR %[1]s.kind IN ('int','float'))
ON CONFLICT(library_id,level,kind,field,frequency,start_key) DO UPDATE
	SET n=plugin_facet_number_block.n+1,weight=plugin_facet_number_block.weight+excluded.weight;
`, row, frequency, match, weight)
	}
	valueBlock := fmt.Sprintf(numericFacetBlockMatch, "NEW") + ` AND frequency=0 AND start_key=(
	SELECT MAX(start_key) FROM plugin_facet_number_block WHERE ` + fmt.Sprintf(numericFacetBlockMatch, "NEW") +
		" AND frequency=0 AND start_key<=NEW.bucket)"
	frequencyBlock := fmt.Sprintf(numericFacetBlockMatch, "OLD") + ` AND frequency=OLD.cnt AND start_key=(
	SELECT MAX(start_key) FROM plugin_facet_number_block WHERE ` + fmt.Sprintf(numericFacetBlockMatch, "OLD") +
		" AND frequency=OLD.cnt AND start_key<=OLD.bucket) AND OLD.kind IN ('int','float')"
	// The count maintenance turns the last member into a zero-count row
	// before deleting it. Remove its ordinal here, while OLD has its count.
	const covered = "NEW.kind IN ('int','float','year','rating')"
	pending := "SELECT 1 FROM " + numericFacetDeltaTable + " WHERE " + fmt.Sprintf(numericFacetBlockMatch, "NEW") + " AND bucket=NEW.bucket"
	countTrigger := func(event, name, condition, body string) string {
		condition, body = numericFacetBatchGuard(dialect == store.Postgres, batch, condition, pending, body)
		return collectionDerivedTrigger(dialect, counts, event, name, condition, body)
	}
	ddl := countTrigger("INSERT", "number_blocks_add", covered, add("NEW", "0", "NEW.cnt")+add("NEW", "NEW.cnt", "0"))
	ddl += countTrigger("UPDATE OF cnt", "number_blocks_change", covered+" AND NEW.cnt<>OLD.cnt",
		"UPDATE plugin_facet_number_block SET n=n-CASE WHEN NEW.cnt=0 THEN 1 ELSE 0 END,weight=weight+NEW.cnt-OLD.cnt WHERE "+valueBlock+";"+
			"UPDATE plugin_facet_number_block SET n=n-1 WHERE "+frequencyBlock+";"+
			add("NEW", "NEW.cnt", "0"))
	ddl += collectionDerivedTrigger(dialect, numericFacetBlockTable, "UPDATE OF n", "remove_empty", "NEW.n=0",
		"DELETE FROM plugin_facet_number_block WHERE "+fmt.Sprintf(numericFacetBlockMatch, "NEW")+
			" AND frequency=NEW.frequency AND start_key=NEW.start_key;")
	for _, byCount := range []bool{false, true} {
		match := fmt.Sprintf(numericFacetBlockMatch, "NEW")
		suffix, condition, onlyCount := "split_values", "NEW.frequency=0", ""
		// A chunk can grow a block by more than one key. Split its final
		// keys into roughly even parts, each still within the scan budget.
		maxKeys := 2 * numericFacetBlockSize
		parts := fmt.Sprintf("((NEW.n+%d)/%d)", maxKeys-1, maxKeys)
		width := "((NEW.n+" + parts + "-1)/" + parts + ")"
		upperWeight := "SUM(cnt)"
		lowerWeight := fmt.Sprintf(`(
	SELECT SUM(cnt) FROM (
		SELECT cnt FROM plugin_facet_number_count WHERE %s AND bucket>=NEW.start_key AND cnt>0
		ORDER BY bucket LIMIT %s
	) lower_part
)`, match, width)
		if byCount {
			suffix, condition, onlyCount = "split_ties", "NEW.frequency>0", " AND cnt=NEW.frequency"
			// Tie blocks track only the number of keys. Use a scalar zero,
			// since the lower half contains more than one key.
			upperWeight, lowerWeight = "0", "0"
		}
		split := numericFacetBlockInsert + fmt.Sprintf(`
WITH keys AS (
	SELECT bucket,cnt FROM plugin_facet_number_count WHERE %[2]s AND bucket>=NEW.start_key%[3]s AND cnt>0
	ORDER BY bucket LIMIT NEW.n
), parts AS (
	SELECT bucket,cnt,(ROW_NUMBER() OVER (ORDER BY bucket)-1)/%[4]s AS part FROM keys
)
SELECT NEW.library_id,NEW.level,NEW.kind,NEW.field,NEW.frequency,MIN(bucket),COUNT(*),%[1]s
FROM parts WHERE part>0 GROUP BY part;
UPDATE plugin_facet_number_block SET n=%[4]s,weight=%[5]s
WHERE %[2]s AND frequency=NEW.frequency AND start_key=NEW.start_key;
`, upperWeight, match, onlyCount, width, lowerWeight)
		when := fmt.Sprintf("NEW.n>%d AND %s", maxKeys, condition)
		ddl += collectionDerivedTrigger(dialect, numericFacetBlockTable, "UPDATE OF n", suffix, when, split)
		if batch {
			ddl += collectionDerivedTrigger(dialect, numericFacetBlockTable, "INSERT", suffix+"_insert", when, split)
		}
	}
	return ddl
}

func (t facetNumberTally) seekBlock(ctx context.Context, db queryer, byCount bool, offset int) (start, frequency int64, remaining int, found bool, err error) {
	mode, order := "frequency=0", "start_key"
	if byCount {
		mode, order = "frequency>0", "frequency DESC,start_key"
	}
	query := `SELECT start_key,frequency,?-end_ordinal+n FROM (
	SELECT start_key,frequency,n,SUM(n) OVER (ORDER BY ` + order + `) AS end_ordinal
	FROM plugin_facet_number_block WHERE ` + numericTallyScope + ` AND ` + mode + `
) ranked WHERE end_ordinal>? LIMIT 1`
	args := append([]any{offset}, t.args()...)
	err = db.QueryRowContext(ctx, query, append(args, offset)...).Scan(&start, &frequency, &remaining)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, 0, false, nil
	}
	return start, frequency, remaining, err == nil, err
}
