package catalog

import (
	"context"
	"fmt"

	"github.com/braedonsaunders/ether/internal/store"
)

// The persistent catalogue triggers only record which titles and
// franchises need their stored search rows rebuilt (catalog_search_pending).
// The rebuild itself runs for all of a write's keys together, before the
// write commits (store.SQLiteCommitWork).
//
// The rebuild used to hang off the queue as TEMP triggers, inside the
// triggering statement. SQLite then compiled the whole rebuild (the name
// and posting statements, and the frequency and spelling triggers they
// fire) into every statement that could queue a key: 115 KiB of the title
// upsert, 94 KiB of the rating update, most of the alternate title insert.
// With the series rating triggers that pushed one title's statements past
// the connection's statement cache, and every title write re-prepared them.

// sqliteSearchQueueSession gives a connection its own copy of the keys its
// writes queue. catalog_search_pending stays the durable record: a
// connection without these triggers (stock SQLite, or one opened before
// the schema existed) leaves its keys there. A write only ever rebuilds the
// keys it queued itself; the connection then finds any such leftovers with
// one probe (sqliteSearchPendingAny) and hands them to the online repair,
// and the repair at the next start covers whatever is left after that.
//
// The copies are upserts, not INSERT OR IGNORE: a conflict policy on the
// statement that fired the trigger replaces a trigger's own.
const sqliteSearchQueueSession = `
CREATE TEMP TABLE IF NOT EXISTS catalog_search_queued (
 id INTEGER PRIMARY KEY,
 kind TEXT NOT NULL,
 key INTEGER NOT NULL,
 UNIQUE(kind,key)
);
CREATE TEMP TRIGGER IF NOT EXISTS catalog_search_pending_insert AFTER INSERT ON main.catalog_search_pending BEGIN
 INSERT INTO catalog_search_queued(kind,key) VALUES(NEW.kind,NEW.key) ON CONFLICT(kind,key) DO NOTHING;
END;
CREATE TEMP TRIGGER IF NOT EXISTS catalog_search_pending_update AFTER UPDATE ON main.catalog_search_pending BEGIN
 INSERT INTO catalog_search_queued(kind,key) VALUES(NEW.kind,NEW.key) ON CONFLICT(kind,key) DO NOTHING;
END;
`

const sqliteSearchQueuePending = `SELECT EXISTS(SELECT 1 FROM temp.catalog_search_queued)`

// sqliteSearchPendingAny asks whether the durable queue holds anything: at
// open, and after a connection's own rebuild, for keys that a connection
// without the queue session left there.
const sqliteSearchPendingAny = `SELECT EXISTS(SELECT 1 FROM main.catalog_search_pending)`

// sqliteSearchQueueInstalled reports whether a connection can rebuild
// queued keys: it needs the queue copy and the spelling trigger.
const sqliteSearchQueueInstalled = `SELECT COUNT(*)=2 FROM temp.sqlite_schema
 WHERE (type='table' AND name='catalog_search_queued') OR (type='trigger' AND name='catalog_search_spellings_insert')`

// sqliteSearchQueueTake copies one batch of the durable queue for a
// connection to rebuild; see repairSQLiteStoredLexiconBatch.
const sqliteSearchQueueTake = `INSERT INTO temp.catalog_search_queued(kind,key)
 SELECT kind,key FROM main.catalog_search_pending WHERE 1 ORDER BY kind,key LIMIT ?
 ON CONFLICT(kind,key) DO NOTHING`

