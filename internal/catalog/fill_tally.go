package catalog

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/store"
)

const fillTallyKeys = "catalog_fill_tally_keys"

func init() {
	const component = "catalog_fill_tally"
	store.RegisterAfter(component, "catalog", "catalog_stats_sqlite_fold")
	store.Register(component, 1, "SELECT 1;")
	store.RegisterDialect(component, 1, store.SQLite, `
CREATE TABLE `+fillTallyKeys+` (key INTEGER PRIMARY KEY);
DROP TRIGGER catalog_stats_tally_title_insert;
CREATE TRIGGER catalog_stats_tally_title_insert AFTER INSERT ON catalog_titles
WHEN `+outsideFillTally("NEW.")+` BEGIN `+statsTitleDelta("NEW.", "1")+` END;
DROP TRIGGER catalog_browse_tally_title_insert;
CREATE TRIGGER catalog_browse_tally_title_insert AFTER INSERT ON catalog_titles
WHEN `+outsideFillTally("NEW.")+` BEGIN `+browseTitleDelta("NEW.", "1")+` END;
DROP TRIGGER catalog_browse_tally_genre_insert;
CREATE TRIGGER catalog_browse_tally_genre_insert AFTER INSERT ON catalog_genres
WHEN `+outsideFillTally("NEW.")+` BEGIN `+browseGenreDelta("NEW.", "1")+` END;
DROP TRIGGER catalog_browse_tally_genre_delete;
CREATE TRIGGER catalog_browse_tally_genre_delete AFTER DELETE ON catalog_genres
WHEN `+outsideFillTally("OLD.")+` BEGIN `+browseGenreDelta("OLD.", "-1")+` END;`)
	store.RegisterLocalTable(fillTallyKeys)
}

func outsideFillTally(alias string) string {
	return "NOT EXISTS (SELECT 1 FROM " + fillTallyKeys + " WHERE key=" + alias + "key)"
}

func beginFillTally(ctx context.Context, tx *sql.Tx, keys []int64) error {
	args := make([]any, len(keys))
	for i, key := range keys {
		args[i] = key
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO "+fillTallyKeys+"(key) VALUES "+valueRows(len(keys), 1), args...)
	return err
}

// The marked keys are new export summaries, with no detail or home-release
// writes in the chunk. Count the final genres, including any that survived a
// prior title deletion. Write one row per bucket with the usual revision
// trigger on the dashboard tally. The browse tally still uses its delta fold.
func finishFillTally(ctx context.Context, tx *sql.Tx) error {
	const titles = " FROM " + fillTallyKeys + " k CROSS JOIN catalog_titles t ON t.key=k.key"
	for _, query := range []string{
		`INSERT INTO catalog_stats_tally(kind,browsable,home,year_pending,n)
 SELECT t.type,t.browsable,` + statsHomeSQL("t.") + `,` + statsYearSQL("t.") + `,COUNT(*)` + titles + `
 GROUP BY 1,2,3,4
 ON CONFLICT(kind,browsable,home,year_pending) DO UPDATE SET n=catalog_stats_tally.n+excluded.n`,
		`INSERT INTO catalog_browse_tally_delta(type,genre,rating_rank,d)
 SELECT t.type,'',t.content_rating_rank,COUNT(*)` + titles + ` WHERE ` + tallyMemberSQL("t.") + `
 GROUP BY t.type,t.content_rating_rank
 UNION ALL
 SELECT t.type,g.genre,t.content_rating_rank,COUNT(*)` + titles + `
 CROSS JOIN catalog_genres g ON g.key=t.key WHERE g.genre<>'' AND ` + tallyMemberSQL("t.") + `
 GROUP BY t.type,g.genre,t.content_rating_rank`,
		"DELETE FROM " + fillTallyKeys,
	} {
		if _, err := tx.ExecContext(ctx, query); err != nil {
			return err
		}
	}
	return nil
}
