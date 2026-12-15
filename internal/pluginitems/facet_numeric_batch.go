package pluginitems

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const numericFacetBatchMigrationVersion = 62

const numericFacetBatchTable = "plugin_facet_number_batch"
const numericFacetDeltaTable = "plugin_facet_number_batch_delta"
const numericFacetBatchRefs = "SELECT item_ref FROM " + numericFacetBatchTable
const numericFacetKey = "library_id,level,kind,field,bucket"

const numericFacetBatchSchema = `
CREATE TABLE plugin_facet_number_batch (item_ref TEXT PRIMARY KEY);
CREATE TABLE plugin_facet_number_batch_delta (
	library_id BIGINT NOT NULL, level TEXT NOT NULL, kind TEXT NOT NULL, field TEXT NOT NULL,
	bucket BIGINT NOT NULL, delta BIGINT NOT NULL, old_count BIGINT NOT NULL, search_label TEXT NOT NULL,
	PRIMARY KEY (library_id,level,kind,field,bucket)
);
`

func numericFacetBatchGuard(pg, batch bool, condition, pending, body string) (string, string) {
	if !batch {
		return condition, body
	}
	// PostgreSQL forbids subqueries in a trigger WHEN clause.
	if pg {
		return condition, "IF EXISTS (" + pending + ") THEN RETURN NULL; END IF;" + body
	}
	outsideBatch := "NOT EXISTS (" + pending + ")"
	if condition == "" {
		return outsideBatch, body
	}
	// CASE evaluates the row comparisons before probing the batch table.
	return "CASE WHEN (" + condition + ") THEN " + outsideBatch + " ELSE 0 END", body
}

func numericFacetPendingRef(row string) string {
	return "SELECT 1 FROM " + numericFacetBatchTable + " WHERE item_ref=" + row + ".item_ref"
}

func init() {
	migration := func(dialect store.Dialect) string {
		pg := dialect == store.Postgres
		lock := ""
		if pg {
			lock = "LOCK TABLE plugin_items, plugin_item_fields IN SHARE ROW EXCLUSIVE MODE;"
		}
		return lock + numericFacetBatchSchema + numericFacetMemberTriggers(dialect, true) +
			numericFacetBlockTriggers(dialect, true) + numericFacetTriggers(pg, true)
	}
	store.Register("pluginitems", numericFacetBatchMigrationVersion, migration(store.SQLite))
	store.RegisterDialect("pluginitems", numericFacetBatchMigrationVersion, store.Postgres, migration(store.Postgres))
	store.RegisterLocalTable(numericFacetBatchTable)
	store.RegisterLocalTable(numericFacetDeltaTable)
}

// Mark the changed refs before writing the items and their indexed fields.
// The markers and all derived writes are private to this transaction.
func stageNumericFacetBatch(ctx context.Context, tx *sql.Tx, refs []core.ItemRef) error {
	args := make([]any, len(refs))
	for i, ref := range refs {
		args[i] = string(ref)
	}
	values := strings.TrimSuffix(strings.Repeat("(?),", len(refs)), ",")
	_, err := tx.ExecContext(ctx, "INSERT INTO "+numericFacetBatchTable+"(item_ref) VALUES "+values, args...)
	return err
}

func numericFacetBatchDelta(sign int) string {
	return fmt.Sprintf(`INSERT INTO plugin_facet_number_batch_delta
	(library_id,level,kind,field,bucket,delta,old_count,search_label)
WITH scoped AS (
	%[1]s
)
SELECT library_id,level,kind,field,bucket,%[2]d*COUNT(*),0,MIN(search_label)
FROM scoped GROUP BY library_id,level,kind,field,bucket
ON CONFLICT(library_id,level,kind,field,bucket) DO UPDATE
	SET delta=plugin_facet_number_batch_delta.delta+excluded.delta,search_label=excluded.search_label;
`, numericFacetMemberScopes("item_ref IN ("+numericFacetBatchRefs+")"), sign)
}