// sqliteSearchQueue holds the statements that rebuild one batch of queued
// keys: every queue row with an id up to ?1.
var sqliteSearchQueue = func() (q struct {
	claim                       string
	titles, franchises, impacts []string
	done                        []string
}) {
	// Rows with an id up to ?1 are exactly the batch: every earlier batch
	// left the queue with its rebuild (q.done). NOT INDEXED makes each
	// statement read that range of ids. Through the queue's (kind,key)
	// index it walked every key of the kind still queued, for every
	// statement of every batch: quadratic in the keys one commit queued.
	const queue = "temp.catalog_search_queued q NOT INDEXED"
	queued := func(kind string) string {
		return " IN (SELECT q.key FROM " + queue + " WHERE q.kind='" + kind + "' AND q.id<=?1)"
	}
	// The batch drives each statement: its keys are probed in the lexeme
	// and posting indexes that lead with the key. A connection rebuilds its
	// keys without a live catalog, as the fill's SQLite callbacks do; the
	// lexeme index is created with its table and the tier swap leaves it.
	// The posting index that leads with the key is the only one a key can
	// be probed in, under either posting table (catalog_search_postings_key
	// before catalog_search_rank_order, catalog_search_postings_entry after),
	// so it is not named.
	c := &Catalog{}
	lexemes := "catalog_search_lexemes n" + c.indexedBy("sqlite_autoindex_catalog_search_lexemes_1")
	postings := ""
	const searchable = "t.adult=0 AND t.type IN ('movie','show','season','episode')"
	q.claim = fmt.Sprintf(`SELECT COALESCE(MAX(id),0),COALESCE(SUM(kind='title'),0),
 COALESCE(SUM(kind='franchise'),0),COALESCE(SUM(kind='impact'),0)
 FROM (SELECT id,kind FROM temp.catalog_search_queued ORDER BY id LIMIT %d)`, storedLexiconBatch)

	// A title's alternate names are numbered in the order they were written
	// (their rowids): the IDs order a field's names, and so decide which
	// alternates make the search name limit. Its own names have a field
	// each, so their order does not matter.
	names := `INSERT INTO catalog_search_lexemes(key,field,name,words)
SELECT key,field,name,ether_lexeme_words(name) FROM (
 SELECT t.key AS key,n.field AS field,CASE n.field WHEN 0 THEN t.title WHEN 1 THEN t.original_title
  WHEN 2 THEN t.english_title ELSE t.collection_name END AS name,0 AS written
 FROM ` + queue + ` CROSS JOIN catalog_titles t ON t.key=q.key
 CROSS JOIN (SELECT 0 AS field UNION ALL SELECT 1 UNION ALL SELECT 2 UNION ALL SELECT 4) n
 WHERE q.kind='title' AND q.id<=?1 AND ` + searchable + `
 UNION ALL
 SELECT a.key,3,a.title,a.rowid
 FROM ` + queue + ` CROSS JOIN catalog_titles t ON t.key=q.key
 CROSS JOIN catalog_alt_titles a ON a.key=t.key
 WHERE q.kind='title' AND q.id<=?1 AND ` + searchable + `
) AS names WHERE name<>'' ORDER BY written
ON CONFLICT(key,field,name) DO NOTHING`
	// A title's searched names are fields 0 to 3. Named one by one they are
	// point lookups under the title's key. As a range (field<4) the plan
	// reads the same rows, but the route sweep sizes a sort fed by an index
	// range at the whole table, and would hold every stored name in the
	// library against each title a request writes.
	remove, upsert := storedPostingsChanges(postings, queued("title"),
		projectStoredPostingsOf(queued("title"), lexemes, " CROSS JOIN catalog_titles t ON t.key=n.key", "n.field IN (0,1,2,3)", false, false), false, false)
	q.titles = []string{names, remove, upsert}

	names = `INSERT INTO catalog_search_lexemes(key,field,name,words)
SELECT f.collection_id,5,f.name,ether_lexeme_words(f.name)
FROM ` + queue + ` CROSS JOIN catalog_franchises f ON f.collection_id=q.key
WHERE q.kind='franchise' AND q.id<=?1 AND f.member_count>=2 AND f.name<>''
ON CONFLICT(key,field,name) DO NOTHING`
	remove, upsert = storedPostingsChanges(postings, queued("franchise"),
		projectStoredPostings(queued("franchise"), lexemes, "", true, false), true, false)
	q.franchises = []string{names, remove, upsert}

	impact := "(SELECT " + searchImpactBand("t") + "," + searchImpactRank("t") + ",t.year," + searchPostingUndated("t") +
		" FROM catalog_titles t WHERE t.key=catalog_search_postings.key)"
	q.impacts = []string{`UPDATE catalog_search_postings` + postings + ` SET (band,impact,year,undated)=` + impact + `
WHERE key` + queued("impact") + ` AND substr(gram,1,2)<>'f:' AND (band,impact,year,undated) IS DISTINCT FROM ` + impact + `
AND EXISTS(SELECT 1 FROM catalog_titles t WHERE t.key=catalog_search_postings.key)`}

	q.done = []string{
		`DELETE FROM main.catalog_search_pending WHERE (kind,key) IN (
 SELECT q.kind,q.key FROM temp.catalog_search_queued q WHERE q.id<=?1)`,
		`DELETE FROM temp.catalog_search_queued WHERE id<=?1`,
	}
	return q
}()

// drainSQLiteSearchQueue rebuilds the stored names and postings of the keys
// queued on this connection, a batch at a time, and takes each batch off
// both queues with its rebuild.
func drainSQLiteSearchQueue(ctx context.Context, conn store.SQLiteWorkConn) error {
	q := &sqliteSearchQueue
	var claim [4]int64
	for {
		if _, err := conn.Ints(ctx, q.claim, claim[:]); err != nil {
			return err
		}
		high := claim[0]
		if high == 0 {
			return nil
		}
		for i, statements := range [][]string{q.titles, q.franchises, q.impacts, q.done} {
			if i < 3 && claim[i+1] == 0 {
				continue
			}
			for _, statement := range statements {
				if _, err := conn.Exec(ctx, statement, high); err != nil {
					return err
				}
			}
		}
	}
}
