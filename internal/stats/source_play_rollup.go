package stats

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

const sourcePlayRollupSchema = `
CREATE TABLE stats_source_play_hours (
	hour BIGINT NOT NULL, day BIGINT NOT NULL, origin TEXT NOT NULL,
	plays BIGINT NOT NULL, failovers BIGINT NOT NULL, failed BIGINT NOT NULL,
	PRIMARY KEY(hour,day,origin)
);`

const sourcePlayHour = "(started/3600 - CASE WHEN started%3600<0 THEN 1 ELSE 0 END)"

func sourcePlayChanges(from, sign string) string {
	// Preserve the source report's historical UTC day labels and use a
	// floor-aligned hour to seek exact midnight boundaries.
	return `SELECT ` + sourcePlayHour + ` AS hour,started/86400 AS day,
		COALESCE(NULLIF(origin,''),'Other') AS origin,` + sign + ` AS plays,
		` + sign + `*failovers AS failovers,CASE WHEN error<>'' THEN ` + sign + ` ELSE 0 END AS failed
		FROM ` + from + ` WHERE attempt_ms IS NULL`
}

func applySourcePlayChanges(changes string) string {
	return `INSERT INTO stats_source_play_hours(hour,day,origin,plays,failovers,failed)
	SELECT hour,day,origin,SUM(plays),SUM(failovers),SUM(failed) FROM (` + changes + `) p
	GROUP BY hour,day,origin
	HAVING SUM(plays)<>0 OR SUM(failovers)<>0 OR SUM(failed)<>0
	ORDER BY hour,day,origin
	ON CONFLICT(hour,day,origin) DO UPDATE SET plays=stats_source_play_hours.plays+excluded.plays,
		failovers=stats_source_play_hours.failovers+excluded.failovers,
		failed=stats_source_play_hours.failed+excluded.failed;`
}

// sourcePlayBackfill totals the plays a server held when it installed
// stats_source_play_hours (play_rollup_backfill.go). Until it is done the
// source report totals the plays themselves (sourcePlayHours).
const sourcePlayBackfill = "stats_source_play_backfill"

func sourcePlayTotals(where string) string {
	return applySourcePlayChanges(sourcePlayChanges("stats_plays", "1") + ` AND ` + where)
}

func init() {
	const component = "stats_source_play_rollup"
	store.RegisterAfter(component, "stats")
	backfill := sourcePlayTotals("1=1")
	pending := store.BackfillPending(sourcePlayBackfill)
	store.Register(component, 1, sourcePlayRollupSchema+sqliteSourcePlayRollup()+pending)
	store.RegisterDialect(component, 1, store.Postgres, sourcePlayRollupSchema+postgresSourcePlayRollup()+pending)
	registerPlayRollupBackfill(sourcePlayBackfill, component, 1, playRollup{
		table: "stats_source_play_hours", bucket: "hour", seconds: 3600, total: sourcePlayTotals,
	})
	store.RegisterLocalTable("stats_source_play_hours")
	store.RegisterRestore("stats_source_play_hours", func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `DELETE FROM stats_source_play_hours`); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, backfill)
			return err
		}, nil
	}, "stats_source_play_hours")
}

func sqliteSourcePlayRollup() string {
	fields := strings.Fields("started origin failovers error attempt_ms")
	row := func(alias string) string {
		columns := make([]string, len(fields))
		for i, field := range fields {
			columns[i] = alias + "." + field + " AS " + field
		}
		return "(SELECT " + strings.Join(columns, ",") + ") AS play"
	}
	add := sourcePlayChanges(row("NEW"), "1")
	remove := sourcePlayChanges(row("OLD"), "-1")
	prune := `DELETE FROM stats_source_play_hours WHERE plays=0 AND (hour,day,origin) IN (
		SELECT hour,day,origin FROM (` + remove + `) removed);`
	return `
CREATE TRIGGER stats_source_play_insert AFTER INSERT ON stats_plays BEGIN
	` + applySourcePlayChanges(add) + ` END;
CREATE TRIGGER stats_source_play_delete AFTER DELETE ON stats_plays BEGIN
	` + applySourcePlayChanges(remove) + prune + ` END;
CREATE TRIGGER stats_source_play_update AFTER UPDATE OF ` + strings.Join(fields, ",") + ` ON stats_plays BEGIN
	` + applySourcePlayChanges(remove+" UNION ALL "+add) + prune + ` END;`
}

func postgresSourcePlayRollup() string {
	add := sourcePlayChanges("added", "1")
	remove := sourcePlayChanges("removed", "-1")
	prune := `DELETE FROM stats_source_play_hours h USING (` + remove + `) p
		WHERE h.hour=p.hour AND h.day=p.day AND h.origin=p.origin AND h.plays=0;`
	return `
CREATE FUNCTION stats_source_play_insert() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
	` + store.BackfillHold(sourcePlayBackfill) + applySourcePlayChanges(add) + ` RETURN NULL; END $$;
CREATE FUNCTION stats_source_play_delete() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
	` + store.BackfillHold(sourcePlayBackfill) + applySourcePlayChanges(remove) + prune + ` RETURN NULL; END $$;
CREATE FUNCTION stats_source_play_update() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
	` + store.BackfillHold(sourcePlayBackfill) + applySourcePlayChanges(remove+" UNION ALL "+add) + prune + ` RETURN NULL; END $$;
CREATE FUNCTION stats_source_play_truncate() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
	TRUNCATE stats_source_play_hours; RETURN NULL; END $$;
CREATE TRIGGER stats_source_play_insert AFTER INSERT ON stats_plays
	REFERENCING NEW TABLE AS added FOR EACH STATEMENT EXECUTE FUNCTION stats_source_play_insert();
CREATE TRIGGER stats_source_play_delete AFTER DELETE ON stats_plays
	REFERENCING OLD TABLE AS removed FOR EACH STATEMENT EXECUTE FUNCTION stats_source_play_delete();
CREATE TRIGGER stats_source_play_update AFTER UPDATE ON stats_plays
	REFERENCING OLD TABLE AS removed NEW TABLE AS added FOR EACH STATEMENT EXECUTE FUNCTION stats_source_play_update();
CREATE TRIGGER stats_source_play_truncate AFTER TRUNCATE ON stats_plays
	FOR EACH STATEMENT EXECUTE FUNCTION stats_source_play_truncate();`
}

// sourcePlayHours is the table of hourly play totals by source from the hour
// from up to the hour to (no end when to is 0), as a table expression named
// hours, with its arguments. Until the backfill is done it totals the plays.
func (s *Service) sourcePlayHours(ctx context.Context, from, to int64) (string, []any, error) {
	ready, err := store.Applied(ctx, s.db, sourcePlayBackfill, 1)
	if err != nil {
		return "", nil, err
	}
	if ready {
		where, args := "hour>=?", []any{from}
		if to != 0 {
			where, args = where+" AND hour<?", append(args, to)
		}
		return `(SELECT hour,day,origin,plays,failovers,failed FROM stats_source_play_hours WHERE ` + where + `) AS hours`, args, nil
	}
	where, args := "started>=?", []any{from * 3600}
	if to != 0 {
		where, args = where+" AND started<?", append(args, to*3600)
	}
	return `(SELECT hour,day,origin,SUM(plays) AS plays,SUM(failovers) AS failovers,SUM(failed) AS failed FROM (` +
		sourcePlayChanges("stats_plays", "1") + ` AND ` + where + `) AS p GROUP BY hour,day,origin) AS hours`, args, nil
}
