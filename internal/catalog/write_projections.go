package catalog

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

const sqliteBulkSeasonGuard = "catalog_bulk_season_guard"
const sqliteBulkSeasonIdle = "NOT EXISTS (SELECT 1 FROM " + sqliteBulkSeasonGuard + ")"
const sqliteProjectionNow = "CAST(strftime('%s','now') AS INTEGER)"

func init() {
	const component = "catalog_write_projections"
	store.RegisterAfter(component, "catalog", "catalog_season_sort", "catalog_episode_show_sort")
	store.Register(component, 1, sqliteWriteProjectionTriggers(""))
	store.RegisterDialect(component, 1, store.Postgres, "SELECT 1;")
	store.Register(component, 2, "CREATE TABLE "+sqliteBulkSeasonGuard+" (id INTEGER PRIMARY KEY);"+
		sqliteWriteProjectionTriggers(" AND "+sqliteBulkSeasonIdle))
	store.RegisterDialect(component, 2, store.Postgres, "SELECT 1;")
	store.Register(component, 3, `
DROP TRIGGER catalog_episode_show_sort_insert;
DROP TRIGGER catalog_episode_show_sort_reparent;
`+sqliteEpisodeShowSortChildren(" AND "+sqliteBulkSeasonIdle))
	store.RegisterDialect(component, 3, store.Postgres, "SELECT 1;")
	store.Register(component, 4, `
DROP TRIGGER catalog_show_episodes_insert;
DROP TRIGGER catalog_show_episodes_delete;
DROP TRIGGER catalog_show_episodes_update;
DROP TRIGGER catalog_show_episode_ratings_insert;
DROP TRIGGER catalog_show_episode_ratings_delete;
DROP TRIGGER catalog_show_episode_ratings_update;
`+sqliteShowEpisodeCountTriggers(" AND "+sqliteBulkSeasonIdle)+
		sqliteShowEpisodeRatingTriggers(" AND "+sqliteBulkSeasonIdle))
	store.RegisterDialect(component, 4, store.Postgres, "SELECT 1;")
	store.Register(component, 5, "SELECT 1;") // SQLite already guards the write.
	store.RegisterDialect(component, 5, store.Postgres, `
CREATE OR REPLACE FUNCTION catalog_refresh_show_added(k BIGINT) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
 -- Serialize with other episodes of the same show before reading its dates.
 PERFORM 1 FROM catalog_titles WHERE key=k AND type='show' FOR UPDATE;
 WITH refreshed AS MATERIALIZED (
  SELECT t.key, COALESCE((
   SELECT e.released_ts FROM catalog_titles e
   WHERE e.type='episode' AND e.show_key=t.key AND e.release_known=1
    AND e.released_ts<=EXTRACT(EPOCH FROM CURRENT_TIMESTAMP)
   ORDER BY e.released_ts DESC LIMIT 1
  ), t.released_ts) AS added
  FROM catalog_titles t WHERE t.type='show' AND t.key=k
 )
 UPDATE catalog_titles t SET show_added_ts=refreshed.added
 FROM refreshed WHERE t.key=refreshed.key AND t.show_added_ts IS DISTINCT FROM refreshed.added;
END $$;
`)
	store.Register(component, 6, `
DROP TRIGGER catalog_season_sort_insert;
DROP TRIGGER catalog_season_sort_delete;
DROP TRIGGER catalog_season_sort_update;
DROP TRIGGER catalog_show_added_insert;
DROP TRIGGER catalog_show_added_delete;
DROP TRIGGER catalog_show_added_update;
`+sqliteDateProjectionTriggers(" AND "+sqliteBulkSeasonIdle))
	store.RegisterDialect(component, 6, store.Postgres, "SELECT 1;")
	// Version 7 moves the season dates, the series date and the episodes'
	// series sort title to commit-time work (title_queues.go). DDL only:
	// what the old triggers wrote is current, and the new ones queue
	// only what later writes change.
	store.Register(component, 7, "")
	store.RegisterSQLiteApply(component, 7, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, sqliteTitleQueueTriggers())
		return err
	})
	pending, repair := store.SQLiteKeyWorkRepair(seasonSortWork, showAddedWork, episodeShowSortWork)
	store.RegisterSQLiteRepair(component, 7, pending, repair)
	store.RegisterLocalTable(sqliteBulkSeasonGuard)
}

func sqliteWriteProjectionTriggers(bulkGuard string) string {
	return `
DROP TRIGGER catalog_season_sort_insert;
DROP TRIGGER catalog_season_sort_delete;
DROP TRIGGER catalog_season_sort_update;
DROP TRIGGER catalog_show_added_insert;
DROP TRIGGER catalog_show_added_delete;
DROP TRIGGER catalog_show_added_update;
` + sqliteDateProjectionTriggers(bulkGuard) + `
DROP TRIGGER catalog_rank_update;
` + guardedRankUpdateTrigger()
}

