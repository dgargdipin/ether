package catalog

import (
	"context"
	"database/sql"
	"errors"

	"github.com/braedonsaunders/ether/internal/store"
)

// On SQLite the series rating triggers only record what changed
// (catalog_rating_pending): a season or episode whose own rating facts
// changed, or a series, changed or deleted, together with the facts it
// held before. The copies run for all of a write's rows together, before
// the write commits (store.SQLiteCommitWork).
//
// As trigger bodies those copies were UPDATEs of catalog_titles, so SQLite
// compiled every trigger that watches the rating columns into each
// statement able to fire them, the title upsert first of all: 128 KiB of
// it, for work that almost no title write ever does.

const sqliteRatingFacts = "content_rating,content_rating_rank,content_rating_source,enforcement_rating,certifications"

// Kind 0 is a season or episode (the facts are empty), kind 1 a series
// with the five facts it held before it changed or was deleted.
const sqliteRatingPendingSchema = `
CREATE TABLE IF NOT EXISTS catalog_rating_pending (
 kind INTEGER NOT NULL,
 key INTEGER NOT NULL,
 content_rating TEXT NOT NULL,
 content_rating_rank INTEGER NOT NULL,
 content_rating_source TEXT NOT NULL,
 enforcement_rating TEXT NOT NULL,
 certifications TEXT NOT NULL,
 PRIMARY KEY(kind,key,` + sqliteRatingFacts + `)
) WITHOUT ROWID;
`

// sqliteQueueRating is the trigger step that records one change. A row
// already queued is rewritten in place so that a connection's own copy of
// the queue (sqliteRatingQueueSession) still sees the change.
func sqliteQueueRating(kind, key, facts string) string {
	return `INSERT INTO catalog_rating_pending(kind,key,` + sqliteRatingFacts + `) VALUES(` + kind + `,` + key + `,` + facts + `)
 ON CONFLICT(kind,key,` + sqliteRatingFacts + `) DO UPDATE SET key=excluded.key;`
}

// sqliteRatingQueueSession gives a connection its own copy of the changes
// its writes queue, as sqliteSearchQueueSession does for search keys, and
// a scratch list of the rows one copy step must rewrite.
const sqliteRatingQueueSession = `
CREATE TEMP TABLE IF NOT EXISTS catalog_rating_queued (
 id INTEGER PRIMARY KEY,
 kind INTEGER NOT NULL,
 key INTEGER NOT NULL,
 content_rating TEXT NOT NULL,
 content_rating_rank INTEGER NOT NULL,
 content_rating_source TEXT NOT NULL,
 enforcement_rating TEXT NOT NULL,
 certifications TEXT NOT NULL,
 UNIQUE(kind,key,` + sqliteRatingFacts + `)
);
CREATE TEMP TABLE IF NOT EXISTS catalog_rating_due (key INTEGER PRIMARY KEY);
CREATE TEMP TRIGGER IF NOT EXISTS catalog_rating_pending_insert AFTER INSERT ON main.catalog_rating_pending BEGIN
 INSERT INTO catalog_rating_queued(kind,key,` + sqliteRatingFacts + `)
 VALUES(NEW.kind,NEW.key,NEW.content_rating,NEW.content_rating_rank,NEW.content_rating_source,NEW.enforcement_rating,NEW.certifications)
 ON CONFLICT DO NOTHING;
END;
CREATE TEMP TRIGGER IF NOT EXISTS catalog_rating_pending_update AFTER UPDATE ON main.catalog_rating_pending BEGIN
 INSERT INTO catalog_rating_queued(kind,key,` + sqliteRatingFacts + `)
 VALUES(NEW.kind,NEW.key,NEW.content_rating,NEW.content_rating_rank,NEW.content_rating_source,NEW.enforcement_rating,NEW.certifications)
 ON CONFLICT DO NOTHING;
END;
`

const sqliteRatingQueueSchemaInstalled = `SELECT EXISTS(
 SELECT 1 FROM main.sqlite_schema WHERE type='table' AND name='catalog_rating_pending')`

const sqliteRatingQueuePending = `SELECT EXISTS(SELECT 1 FROM temp.catalog_rating_queued)`

// sqliteRatingPendingAny asks whether the durable queue holds anything: at
// open, and after a connection's own copies, for changes that a connection
// without the queue session left there.
const sqliteRatingPendingAny = `SELECT EXISTS(SELECT 1 FROM main.catalog_rating_pending)`

const sqliteRatingQueueInstalled = `SELECT COUNT(*)=2 FROM temp.sqlite_schema
 WHERE type='table' AND name IN ('catalog_rating_queued','catalog_rating_due')`

