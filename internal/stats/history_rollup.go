package stats

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

const historyDaySeconds = 86400

// Use UTC epoch days, including dates before the epoch. Both engines'
// integer division truncates towards zero.
func historyDaySQL(started string) string {
	return "(" + started + "/86400 - CASE WHEN " + started + "%86400<0 THEN 1 ELSE 0 END)"
}

const historyDailySchema = `CREATE TABLE stats_history_daily (
	day BIGINT NOT NULL, user_id BIGINT NOT NULL, plays BIGINT NOT NULL,
	watched_ms BIGINT NOT NULL, completed BIGINT NOT NULL, refused BIGINT NOT NULL,
	PRIMARY KEY(day,user_id))`

const historyPopulation = `(` + historyRecorded + ` OR ` + historyRefused + `)`

const historyDailyInsert = `INSERT INTO stats_history_daily(day,user_id,plays,watched_ms,completed,refused) `

const historyDailyUpsert = ` ON CONFLICT(day,user_id) DO UPDATE SET
	plays=stats_history_daily.plays+excluded.plays,
	watched_ms=stats_history_daily.watched_ms+excluded.watched_ms,
	completed=stats_history_daily.completed+excluded.completed,
	refused=stats_history_daily.refused+excluded.refused;`

const historyDailySum = `day,user_id,SUM(plays),SUM(watched_ms),SUM(completed),SUM(refused)`
const historyDailyChanged = ` HAVING SUM(plays)<>0 OR SUM(watched_ms)<>0 OR SUM(completed)<>0 OR SUM(refused)<>0`

// Refusals count towards the existing History totals as well as their own
// subtotal. Ordinary attempts and rows without History evidence are omitted.
func historyDailyContribution(source, sign string) string {
	return `SELECT ` + historyDaySQL("started") + ` AS day,user_id,` + sign + ` AS plays,
		` + sign + `*watched_ms AS watched_ms,` + sign + `*completed AS completed,
		CASE WHEN ` + historyRefused + ` THEN ` + sign + ` ELSE 0 END AS refused
		FROM ` + source + ` WHERE ` + historyPopulation
}

// historyDailyBackfill totals the plays a server held when it installed
// stats_history_daily (play_rollup_backfill.go). Until it is done the
// History totals read the plays themselves.
const historyDailyBackfill = "stats_history_daily_backfill"

func historyDailyTotals(where string) string {
	return historyDailyInsert + `SELECT ` + historyDailySum + ` FROM (` +
		historyDailyContribution("stats_plays", "1") + ` AND ` + where + `) AS history GROUP BY day,user_id;`
}

func init() {
	backfill := historyDailyTotals("1=1")
	pending := store.BackfillPending(historyDailyBackfill)
	store.Register("stats", 40, historyDailySchema+` WITHOUT ROWID;`+sqliteHistoryRollup()+pending)
	store.RegisterDialect("stats", 40, store.Postgres, historyDailySchema+`;`+postgresHistoryRollup()+pending)
	registerPlayRollupBackfill(historyDailyBackfill, "stats", 40, playRollup{
		table: "stats_history_daily", bucket: "day", seconds: historyDaySeconds, total: historyDailyTotals,
	})

	// Updates and deletes of stats_plays move or remove the corresponding
	// daily totals in the same transaction, including viewer merges and purges.
	store.RegisterDerivedViewerTable("stats_history_daily", "Maintained by stats_plays triggers during viewer purge and merge")

	// Restore suspends play triggers. Rebuild from the restored plays in a
	// single pass, including when copying between SQLite and PostgreSQL.
	store.RegisterLocalTable("stats_history_daily")
	store.RegisterRestore("stats_history_daily", func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `DELETE FROM stats_history_daily`); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, backfill)
			return err
		}, nil
	}, "stats_history_daily")
}

