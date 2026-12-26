package catalog

import (
	"context"
	"database/sql"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

const seasonSortIndexes = `
CREATE INDEX catalog_season_added_asc ON catalog_titles(season_added_ts,key) WHERE type='season' AND adult=0;
CREATE INDEX catalog_season_added_desc ON catalog_titles(season_added_ts DESC,key) WHERE type='season' AND adult=0;
CREATE INDEX catalog_season_premiere_asc ON catalog_titles((season_premiere_ts=0),season_premiere_ts,key DESC) WHERE type='season' AND adult=0;
CREATE INDEX catalog_season_premiere_desc ON catalog_titles((season_premiere_ts=0),season_premiere_ts DESC,key) WHERE type='season' AND adult=0;
CREATE INDEX catalog_season_air_cursor ON catalog_titles(released_ts,key DESC) WHERE type='season' AND release_known=1;
`

// Keep the explicit premiere, including future dates in owned libraries.
// Undated seasons (notably Specials) derive their premiere from non-adult
// aired episodes. Date added uses the last aired episode regardless of adult
// status, as in seasonAddedDateSQL.
func seasonSortValues(asOf string) string {
	added, premiere := seasonSortDates(asOf)
	return "season_added_ts=" + added + ",season_premiere_ts=" + premiere
}

func seasonSortDates(asOf string) (added, premiere string) {
	return seasonAddedDateSQL("catalog_titles", asOf),
		"COALESCE(CASE WHEN catalog_titles.release_known=1 THEN catalog_titles.released_ts END," +
			"(SELECT air_ep.released_ts" + seasonEpisodes("catalog_titles") +
			" AND air_ep.adult=0 AND air_ep.release_known=1 AND air_ep.released_ts<=" + asOf +
			" ORDER BY air_ep.released_ts LIMIT 1),0)"
}

func init() {
	const component = "catalog_season_sort"
	store.RegisterAfter(component, "catalog")
	const sqliteNow = "CAST(strftime('%s','now') AS INTEGER)"
	const pgNow = "EXTRACT(EPOCH FROM CURRENT_TIMESTAMP)"
	const cols = "type,show_key,season,released_ts,adult"
	store.RegisterRestore(component, func(ctx context.Context, _ *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		if store.RestoreSourceVersion(ctx, component) >= 1 {
			return nil, nil
		}
		return func(ctx context.Context, tx *sql.Tx) error {
			asOf := sqliteNow
			if store.RestoreDialect(ctx) == store.Postgres {
				asOf = pgNow
			}
			_, err := tx.ExecContext(ctx, seasonSortRebuild(asOf))
			return err
		}, nil
	})
	sqliteTriggers := sqliteSeasonSortTriggers(seasonSortValues(sqliteNow), cols, "", "")
	// The dates read every season's episodes, so they are filled after the
	// server listens, and the indexes on them built after that. Season
	// sorts compute the dates until then (indexedBrowseSort).
	store.Register(component, 1, seasonSortColumns("INTEGER")+sqliteTriggers+store.BackfillPending(seasonSortBackfillComponent))
	store.RegisterRangeBackfill(seasonSortBackfillComponent, component, 1, "catalog_titles", "key", 500,
		[]string{"UPDATE catalog_titles SET " + seasonSortValues(sqliteNow) + " WHERE $range AND type='season'"},
		[]string{"UPDATE catalog_titles SET " + seasonSortValues(pgNow) + " WHERE $range AND type='season'"})
	const indexes = "catalog_season_sort_indexes"
	store.Register(indexes, 1, strings.ReplaceAll(seasonSortIndexes, "CREATE INDEX ", "CREATE INDEX IF NOT EXISTS "))
	store.RegisterAfterVersion(indexes, 1, seasonSortBackfillComponent, 1)

	// Version 2 added competing catalogue indexes on staging. Reserve that
	// version and remove them when upgrading a database that applied it.
	store.Register(component, 2, "SELECT 1;")
	const dropIndexes = `
DROP INDEX IF EXISTS catalog_season_sort_parent;
DROP INDEX IF EXISTS catalog_season_sort_episode_date;
DROP INDEX IF EXISTS catalog_season_sort_public_episode_date;
`
	store.Register(component, 3, dropIndexes+`
DROP TRIGGER catalog_season_sort_insert;
DROP TRIGGER catalog_season_sort_delete;
DROP TRIGGER catalog_season_sort_update;
`+sqliteTriggers)
	store.RegisterDialect(component, 3, store.Postgres, dropIndexes)
	pgTriggers := `
CREATE FUNCTION catalog_season_sort_change() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE old_show BIGINT; old_season INTEGER; new_show BIGINT; new_season INTEGER; season_key BIGINT;
BEGIN
 IF TG_OP='UPDATE' AND (OLD.type,OLD.show_key,OLD.season,OLD.released_ts,OLD.release_known,OLD.adult)
     IS NOT DISTINCT FROM (NEW.type,NEW.show_key,NEW.season,NEW.released_ts,NEW.release_known,NEW.adult) THEN RETURN NULL; END IF;
 IF TG_OP<>'INSERT' AND OLD.type IN ('season','episode') THEN old_show := OLD.show_key; old_season := OLD.season; END IF;
 IF TG_OP<>'DELETE' AND NEW.type IN ('season','episode') THEN new_show := NEW.show_key; new_season := NEW.season; END IF;
 FOR season_key IN SELECT key FROM catalog_titles WHERE type='season' AND
    ((show_key=old_show AND season=old_season) OR (show_key=new_show AND season=new_season))
    ORDER BY key FOR NO KEY UPDATE
 LOOP
  UPDATE catalog_titles SET ` + seasonSortValues(pgNow) + ` WHERE key=season_key;
 END LOOP;
 RETURN NULL;
END $$;
CREATE TRIGGER catalog_season_sort_change AFTER INSERT OR DELETE OR UPDATE OF ` + cols + ` ON catalog_titles
 FOR EACH ROW EXECUTE FUNCTION catalog_season_sort_change();
`
	store.RegisterDialect(component, 1, store.Postgres, seasonSortColumns("BIGINT")+pgTriggers+store.BackfillPending(seasonSortBackfillComponent))
	store.RegisterPostgresApply(component, 1, func(ctx context.Context, tx *sql.Tx) error {
		// catalog/93's table rewrite fills both columns when it runs in the
		// same upgrade (pgRewriteSeeds); then only the indexes remain.
		seeded, err := catalogTitleColumnExists(ctx, tx, "season_added_ts")
		if err != nil {
			return err
		}
		schema := seasonSortColumns("BIGINT") + store.BackfillPending(seasonSortBackfillComponent)
		if seeded {
			schema = ""
		}
		_, err = tx.ExecContext(ctx, schema+pgTriggers)
		return err
	})
	// The row trigger refreshed the season once per inserted, deleted or
	// re-dated season and episode: a movie paid a season lookup, a new
	// season was written twice, and a season importing 40 episodes in one
	// transaction was rewritten 40 times. PostgreSQL now queues the
	// (show, season) pairs, from transition tables for INSERT and DELETE,
	// and a deferred trigger refreshes each affected season once at commit.
	// The fold plans its statements when it runs: a plan cached while the
	// catalogue was small would scan every title. DDL only.
	added, premiere := seasonSortDates(pgNow)
	store.Register(component, 4, "SELECT 1;")
	store.RegisterDialect(component, 4, store.Postgres, `
CREATE TABLE IF NOT EXISTS catalog_season_sort_pending (show_key BIGINT NOT NULL, season INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS catalog_season_sort_fold (xid BIGINT PRIMARY KEY);
CREATE OR REPLACE FUNCTION catalog_season_sort_queue() RETURNS void LANGUAGE sql AS $$
 INSERT INTO catalog_season_sort_fold(xid) VALUES (txid_current()) ON CONFLICT (xid) DO NOTHING
$$;
CREATE OR REPLACE FUNCTION catalog_season_sort_added() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
 INSERT INTO catalog_season_sort_pending(show_key,season)
 SELECT DISTINCT a.show_key, a.season FROM ether_season_sort_added a WHERE a.type IN ('season','episode');
 IF FOUND THEN PERFORM catalog_season_sort_queue(); END IF;
 RETURN NULL;
END $$;
CREATE OR REPLACE FUNCTION catalog_season_sort_removed() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
 INSERT INTO catalog_season_sort_pending(show_key,season)
 SELECT DISTINCT r.show_key, r.season FROM ether_season_sort_removed r WHERE r.type IN ('season','episode');
 IF FOUND THEN PERFORM catalog_season_sort_queue(); END IF;
 RETURN NULL;
END $$;
CREATE OR REPLACE FUNCTION catalog_season_sort_change() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
 IF (OLD.type,OLD.show_key,OLD.season,OLD.released_ts,OLD.release_known,OLD.adult)
     IS NOT DISTINCT FROM (NEW.type,NEW.show_key,NEW.season,NEW.released_ts,NEW.release_known,NEW.adult) THEN RETURN NULL; END IF;
 IF OLD.type IN ('season','episode') THEN
  INSERT INTO catalog_season_sort_pending(show_key,season) VALUES (OLD.show_key,OLD.season);
 END IF;
 IF NEW.type IN ('season','episode') AND (OLD.show_key,OLD.season,OLD.type) IS DISTINCT FROM (NEW.show_key,NEW.season,NEW.type) THEN
  INSERT INTO catalog_season_sort_pending(show_key,season) VALUES (NEW.show_key,NEW.season);
 END IF;
 PERFORM catalog_season_sort_queue();
 RETURN NULL;
END $$;
CREATE OR REPLACE FUNCTION catalog_season_sort_fold() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE seasons BIGINT[];
BEGIN
 DELETE FROM catalog_season_sort_fold WHERE xid=NEW.xid;
 EXECUTE $q$WITH q AS (DELETE FROM catalog_season_sort_pending RETURNING show_key,season)
  SELECT array_agg(s.key ORDER BY s.key) FROM catalog_titles s
  WHERE s.type='season' AND (s.show_key,s.season) IN (SELECT DISTINCT show_key,season FROM q)$q$ INTO seasons;
 IF seasons IS NULL THEN RETURN NULL; END IF;
 -- Lock in key order, as the row trigger did, so concurrent commits
 -- refreshing the same seasons cannot deadlock.
 EXECUTE $q$SELECT count(*) FROM (SELECT 1 FROM catalog_titles WHERE key=ANY($1) ORDER BY key FOR NO KEY UPDATE) l$q$ USING seasons;
 EXECUTE $q$UPDATE catalog_titles t SET season_added_ts=v.added, season_premiere_ts=v.premiere
  FROM (SELECT key, `+added+` AS added, `+premiere+` AS premiere FROM catalog_titles WHERE key=ANY($1)) v
  WHERE t.key=v.key AND (t.season_added_ts,t.season_premiere_ts) IS DISTINCT FROM (v.added,v.premiere)$q$ USING seasons;
 RETURN NULL;
END $$;
DROP TRIGGER IF EXISTS catalog_season_sort_change ON catalog_titles;
CREATE TRIGGER catalog_season_sort_change AFTER UPDATE OF `+cols+` ON catalog_titles
 FOR EACH ROW WHEN (OLD.type IN ('season','episode') OR NEW.type IN ('season','episode'))
 EXECUTE FUNCTION catalog_season_sort_change();
CREATE OR REPLACE TRIGGER catalog_season_sort_insert AFTER INSERT ON catalog_titles
 REFERENCING NEW TABLE AS ether_season_sort_added FOR EACH STATEMENT EXECUTE FUNCTION catalog_season_sort_added();
CREATE OR REPLACE TRIGGER catalog_season_sort_delete AFTER DELETE ON catalog_titles
 REFERENCING OLD TABLE AS ether_season_sort_removed FOR EACH STATEMENT EXECUTE FUNCTION catalog_season_sort_removed();
DROP TRIGGER IF EXISTS catalog_season_sort_fold ON catalog_season_sort_fold;
CREATE CONSTRAINT TRIGGER catalog_season_sort_fold AFTER INSERT ON catalog_season_sort_fold
 DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION catalog_season_sort_fold();`)
	// The fold's UPDATE joined catalog_titles to a subquery over itself.
	// PostgreSQL planned that join against every catalog_titles index at
	// each commit that touched a season or episode (40–260 ms to plan, under
	// 1 ms to run). One UPDATE over the season rows plans in a few ms.
	store.Register(component, 5, "SELECT 1;")
	store.RegisterDialect(component, 5, store.Postgres, `
CREATE OR REPLACE FUNCTION catalog_season_sort_fold() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE seasons BIGINT[];
BEGIN
 DELETE FROM catalog_season_sort_fold WHERE xid=NEW.xid;
 EXECUTE $q$WITH q AS (DELETE FROM catalog_season_sort_pending RETURNING show_key,season)
  SELECT array_agg(s.key ORDER BY s.key) FROM catalog_titles s
  WHERE s.type='season' AND (s.show_key,s.season) IN (SELECT DISTINCT show_key,season FROM q)$q$ INTO seasons;
 IF seasons IS NULL THEN RETURN NULL; END IF;
 -- Lock in key order, as the row trigger did, so concurrent commits
 -- refreshing the same seasons cannot deadlock.
 EXECUTE $q$SELECT count(*) FROM (SELECT 1 FROM catalog_titles WHERE key=ANY($1) ORDER BY key FOR NO KEY UPDATE) l$q$ USING seasons;
 EXECUTE $q$UPDATE catalog_titles SET season_added_ts=`+added+`, season_premiere_ts=`+premiere+`
  WHERE key=ANY($1) AND (season_added_ts,season_premiere_ts) IS DISTINCT FROM (`+added+`,`+premiere+`)$q$ USING seasons;
 RETURN NULL;
END $$;`)
	// The queue is empty outside a transaction; restores rebuild season
	// sort values with the titles and must not replay into it.
	for _, table := range []string{"catalog_season_sort_pending", "catalog_season_sort_fold"} {
		store.RegisterLocalTable(table)
		store.RegisterRestore(table, func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
			return nil, nil
		}, table)
	}
}