func numericFacetBatchBlocks() string {
	return numericFacetBlockInsert + `
WITH projected AS (
	SELECT library_id,level,kind,field,bucket,0 AS frequency,
		CASE WHEN old_count=0 THEN 1 WHEN old_count+delta=0 THEN -1 ELSE 0 END AS n,delta AS weight
	FROM plugin_facet_number_batch_delta WHERE kind IN ('int','float','year','rating')
	UNION ALL
	SELECT library_id,level,kind,field,bucket,old_count,-1,0
	FROM plugin_facet_number_batch_delta WHERE kind IN ('int','float') AND old_count>0
	UNION ALL
	SELECT library_id,level,kind,field,bucket,old_count+delta,1,0
	FROM plugin_facet_number_batch_delta WHERE kind IN ('int','float') AND old_count+delta>0
), routed AS MATERIALIZED (
	SELECT p.*,
		COALESCE((SELECT MAX(b.start_key) FROM plugin_facet_number_block b
			WHERE b.library_id=p.library_id AND b.level=p.level AND b.kind=p.kind AND b.field=p.field
				AND b.frequency=p.frequency AND b.start_key<=p.bucket),CAST('-9223372036854775808' AS BIGINT)) AS start_key
	FROM projected p
)
SELECT library_id,level,kind,field,frequency,start_key,SUM(n),SUM(weight)
FROM routed GROUP BY library_id,level,kind,field,frequency,start_key
HAVING SUM(n)<>0 OR SUM(weight)<>0
ON CONFLICT(library_id,level,kind,field,frequency,start_key) DO UPDATE
	SET n=plugin_facet_number_block.n+excluded.n,weight=plugin_facet_number_block.weight+excluded.weight
`
}

func flushNumericFacetBatch(ctx context.Context, tx *sql.Tx, isPG bool, libraryID core.LibraryID) error {
	if isPG {
		// Apply any unbatched changes already made in this transaction before
		// taking the count snapshot for the explicitly staged items.
		if _, err := tx.ExecContext(ctx, "SELECT ether_flush_plugin_numeric_facets()"); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "SELECT "+numericFacetLockSQL("CAST(? AS BIGINT)"), libraryID); err != nil {
			return err
		}
	}
	statements := []string{
		numericFacetBatchDelta(-1),
		"DELETE FROM plugin_facet_number_member WHERE item_ref IN (" + numericFacetBatchRefs + ")",
		numericFacetMemberInsert + numericItemSource(isPG, "item_ref IN ("+numericFacetBatchRefs+")"),
		numericFacetMemberInsert + numericFieldSource(isPG, "f.item_ref IN ("+numericFacetBatchRefs+")"),
		numericFacetBatchDelta(1),
		"DELETE FROM " + numericFacetDeltaTable + " WHERE delta=0",
		`UPDATE plugin_facet_number_batch_delta AS d SET old_count=COALESCE((
			SELECT c.cnt FROM plugin_facet_number_count c
			WHERE (c.library_id,c.level,c.kind,c.field,c.bucket)=(d.library_id,d.level,d.kind,d.field,d.bucket)
		),0)`,
	}
	statements = append(statements, numericFacetApplyBatchDeltas(isPG)...)
	statements = append(statements, "DELETE FROM "+numericFacetBatchTable)
	for _, stmt := range statements {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("batch numeric facets: %w", err)
		}
	}
	return nil
}

// Apply each net bucket change once. The block splits see the final exact
// counts for all buckets in the batch.
func numericFacetApplyBatchDeltas(pg bool) []string {
	removeEmpty := "DELETE FROM plugin_facet_number_count WHERE cnt=0 AND (" + numericFacetKey + ") IN (SELECT " + numericFacetKey + " FROM " + numericFacetDeltaTable + ")"
	if pg {
		// Probe only the keys that became empty. A scan of all exact counts
		// for cnt=0 would scale with the catalogue on a single-item edit.
		removeEmpty = `DELETE FROM plugin_facet_number_count WHERE ctid=ANY(ARRAY(
			SELECT target.ctid FROM plugin_facet_number_batch_delta d
			CROSS JOIN LATERAL (
				SELECT c.ctid FROM plugin_facet_number_count c
				WHERE (c.library_id,c.level,c.kind,c.field,c.bucket)=(d.library_id,d.level,d.kind,d.field,d.bucket)
				AND c.cnt=0 OFFSET 0
			) target WHERE d.old_count+d.delta=0
		))`
	}
	return []string{
		numericFacetCountInsert + `
SELECT library_id,level,kind,field,bucket,old_count+delta,search_label FROM plugin_facet_number_batch_delta WHERE TRUE
ON CONFLICT(library_id,level,kind,field,bucket) DO UPDATE SET cnt=excluded.cnt`,
		numericFacetBatchBlocks(),
		removeEmpty,
		"DELETE FROM " + numericFacetDeltaTable,
	}
}