func sqliteHistoryRollup() string {
	// Expose OLD and NEW as rows so every trigger uses the same predicates as
	// the History query and backfill. Watch only fields that affect the rollup.
	fields := strings.Fields("id user_id started watched_ms completed attempt_ms pictured bytes start_failed ended played channel_id origin error")
	row := func(alias string) string {
		columns := make([]string, 0, len(fields))
		for _, field := range fields {
			columns = append(columns, alias+"."+field+" AS "+field)
		}
		return "(SELECT " + strings.Join(columns, ",") + ") AS play"
	}
	changed := make([]string, 0, len(fields))
	for _, field := range fields {
		changed = append(changed, "OLD."+field+" IS NOT NEW."+field)
	}
	add := historyDailyContribution(row("NEW"), "1")
	remove := historyDailyContribution(row("OLD"), "-1")
	discardEmpty := `DELETE FROM stats_history_daily WHERE plays=0 AND user_id=OLD.user_id AND day=` + historyDaySQL("OLD.started") + `;`
	return `
CREATE TRIGGER stats_history_rollup_insert AFTER INSERT ON stats_plays BEGIN
	` + historyDailyInsert + add + historyDailyUpsert + `
END;
CREATE TRIGGER stats_history_rollup_delete AFTER DELETE ON stats_plays BEGIN
	` + historyDailyInsert + remove + historyDailyUpsert + discardEmpty + `
END;
CREATE TRIGGER stats_history_rollup_update AFTER UPDATE OF ` + strings.Join(fields, ",") + ` ON stats_plays
WHEN ` + strings.Join(changed, " OR ") + ` BEGIN
	` + historyDailyInsert + `SELECT ` + historyDailySum + ` FROM (` + remove + ` UNION ALL ` + add + `) AS changes
	GROUP BY day,user_id` + historyDailyChanged + historyDailyUpsert + discardEmpty + `
END;`
}

func postgresHistoryRollup() string {
	// Group a statement's changes before taking bucket locks in key order.
	// A bulk insert, viewer merge or purge writes each affected bucket once.
	add := historyDailyContribution("added", "1")
	remove := historyDailyContribution("removed", "-1")
	discardEmpty := `DELETE FROM stats_history_daily d USING (
		SELECT DISTINCT ` + historyDaySQL("started") + ` AS day,user_id FROM removed WHERE ` + historyPopulation + `
	) previous WHERE d.day=previous.day AND d.user_id=previous.user_id AND d.plays=0;`
	apply := func(changes string) string {
		return historyDailyInsert + `SELECT ` + historyDailySum + ` FROM (` + changes + `) AS changes
		GROUP BY day,user_id` + historyDailyChanged + ` ORDER BY day,user_id` + historyDailyUpsert
	}
	return `
CREATE FUNCTION stats_history_rollup_insert() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
	` + store.BackfillHold(historyDailyBackfill) + apply(add) + ` RETURN NULL;
END $$;
CREATE FUNCTION stats_history_rollup_delete() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
	` + store.BackfillHold(historyDailyBackfill) + apply(remove) + discardEmpty + ` RETURN NULL;
END $$;
CREATE FUNCTION stats_history_rollup_update() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
	` + store.BackfillHold(historyDailyBackfill) + apply(remove+" UNION ALL "+add) + discardEmpty + ` RETURN NULL;
END $$;
CREATE FUNCTION stats_history_rollup_truncate() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
	TRUNCATE stats_history_daily; RETURN NULL;
END $$;
CREATE TRIGGER stats_history_rollup_insert AFTER INSERT ON stats_plays
	REFERENCING NEW TABLE AS added FOR EACH STATEMENT EXECUTE FUNCTION stats_history_rollup_insert();
CREATE TRIGGER stats_history_rollup_delete AFTER DELETE ON stats_plays
	REFERENCING OLD TABLE AS removed FOR EACH STATEMENT EXECUTE FUNCTION stats_history_rollup_delete();
CREATE TRIGGER stats_history_rollup_update AFTER UPDATE ON stats_plays
	REFERENCING OLD TABLE AS removed NEW TABLE AS added FOR EACH STATEMENT EXECUTE FUNCTION stats_history_rollup_update();
CREATE TRIGGER stats_history_rollup_truncate AFTER TRUNCATE ON stats_plays
	FOR EACH STATEMENT EXECUTE FUNCTION stats_history_rollup_truncate();`
}