func sqliteSeasonSortTriggers(values, cols, changed, bulkGuard string) string {
	refresh := func(row string) string {
		// Resolve the season keys before the update. SQLite can use the
		// existing show/season partial index for the lookup, including
		// while the tier swap is rebuilding indexes under temporary names.
		return "UPDATE catalog_titles SET " + values +
			" WHERE key IN (SELECT key FROM catalog_titles WHERE type='season' AND show_key=" + row + ".show_key AND season=" + row +
			".season) AND " + row + ".type IN ('season','episode')" + changed + ";"
	}
	updateChanged := "OLD.type IS NOT NEW.type OR OLD.show_key IS NOT NEW.show_key OR OLD.season IS NOT NEW.season OR " +
		"OLD.released_ts IS NOT NEW.released_ts OR OLD.release_known IS NOT NEW.release_known OR OLD.adult IS NOT NEW.adult"
	if bulkGuard != "" {
		updateChanged = "(" + updateChanged + ")" + bulkGuard
	}
	return "CREATE TRIGGER catalog_season_sort_insert AFTER INSERT ON catalog_titles WHEN NEW.type IN ('season','episode')" + bulkGuard + " BEGIN " +
		refresh("NEW") + " END;" +
		"CREATE TRIGGER catalog_season_sort_delete AFTER DELETE ON catalog_titles WHEN OLD.type='episode'" + bulkGuard + " BEGIN " +
		refresh("OLD") + " END;" +
		"CREATE TRIGGER catalog_season_sort_update AFTER UPDATE OF " + cols + " ON catalog_titles WHEN " + updateChanged + " BEGIN " +
		refresh("NEW") + strings.TrimSuffix(refresh("OLD"), ";") +
		" AND (OLD.show_key IS NOT NEW.show_key OR OLD.season IS NOT NEW.season OR NEW.type NOT IN ('season','episode')); END;"
}