const sqliteRatingQueueTake = `INSERT INTO temp.catalog_rating_queued(kind,key,` + sqliteRatingFacts + `)
 SELECT kind,key,` + sqliteRatingFacts + ` FROM main.catalog_rating_pending WHERE 1
 ORDER BY kind,key LIMIT ? ON CONFLICT DO NOTHING`

func installSQLiteRatingQueueSession(ctx context.Context, session store.SQLiteSession) (bool, error) {
	ready, err := session.QueryBoolContext(ctx, sqliteRatingQueueSchemaInstalled)
	if err != nil || !ready {
		return ready, err
	}
	err = session.ExecContext(ctx, sqliteRatingQueueSession)
	return err == nil, err
}

// The statements of one copy step, over every queue row with an id up to
// ?1. Each step lists the rows it must rewrite first, driven by the queue
// (sqliteRatingQueueDue), and the UPDATE of catalog_titles (which carries
// that table's triggers) is prepared only when there is one.
const (
	sqliteRatingQueueClaim = `SELECT COALESCE(MAX(id),0) FROM temp.catalog_rating_queued`

	sqliteRatingQueueCopies = `UPDATE catalog_titles SET
 content_rating=COALESCE((SELECT p.content_rating FROM catalog_titles p WHERE p.key=catalog_titles.show_key),''),
 content_rating_rank=COALESCE((SELECT p.content_rating_rank FROM catalog_titles p WHERE p.key=catalog_titles.show_key),0),
 content_rating_source=COALESCE((SELECT p.content_rating_source FROM catalog_titles p WHERE p.key=catalog_titles.show_key),''),
 enforcement_rating=COALESCE((SELECT p.enforcement_rating FROM catalog_titles p WHERE p.key=catalog_titles.show_key),''),
 certifications=COALESCE((SELECT p.certifications FROM catalog_titles p WHERE p.key=catalog_titles.show_key),'')
WHERE key IN (SELECT key FROM temp.catalog_rating_due)`

	sqliteRatingQueueRanks = `UPDATE catalog_titles SET content_rating_rank=COALESCE(` + inheritRank + `,0)
WHERE key IN (SELECT key FROM temp.catalog_rating_due)`

	sqliteRatingQueueDueDone = `DELETE FROM temp.catalog_rating_due`

	sqliteRatingQueueDone = `DELETE FROM main.catalog_rating_pending WHERE (kind,key,` + sqliteRatingFacts + `) IN (
 SELECT q.kind,q.key,q.content_rating,q.content_rating_rank,q.content_rating_source,q.enforcement_rating,q.certifications
 FROM temp.catalog_rating_queued q WHERE q.id<=?1)`

	sqliteRatingQueuedDone = `DELETE FROM temp.catalog_rating_queued WHERE id<=?1`
)

// sqliteRatingQueueDue holds the two statements that list what the copy
// steps must rewrite.
type sqliteRatingQueueDue struct{ copies, ranks string }

// sqliteRatingQueueDueSQL builds them. children is the index clause for the
// seasons and episodes of a queued series.
func sqliteRatingQueueDueSQL(children string) sqliteRatingQueueDue {
	series := `temp.catalog_rating_queued q CROSS JOIN catalog_titles c` + children + ` ON c.show_key=q.key`
	return sqliteRatingQueueDue{
		// A series' converted children carry a copy of its certificate.
		// Those still holding the facts the series held before take its
		// current ones; independently rated and owner-edited children keep
		// theirs. A series that is gone leaves its copies cleared.
		copies: `INSERT INTO temp.catalog_rating_due(key)
SELECT c.key FROM ` + series + `
LEFT JOIN catalog_titles p ON p.key=q.key
WHERE q.kind=1 AND q.id<=?1 AND c.type IN ('season','episode') AND c.manual_type=''
 AND c.content_rating_source<>'manual' AND (q.content_rating<>'' OR q.enforcement_rating<>'')
 AND c.content_rating=q.content_rating AND c.content_rating_rank=q.content_rating_rank
 AND c.content_rating_source=q.content_rating_source AND c.enforcement_rating=q.enforcement_rating
 AND c.certifications=q.certifications
 AND NOT EXISTS (SELECT 1 FROM catalog_title_overrides o WHERE o.key=c.key AND o.field='contentRating')
 AND (c.content_rating<>COALESCE(p.content_rating,'') OR c.content_rating_rank<>COALESCE(p.content_rating_rank,0)
  OR c.content_rating_source<>COALESCE(p.content_rating_source,'') OR c.enforcement_rating<>COALESCE(p.enforcement_rating,'')
  OR c.certifications<>COALESCE(p.certifications,''))
ON CONFLICT(key) DO NOTHING`,

		// Unrated seasons and episodes rank as their series does: those of
		// a series whose rating changed or that is gone, and those whose
		// own facts changed.
		ranks: `INSERT INTO temp.catalog_rating_due(key)
SELECT catalog_titles.key FROM (
 SELECT c.key AS k FROM ` + series + `
 WHERE q.kind=1 AND q.id<=?1 AND c.type IN ('season','episode')
 UNION ALL SELECT q.key FROM temp.catalog_rating_queued q WHERE q.kind=0 AND q.id<=?1
) w CROSS JOIN catalog_titles WHERE catalog_titles.key=w.k AND ` + sqliteInheritRatingsDue + `
ON CONFLICT(key) DO NOTHING`,
	}
}

