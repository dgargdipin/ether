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
	store.Register(component, 1, seasonSortBackfill("INTEGER", sqliteNow)+sqliteTriggers)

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
	store.RegisterDialect(component, 1, store.Postgres, seasonSortBackfill("BIGINT", pgNow)+pgTriggers)
	store.RegisterPostgresApply(component, 1, func(ctx context.Context, tx *sql.Tx) error {
		// catalog/93's table rewrite fills both columns when it runs in the
		// same upgrade (pgRewriteSeeds); then only the indexes remain.
		seeded, err := catalogTitleColumnExists(ctx, tx, "season_added_ts")
		if err != nil {
			return err
		}
		schema := seasonSortBackfill("BIGINT", pgNow)
		if seeded {
			schema = seasonSortIndexes
		}
		_, err = tx.ExecContext(ctx, schema+pgTriggers)
		return err
	})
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

func seasonSortBackfill(integer, asOf string) string {
	return `
ALTER TABLE catalog_titles ADD COLUMN season_added_ts ` + integer + ` NOT NULL DEFAULT 0;
ALTER TABLE catalog_titles ADD COLUMN season_premiere_ts ` + integer + ` NOT NULL DEFAULT 0;
` + seasonSortRebuild(asOf) + seasonSortIndexes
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
