package catalog

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Postings carry their title's stored rank from the write that indexes them,
// follow a change of the title's rank, and the upgrade backfill ranks
// postings written before the column existed.
func TestStoredSearchRankIsWrittenKeptAndBackfilled(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	released := c.now().Add(-72 * time.Hour)
	titles := []core.Title{
		{Key: core.MovieKey(41), Type: core.TypeMovie, Title: "Rank Zero", Released: released},
		{Key: core.MovieKey(42), Type: core.TypeMovie, Title: "Rank Some", Released: released, Popularity: 7, VoteCount: 30},
		{Key: core.MovieKey(43), Type: core.TypeMovie, Title: "Rank Top", Released: released, Popularity: 900, VoteCount: 90000},
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	check := func(when string) {
		t.Helper()
		for _, title := range titles {
			want := quantizeSearchImpactRank(title.Popularity, title.VoteCount)
			var wrong, total int
			if err := c.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(CASE WHEN impact<>? THEN 1 ELSE 0 END),0),COUNT(*)
				FROM catalog_search_postings WHERE key=? AND substr(gram,1,2)<>'f:'`, want, title.Key).Scan(&wrong, &total); err != nil {
				t.Fatal(err)
			}
			if total == 0 || wrong != 0 {
				t.Fatalf("%s: %s has %d of %d postings without rank %d", when, title.Title, wrong, total, want)
			}
		}
	}
	check("written")

	titles[0].Popularity, titles[0].VoteCount = 50, 2000
	if err := c.upsertMany(ctx, titles[:1], upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	check("after a popularity change")

	if store.DialectOf(c.db) == store.SQLite {
		// Only the older table can hold postings without a rank.
		postingsByRowid(t, c)
	}
	if _, err := c.db.ExecContext(ctx, `UPDATE catalog_search_postings SET impact=0`); err != nil {
		t.Fatal(err)
	}
	chunk := rankStoredPostingsChunks(store.DialectOf(c.db))
	for cursor, chunks := "", 0; ; chunks++ {
		if chunks > 10 {
			t.Fatal("the backfill did not finish")
		}
		tx, err := c.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		next, done, err := chunk(ctx, tx, cursor)
		if err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if done {
			break
		}
		cursor = next
	}
	check("backfilled")
}

// An existing SQLite posting table moves into the rank-ordered table online:
// writes made during the copy reach the new table, the exchange keeps every
// row, and the moved table is written and searched as a new one is.
func TestSQLitePostingsMoveIntoRankOrder(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.SQLite {
		t.Skip("SQLite posting table")
	}
	ctx := t.Context()
	released := c.now().Add(-72 * time.Hour)
	var titles []core.Title
	for i := range 40 {
		titles = append(titles, core.Title{Key: core.MovieKey(int64(500 + i)), Type: core.TypeMovie,
			Title: fmt.Sprintf("Moving Picture %d", i), Released: released, Popularity: float64(i), VoteCount: i * 10})
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	postingsByRowid(t, c)
	before := postingRows(t, c, "catalog_search_postings")
	step := func(cursor string) (string, bool) {
		t.Helper()
		tx, err := c.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		next, done, err := rebuildSQLitePostings(ctx, tx, cursor)
		if err != nil {
			t.Fatalf("%s: %v", cursor, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return next, done
	}
	cursor, _ := step("")
	cursor, _ = step(cursor) // start
	cursor, _ = step(cursor) // the first copy
	// Writes during the copy: a rename, a new title, a rank change and a
	// removal.
	titles[0].Title = "Renamed Moving Picture"
	titles[1].Popularity, titles[1].VoteCount = 800, 50000
	added := core.Title{Key: core.MovieKey(900), Type: core.TypeMovie, Title: "Moving Late", Released: released}
	if err := c.upsertMany(ctx, []core.Title{titles[0], titles[1], added}, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.ExecContext(ctx, `DELETE FROM catalog_titles WHERE key=?`, titles[2].Key); err != nil {
		t.Fatal(err)
	}
	for cursor != "exchange" {
		cursor, _ = step(cursor)
	}
	if old, next := postingRows(t, c, "catalog_search_postings"), postingRows(t, c, postingsNext); old != next {
		t.Fatalf("the new table differs before the exchange:\nold  %s\nnext %s", old, next)
	}
	if postingRows(t, c, "catalog_search_postings") == before {
		t.Fatal("the writes during the copy changed no posting")
	}
	moved := postingRows(t, c, "catalog_search_postings")
	for done := false; !done; {
		cursor, done = step(cursor)
	}
	if ddl, err := sqliteTableSQLDB(c, "catalog_search_postings"); err != nil || !strings.Contains(ddl, "WITHOUT ROWID") {
		t.Fatalf("not moved: %q %v", ddl, err)
	}
	if ddl, _ := sqliteTableSQLDB(c, postingsRetired); ddl != "" {
		t.Fatal("the retired table is left")
	}
	if got := postingRows(t, c, "catalog_search_postings"); got != moved {
		t.Fatal("the exchange changed the postings")
	}
	// The moved table is written and searched.
	titles[3].Title = "Moved Picture"
	if err := c.upsertMany(ctx, titles[3:4], upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	page, _, err := c.StoredRootSearchPage(core.WithSearchLocalOnly(ctx), "moved", []core.MediaType{core.TypeMovie},
		[]core.Filter{{Type: core.TypeMovie}}, core.SearchPageOrder{}, 0, 5, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].Key != titles[3].Key {
		t.Fatalf("search after the move = %+v", page.Items)
	}
}

func sqliteTableSQLDB(c *Catalog, name string) (string, error) {
	tx, err := c.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	return sqliteTableSQL(context.Background(), tx, name)
}

func postingRows(t *testing.T, c *Catalog, table string) string {
	t.Helper()
	var out string
	if err := c.db.QueryRowContext(t.Context(), `SELECT COALESCE(group_concat(r,'|'),'') FROM (SELECT gram||','||key||','||tier||','||impact||','||kind||','||year||','||undated||','||band AS r FROM `+
		table+` ORDER BY gram,key)`).Scan(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

// postingsByRowid gives the SQLite postings the table an earlier beta created.
func postingsByRowid(t *testing.T, c *Catalog) {
	t.Helper()
	if _, err := c.db.ExecContext(t.Context(), `
PRAGMA legacy_alter_table=ON;
CREATE TABLE old_postings (gram TEXT NOT NULL,key BIGINT NOT NULL,tier INTEGER NOT NULL,kind TEXT NOT NULL,
 year INTEGER NOT NULL,undated INTEGER NOT NULL,band INTEGER NOT NULL,impact INTEGER NOT NULL DEFAULT 0,PRIMARY KEY(gram,key));
INSERT INTO old_postings(gram,key,tier,kind,year,undated,band,impact) SELECT gram,key,tier,kind,year,undated,band,impact FROM catalog_search_postings;
`+postingsDropTriggers+`
DROP TABLE catalog_search_postings;
ALTER TABLE old_postings RENAME TO catalog_search_postings;
CREATE INDEX catalog_search_postings_key ON catalog_search_postings(key,gram,tier);
CREATE INDEX catalog_search_postings_impact ON catalog_search_postings(gram,band DESC,tier,key,kind,year);
`+sqliteStoredPostingTriggers+`
PRAGMA legacy_alter_table=OFF;`); err != nil {
		t.Fatal(err)
	}
}