func sqliteDateProjectionTriggers(bulkGuard string) string {
	added, premiere := sqliteSeasonSortDates(sqliteProjectionNow)
	seasonChanged := " AND (season_added_ts IS NOT " + added + " OR season_premiere_ts IS NOT " + premiere + ")"
	const seasonColumns = "type,show_key,season,released_ts,adult,release_epoch"
	return sqliteSeasonSortTriggers("season_added_ts="+added+",season_premiere_ts="+premiere, seasonColumns, seasonChanged, bulkGuard) +
		guardedShowAddedTriggers(sqliteProjectionNow, bulkGuard)
}

// sqliteSeasonSortDates and sqliteShowAddedDate look among the episodes of one
// season or series. The + keeps SQLite from walking an index in date order
// instead, through the episodes of the whole library: without statistics, as on
// a new server, it takes that for the shorter way. Naming the index would fail
// while an upgrade has renamed it.
func sqliteSeasonSortDates(now string) (added, premiere string) {
	const scope = " FROM catalog_titles e WHERE e.type='episode' AND likelihood(e.show_key=catalog_titles.show_key, 0.000001) AND e.season=catalog_titles.season"
	aired := " AND e.release_known=1 AND +e.released_ts<=" + now
	return "COALESCE((SELECT e.released_ts" + scope + aired + " ORDER BY +e.released_ts DESC LIMIT 1" +
			"), CASE WHEN catalog_titles.release_known=1 AND catalog_titles.released_ts<=" + now + " THEN catalog_titles.released_ts END,0)",
		"COALESCE(CASE WHEN catalog_titles.release_known=1 THEN catalog_titles.released_ts END," +
			"(SELECT e.released_ts" + scope + aired + " AND e.adult=0 ORDER BY +e.released_ts ASC LIMIT 1),0)"
}

// Importing older episodes rarely changes the indexed date on their parent.
// SQLite rewrites index entries when an UPDATE assigns their columns, even
// if the computed value stayed the same.
func sqliteShowAddedDate(now string) string {
	return "COALESCE((SELECT e.released_ts FROM catalog_titles e WHERE e.type='episode'" +
		" AND likelihood(e.show_key=catalog_titles.key, 0.000001) AND e.release_known=1 AND +e.released_ts<=" + now +
		" ORDER BY +e.released_ts DESC LIMIT 1), released_ts)"
}

func guardedShowAddedTriggers(now, bulkGuard string) string {
	const oldShow = "CASE WHEN OLD.type='show' THEN OLD.key WHEN OLD.type='episode' THEN OLD.show_key END"
	const newShow = "CASE WHEN NEW.type='show' THEN NEW.key WHEN NEW.type='episode' THEN NEW.show_key END"
	date := sqliteShowAddedDate(now)
	refresh := func(where string) string {
		return "UPDATE catalog_titles SET show_added_ts=" + date + " WHERE type='show' AND " + where + bulkGuard + " AND show_added_ts IS NOT " + date + ";"
	}
	return `
CREATE TRIGGER catalog_show_added_insert AFTER INSERT ON catalog_titles
WHEN NEW.type IN ('show','episode') BEGIN ` + refresh("key="+newShow) + ` END;
CREATE TRIGGER catalog_show_added_delete AFTER DELETE ON catalog_titles
WHEN OLD.type='episode' BEGIN ` + refresh("key=OLD.show_key") + ` END;
CREATE TRIGGER catalog_show_added_update AFTER UPDATE OF type,show_key,released_ts,release_epoch ON catalog_titles
WHEN ` + oldShow + ` IS NOT ` + newShow + ` OR OLD.type IS NOT NEW.type OR OLD.released_ts IS NOT NEW.released_ts OR OLD.release_known IS NOT NEW.release_known
BEGIN ` + refresh("key IN ("+oldShow+","+newShow+")") + ` END;
`
}

// A summary or detail UPSERT assigns each watched column. Only a changed
// projection needs to write the rank row and its covering indexes.
func guardedRankUpdateTrigger() string {
	var changed []string
	for _, column := range strings.Split(rankWatched, ",") {
		column = strings.TrimSpace(column)
		changed = append(changed, "OLD."+column+" IS NOT NEW."+column)
	}
	return `CREATE TRIGGER catalog_rank_update AFTER UPDATE OF ` + rankWatched + ` ON catalog_titles
WHEN (NEW.type IN ('movie','show') OR OLD.type IN ('movie','show')) AND (` + strings.Join(changed, " OR ") + `) BEGIN
 DELETE FROM catalog_rank_a WHERE key=OLD.key AND NEW.type NOT IN ('movie','show') AND EXISTS (SELECT 1 FROM catalog_meta WHERE k='rank_side' AND v='a');
 DELETE FROM catalog_rank_b WHERE key=OLD.key AND NEW.type NOT IN ('movie','show') AND EXISTS (SELECT 1 FROM catalog_meta WHERE k='rank_side' AND v='b');
 ` + rankUpsert("a", "NEW") + `
 ` + rankUpsert("b", "NEW") + `
 ` + rankPending("NEW") + `
END;`
}