// A queued series' seasons and episodes are read through the series index.
// CROSS JOIN fixes the order of the join, not the index that reads them.
// The planner costs show_key at the table's average, which every movie and
// series inflates (they share show_key 0), and weighs that against how many
// seasons and episodes the last ANALYZE saw. A library that was mostly
// movies then, and gained its series later, read every season and episode
// it holds through a type index for each changed series, twice, with the
// writer held.
var (
	sqliteRatingQueuePinned   = sqliteRatingQueueDueSQL((&Catalog{}).indexedBy("catalog_titles_show"))
	sqliteRatingQueueUnpinned = sqliteRatingQueueDueSQL("")
)

// sqliteRatingQueueUnpin says that an upgrade has still to build that index. The
// statement that reads it and those it chooses between run in one transaction,
// so they see the same schema.
const sqliteRatingQueueUnpin = `SELECT NOT EXISTS(SELECT 1 FROM pragma_index_info('` + titleChildrenIndex + `'))`

// sqliteRatingQueuePasses bounds the copies of one write. A copy can queue
// the rows it rewrote once more (a copy that leaves a child unrated makes
// it inherit a rank); the pass after that finds nothing to change.
const sqliteRatingQueuePasses = 8

// drainSQLiteRatingQueue applies the rating changes queued on this
// connection to the seasons and episodes that follow them, and takes the
// changes off both queues.
func drainSQLiteRatingQueue(ctx context.Context, conn store.SQLiteWorkConn) error {
	var claim, unpin [1]int64
	var due *sqliteRatingQueueDue
	for pass := 0; ; pass++ {
		if _, err := conn.Ints(ctx, sqliteRatingQueueClaim, claim[:]); err != nil {
			return err
		}
		high := claim[0]
		if high == 0 {
			return nil
		}
		if pass == sqliteRatingQueuePasses {
			return errors.New("catalog: rating copies keep queueing more")
		}
		if due == nil {
			if _, err := conn.Ints(ctx, sqliteRatingQueueUnpin, unpin[:]); err != nil {
				return err
			}
			due = &sqliteRatingQueuePinned
			if unpin[0] != 0 {
				due = &sqliteRatingQueueUnpinned
			}
		}
		for _, step := range [][2]string{
			{due.copies, sqliteRatingQueueCopies},
			{due.ranks, sqliteRatingQueueRanks},
		} {
			rows, err := conn.Exec(ctx, step[0], high)
			if err != nil {
				return err
			}
			if rows == 0 {
				continue
			}
			if _, err := conn.Exec(ctx, step[1]); err != nil {
				return err
			}
			if _, err := conn.Exec(ctx, sqliteRatingQueueDueDone); err != nil {
				return err
			}
		}
		for _, statement := range []string{sqliteRatingQueueDone, sqliteRatingQueuedDone} {
			if _, err := conn.Exec(ctx, statement, high); err != nil {
				return err
			}
		}
	}
}

// repairSQLiteRatingQueueBatch applies changes that another program, or a
// connection opened before the queue existed, left queued.
func repairSQLiteRatingQueueBatch(ctx context.Context, tx *sql.Tx) (bool, error) {
	var ready bool
	if err := tx.QueryRowContext(ctx, sqliteRatingQueueInstalled).Scan(&ready); err != nil {
		return false, err
	}
	if !ready {
		return false, errors.New("catalog: rating copies are not installed on this SQLite connection")
	}
	result, err := tx.ExecContext(ctx, sqliteRatingQueueTake, storedLexiconBatch)
	if err != nil {
		return false, err
	}
	taken, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return taken < storedLexiconBatch, drainSQLiteRatingQueue(ctx, sqliteTxWork{tx})
}