const seasonSortBackfillComponent = "catalog_season_sort_backfill"

func seasonSortColumns(integer string) string {
	return `
ALTER TABLE catalog_titles ADD COLUMN season_added_ts ` + integer + ` NOT NULL DEFAULT 0;
ALTER TABLE catalog_titles ADD COLUMN season_premiere_ts ` + integer + ` NOT NULL DEFAULT 0;
`
}

// Group the backfill once. On a new index without statistics a correlated
// lookup can otherwise choose to read all episodes for every season.
func seasonSortRebuild(asOf string) string {
	return seasonSortDatesCTE(asOf) + `
UPDATE catalog_titles SET season_added_ts=dates.added,season_premiere_ts=dates.premiere
 FROM dates WHERE catalog_titles.key=dates.key AND (dates.added<>0 OR dates.premiere<>0);
`
}

// seasonSortDatesCTE defines dates(key, added, premiere) for every season.
func seasonSortDatesCTE(asOf string) string {
	return `WITH aired AS (
 SELECT show_key,season,MAX(released_ts) AS latest,MIN(CASE WHEN adult=0 THEN released_ts END) AS earliest
 FROM catalog_titles WHERE type='episode' AND release_known=1 AND released_ts<=` + asOf + `
 GROUP BY show_key,season
), dates AS (
 SELECT s.key, COALESCE(a.latest,CASE WHEN s.released_ts<=` + asOf + ` THEN s.released_ts END,0) AS added,
        COALESCE(CASE WHEN s.release_known=1 THEN s.released_ts END,a.earliest,0) AS premiere
 FROM catalog_titles s LEFT JOIN aired a ON a.show_key=s.show_key AND a.season=s.season WHERE s.type='season'
)`
}

// RebuildSeasonSort recomputes every season's indexed latest-aired and
// premiere dates as of asOf, for a bulk load that set the triggers aside (the
// performance fixture).
func RebuildSeasonSort(ctx context.Context, db *sql.DB, asOf int64) error {
	_, err := db.ExecContext(ctx, seasonSortRebuild(strconv.FormatInt(asOf, 10)))
	return err
}
