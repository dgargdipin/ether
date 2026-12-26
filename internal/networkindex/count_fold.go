package networkindex

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

// Version 5 (#1729): on PostgreSQL the bucket counts of network rows
// (network_index_counts) and of saved keywords by genre
// (network_index_keyword_genre_counts) were upserted by every writer's
// statement triggers. A catalogue sync and an episode backfill both wrote
// the few buckets of a large network, so each waited on rows the other
// held until it committed. Writers now only append their change to a
// queue. A fold moves the queue into the counts after the writer commits,
// in a transaction of its own that locks the buckets in key order, and
// readers add what is still queued (the _totals views), so a count is
// exact the moment a writer commits. SQLite has one writer at a time and
// keeps writing the counts directly; its views read the counts as they are.

const (
	CountTotals              = "network_index_count_totals"
	KeywordGenreTotals       = "network_index_keyword_genre_totals"
	countPendingTable        = "network_index_counts_pending"
	keywordGenrePendingTable = "network_index_keyword_genre_pending"
	countDims                = "scope,studio,eligible,rating_rank"
)

// CountFoldBatch bounds the queued changes one fold moves.
const CountFoldBatch = 2048

// pgCountFold folds a queue into its counts. A bucket whose count reaches
// zero is removed in the same transaction, as the writers did before.
func pgCountFold(name, counts, pending, dims string) string {
	var match []string
	for _, dim := range strings.Split(dims, ",") {
		match = append(match, "c."+dim+"=z."+dim)
	}
	taken := "SELECT " + dims + ",CAST(SUM(titles) AS BIGINT) AS titles FROM " + pending +
		" WHERE ctid=ANY(claimed) GROUP BY " + dims + " HAVING SUM(titles)<>0"
	return `CREATE FUNCTION ` + name + `(batch_limit INTEGER) RETURNS INTEGER LANGUAGE plpgsql AS $$
DECLARE claimed TID[];
BEGIN
 SELECT ARRAY(SELECT ctid FROM ` + pending + ` LIMIT batch_limit FOR UPDATE SKIP LOCKED) INTO claimed;
 IF cardinality(claimed)=0 THEN
  RETURN 0;
 END IF;
 INSERT INTO ` + counts + `(` + dims + `,titles) ` + taken + ` ORDER BY ` + dims + `
  ON CONFLICT(` + dims + `) DO UPDATE SET titles=` + counts + `.titles+excluded.titles;
 DELETE FROM ` + counts + ` c USING (` + taken + `) z WHERE ` + strings.Join(match, " AND ") + ` AND c.titles=0;
 DELETE FROM ` + pending + ` WHERE ctid=ANY(claimed);
 RETURN cardinality(claimed);
END $$;`
}

// pgCountTotals reads a count with its queued changes.
func pgCountTotals(view, counts, pending, dims string) string {
	return "CREATE VIEW " + view + " AS SELECT " + dims + ",CAST(SUM(titles) AS BIGINT) AS titles FROM (" +
		"SELECT " + dims + ",titles FROM " + counts + " UNION ALL SELECT " + dims + ",titles FROM " + pending +
		") c GROUP BY " + dims + " HAVING SUM(titles)<>0;"
}

// pgQueueCount appends a statement's grouped change to a queue.
func pgQueueCount(pending, dims, delta, from string) string {
	return "INSERT INTO " + pending + "(" + dims + ",titles) SELECT " + dims + "," + delta + " FROM " + from +
		" GROUP BY " + dims + ";"
}

const pgQueueCommitted = "IF FOUND THEN PERFORM catalog_queue_commit(current_schema()); END IF;"

