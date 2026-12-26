package catalog

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/store"
)

const (
	pendingTitleDeltaQueue  = "catalog_tally_pending_title_delta"
	tallyUnairedPendingWork = 3
)

// A release-stage transition changes the pending marker immediately, so the
// genre, country and studio triggers still see the right membership. Capture
// the old and new dimensions at each transition, then expand those snapshots
// at commit. This keeps the tally fanout out of the prepared title upsert.
var pendingTitleDeltaWork = store.SQLiteKeyWork{
	Name:    "pending title tally changes",
	Queue:   pendingTitleDeltaQueue,
	Columns: []string{"event"},
	Tables:  []string{"catalog_titles"},
	Apply: func(ctx context.Context, conn store.SQLiteWorkConn, high int64) error {
		changes := `WITH changes AS MATERIALIZED (
 SELECT * FROM ` + pendingTitleDeltaQueue + ` WHERE event IN (
 SELECT event FROM ` + store.SQLiteKeyQueued(pendingTitleDeltaQueue) + ` WHERE id<=?1)
 ) `
		if _, err := conn.Exec(ctx, changes+`INSERT INTO catalog_browse_tally_delta(type,genre,rating_rank,d)
 SELECT type,'',rating_rank,sign FROM changes
 UNION ALL SELECT c.type,g.value,c.rating_rank,c.sign FROM changes c CROSS JOIN json_each(c.genres) g`, high); err != nil {
			return err
		}
		_, err := conn.Exec(ctx, changes+`INSERT INTO catalog_facet_tally_delta(type,facet,value,rating_rank,d)
 SELECT type,'first',bucket,rating_rank,sign FROM changes
 UNION ALL SELECT type,'year',CAST(year AS TEXT),rating_rank,sign FROM changes WHERE year>0
 UNION ALL SELECT c.type,'country',g.value,c.rating_rank,c.sign FROM changes c CROSS JOIN json_each(c.countries) g
 UNION ALL SELECT c.type,'studio',g.value,c.rating_rank,c.sign FROM changes c CROSS JOIN json_each(c.studios) g`, high)
		return err
	},
}

func sqlitePendingTitleWorkSchema() string {
	capture := func(alias, sign, condition string) string {
		return `INSERT INTO catalog_tally_pending_title_change(key,type,content_rating_rank,year,sort_title,sign)
 SELECT ` + alias + `key,` + alias + `type,` + alias + `content_rating_rank,` + alias + `year,` + alias + `sort_title,` + sign + ` WHERE ` + condition + `;`
	}
	parentInsert := episodeParentWork.EnqueueWhen("NEW.type='show'", "NEW.key")
	parentUpdate := episodeParentWork.EnqueueWhen("OLD.type='show' AND (OLD.key<>NEW.key OR NEW.type<>'show')", "OLD.key") + parentInsert
	return `
CREATE TABLE ` + pendingTitleDeltaQueue + `(
 event INTEGER PRIMARY KEY, type TEXT NOT NULL, rating_rank INTEGER NOT NULL, year INTEGER NOT NULL, bucket TEXT NOT NULL,
 sign INTEGER NOT NULL, genres TEXT NOT NULL, countries TEXT NOT NULL, studios TEXT NOT NULL);
CREATE VIEW catalog_tally_pending_title_change AS
 SELECT key,type,content_rating_rank,year,sort_title,0 AS sign FROM catalog_titles WHERE false;
CREATE TRIGGER catalog_tally_pending_title_change INSTEAD OF INSERT ON catalog_tally_pending_title_change BEGIN
 INSERT INTO ` + pendingTitleDeltaQueue + `(type,rating_rank,year,bucket,sign,genres,countries,studios)
 SELECT NEW.type,NEW.content_rating_rank,NEW.year,` + jumpBucketSQL("NEW.") + `,NEW.sign,
  (SELECT json_group_array(g.genre) FROM catalog_genres g WHERE g.key=NEW.key AND g.genre<>''),
  (SELECT json_group_array(c.country) FROM catalog_countries c WHERE c.key=NEW.key AND c.country<>''),
  (SELECT json_group_array(s.studio) FROM catalog_studios s WHERE s.key=NEW.key AND s.studio<>'');
END;
DROP TRIGGER catalog_tally_pending_title_insert;
DROP TRIGGER catalog_tally_pending_title_delete;
DROP TRIGGER catalog_tally_pending_title_update;
` + sqliteTallyPendingTitleTriggers(capture, parentInsert, parentUpdate)
}

func init() {
	// The replacement triggers use the episode parent queue introduced by
	// the unaired writer migration. Leave the original pending migration
	// intact so an existing database can install the queue and switch over.
	store.Register(tallyUnairedComponent, tallyUnairedPendingWork, "SELECT 1;")
	store.RegisterDialect(tallyUnairedComponent, tallyUnairedPendingWork, store.SQLite, sqlitePendingTitleWorkSchema())
	store.RegisterLocalTable(pendingTitleDeltaQueue)
	pendingTitleDeltaWork.Register()
	pending, repair := store.SQLiteKeyWorkRepair(pendingTitleDeltaWork)
	store.RegisterSQLiteRepair(tallyUnairedComponent, tallyUnairedPendingWork, pending, repair)
	store.RegisterRestore(pendingTitleDeltaQueue, func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			if store.RestoreDialect(ctx) != store.SQLite {
				return nil
			}
			var exists bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM sqlite_schema WHERE type='table' AND name=?)`, pendingTitleDeltaQueue).Scan(&exists); err != nil || !exists {
				return err
			}
			// Restored titles and the release staging pass already account
			// for these changes. Local events from the old target are stale.
			_, err := tx.ExecContext(ctx, "DELETE FROM "+pendingTitleDeltaQueue)
			return err
		}, nil
	}, pendingTitleDeltaQueue)
}