func pgCountQueue() string {
	countTrigger := func(event, delta string) string {
		return "CREATE OR REPLACE FUNCTION network_count_" + event + "() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN " +
			pgQueueCount(countPendingTable, countDims, delta, "changed") +
			"IF FOUND THEN PERFORM network_presence_changed(); PERFORM catalog_queue_commit(current_schema()); END IF;" +
			" RETURN NULL; END $$;"
	}
	keywordCount := func(event, delta, cleanup string) string {
		return "CREATE OR REPLACE FUNCTION network_keyword_count_" + event + "() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN " +
			keywordCountUpsert(delta) + cleanup + keywordMemberGenreQueue(delta) + " RETURN NULL; END $$;"
	}
	return `
CREATE TABLE ` + countPendingTable + ` (
 scope TEXT NOT NULL, studio TEXT NOT NULL, eligible BIGINT NOT NULL, rating_rank BIGINT NOT NULL, titles BIGINT NOT NULL
);
CREATE INDEX network_index_counts_pending_bucket ON ` + countPendingTable + `(` + countDims + `);
CREATE TABLE ` + keywordGenrePendingTable + ` (
 keyword TEXT NOT NULL, scope TEXT NOT NULL, studio TEXT NOT NULL, eligible BIGINT NOT NULL,
 rating_rank BIGINT NOT NULL, genre TEXT NOT NULL, titles BIGINT NOT NULL
);
CREATE INDEX network_index_keyword_genre_pending_bucket ON ` + keywordGenrePendingTable + `(` + keywordGenreDims + `);
` + pgCountTotals(CountTotals, "network_index_counts", countPendingTable, countDims) +
		pgCountTotals(KeywordGenreTotals, keywordGenreTable, keywordGenrePendingTable, keywordGenreDims) +
		pgCountFold("network_count_fold", "network_index_counts", countPendingTable, countDims) +
		pgCountFold("network_keyword_genre_fold", keywordGenreTable, keywordGenrePendingTable, keywordGenreDims) +
		countTrigger("insert", "COUNT(*)") + countTrigger("delete", "-COUNT(*)") +
		keywordCount("insert", "COUNT(*)", "") +
		keywordCount("delete", "-COUNT(*)", "DELETE FROM network_index_keyword_counts v USING (SELECT DISTINCT "+keywordDims+
			" FROM changed ORDER BY "+keywordDims+") x WHERE v.titles=0 AND v.keyword=x.keyword AND "+keywordMemberJoin+";") +
		strings.ReplaceAll(postgresKeywordGenreStatements(true), "CREATE FUNCTION ", "CREATE OR REPLACE FUNCTION ")
}

func sqliteCountTotals() string {
	return "CREATE VIEW " + CountTotals + " AS SELECT " + countDims + ",titles FROM network_index_counts;" +
		"CREATE VIEW " + KeywordGenreTotals + " AS SELECT " + keywordGenreDims + ",titles FROM " + keywordGenreTable + ";"
}

// FoldBucketCounts moves committed network bucket changes into
// network_index_counts (PostgreSQL). It reports false when the fold is
// not installed.
func FoldBucketCounts(ctx context.Context, db *sql.DB) (int, bool, error) {
	return runCountFold(ctx, db, "network_count_fold")
}

// FoldKeywordGenreCounts moves committed keyword genre changes into
// network_index_keyword_genre_counts (PostgreSQL).
func FoldKeywordGenreCounts(ctx context.Context, db *sql.DB) (int, bool, error) {
	return runCountFold(ctx, db, "network_keyword_genre_fold")
}

func runCountFold(ctx context.Context, db *sql.DB, fold string) (int, bool, error) {
	var installed bool
	if err := db.QueryRowContext(ctx, `SELECT to_regproc(?) IS NOT NULL`, fold).Scan(&installed); err != nil || !installed {
		return 0, false, err
	}
	var n int
	err := db.QueryRowContext(ctx, `SELECT `+fold+`(?)`, CountFoldBatch).Scan(&n)
	return n, true, err
}

func init() {
	store.Register("network_index", 5, sqliteCountTotals())
	store.RegisterDialect("network_index", 5, store.Postgres, pgCountQueue())
	store.RegisterAfterVersion("network_index", 5, "catalog_browse_invalidation", 3)
	// The queues are not state: a restore recounts the buckets and empties
	// them (network_index_zz_counts, network_index_zzzz_keywords).
	for _, pending := range []string{countPendingTable, keywordGenrePendingTable} {
		store.RegisterLocalTable(pending)
		store.RegisterRestore(pending, func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
			return nil, nil
		}, pending)
	}
}
