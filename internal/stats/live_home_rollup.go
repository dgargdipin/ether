package stats

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

const liveHomeSchema = `
ALTER TABLE stats_plays ADD COLUMN live_genres TEXT NOT NULL DEFAULT '';
CREATE TABLE stats_live_home (
    hour BIGINT NOT NULL, user_id BIGINT NOT NULL, channel_id TEXT NOT NULL,
    genres TEXT NOT NULL, watched_ms BIGINT NOT NULL,
    PRIMARY KEY(user_id,hour,channel_id,genres)
);
CREATE INDEX stats_live_home_hour ON stats_live_home(hour,channel_id);`

const liveHomeInsert = `INSERT INTO stats_live_home(user_id,hour,channel_id,genres,watched_ms) `
const liveHomeConflict = ` ON CONFLICT(user_id,hour,channel_id,genres) DO UPDATE
SET watched_ms=stats_live_home.watched_ms+excluded.watched_ms;`
const liveHomeGroup = ` GROUP BY user_id,hour,channel_id,genres HAVING SUM(watched_ms)<>0`

func liveHomeContribution(from, sign string) string {
	return `SELECT user_id,started/3600 AS hour,channel_id,live_genres AS genres,` + sign + `*watched_ms AS watched_ms
        FROM ` + from + ` WHERE channel_id<>'' AND watched_ms>=30000 AND attempt_ms IS NULL`
}

func liveHomeApply(changes string) string {
	return liveHomeInsert + `SELECT user_id,hour,channel_id,genres,SUM(watched_ms) FROM (` + changes + `) AS plays` +
		liveHomeGroup + ` ORDER BY user_id,hour,channel_id,genres` + liveHomeConflict
}

// liveHomeBackfill totals the live plays a server held when it installed
// stats_live_home (play_rollup_backfill.go). Until it is done the Live TV
// Home rows total the plays themselves (LiveHomeHours).
const liveHomeBackfill = "stats_live_home_backfill"

func liveHomeTotals(where string) string {
	return liveHomeApply(liveHomeContribution("stats_plays", "1") + ` AND ` + where)
}

// LiveHomeHours is the table of live watch time by viewer, hour, channel
// and genres from the hour from up to the hour to, both included, as a
// table expression named hours (user_id, hour, channel_id, genres,
// watched_ms), with its arguments. Until the backfill is done it totals
// the plays.
func LiveHomeHours(ctx context.Context, db *sql.DB, from, to int64) (string, []any, error) {
	ready, err := store.Applied(ctx, db, liveHomeBackfill, 1)
	if err != nil {
		return "", nil, err
	}
	if ready {
		return `(SELECT user_id,hour,channel_id,genres,watched_ms FROM stats_live_home WHERE hour BETWEEN ? AND ?) AS hours`,
			[]any{from, to}, nil
	}
	return `(SELECT user_id,hour,channel_id,genres,SUM(watched_ms) AS watched_ms FROM (` +
			liveHomeContribution("stats_plays", "1") + ` AND started>=? AND started<?) AS plays` + liveHomeGroup + `) AS hours`,
		[]any{from * 3600, (to + 1) * 3600}, nil
}

func init() {
	backfill := liveHomeTotals("1=1")
	pending := store.BackfillPending(liveHomeBackfill)
	store.Register("stats", 43, liveHomeSchema+sqliteLiveHome()+pending)
	store.RegisterDialect("stats", 43, store.Postgres, liveHomeSchema+postgresLiveHome()+pending)
	registerPlayRollupBackfill(liveHomeBackfill, "stats", 43, playRollup{
		table: "stats_live_home", bucket: "hour", seconds: 3600, total: liveHomeTotals,
	})
	store.RegisterDerivedViewerTable("stats_live_home", "Maintained by the live watch rollup on stats_plays")
	store.RegisterLocalTable("stats_live_home")
	store.RegisterRestore("stats_live_home", func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `DELETE FROM stats_live_home`); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, backfill)
			return err
		}, nil
	}, "stats_live_home")
}

func sqliteLiveHome() string {
	fields := strings.Fields("user_id started channel_id live_genres watched_ms attempt_ms")
	row := func(alias string) string {
		columns := make([]string, len(fields))
		for i, field := range fields {
			columns[i] = alias + "." + field + " AS " + field
		}
		return "(SELECT " + strings.Join(columns, ",") + ") AS play"
	}
	add := liveHomeContribution(row("NEW"), "1")
	remove := liveHomeContribution(row("OLD"), "-1")
	prune := `DELETE FROM stats_live_home WHERE user_id=OLD.user_id AND hour=OLD.started/3600 AND channel_id=OLD.channel_id AND genres=OLD.live_genres AND watched_ms=0;`
	return `
CREATE TRIGGER stats_live_home_insert AFTER INSERT ON stats_plays WHEN NEW.channel_id<>'' BEGIN
    ` + liveHomeApply(add) + ` END;
CREATE TRIGGER stats_live_home_delete AFTER DELETE ON stats_plays WHEN OLD.channel_id<>'' BEGIN
    ` + liveHomeApply(remove) + prune + ` END;
CREATE TRIGGER stats_live_home_update AFTER UPDATE OF ` + strings.Join(fields, ",") + ` ON stats_plays
WHEN OLD.channel_id<>'' OR NEW.channel_id<>'' BEGIN
    ` + liveHomeApply(remove+" UNION ALL "+add) + prune + ` END;`
}

func postgresLiveHome() string {
	add := liveHomeContribution("added", "1")
	remove := liveHomeContribution("removed", "-1")
	prune := `DELETE FROM stats_live_home d USING removed p
        WHERE d.user_id=p.user_id AND d.hour=p.started/3600 AND d.channel_id=p.channel_id
        AND d.genres=p.live_genres AND d.watched_ms=0;`
	return `
CREATE FUNCTION stats_live_home_insert() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
    ` + store.BackfillHold(liveHomeBackfill) + liveHomeApply(add) + ` RETURN NULL; END $$;
CREATE FUNCTION stats_live_home_delete() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
    ` + store.BackfillHold(liveHomeBackfill) + liveHomeApply(remove) + prune + ` RETURN NULL; END $$;
CREATE FUNCTION stats_live_home_update() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
    ` + store.BackfillHold(liveHomeBackfill) + liveHomeApply(remove+" UNION ALL "+add) + prune + ` RETURN NULL; END $$;
CREATE FUNCTION stats_live_home_truncate() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
    TRUNCATE stats_live_home; RETURN NULL; END $$;
CREATE TRIGGER stats_live_home_insert AFTER INSERT ON stats_plays
    REFERENCING NEW TABLE AS added FOR EACH STATEMENT EXECUTE FUNCTION stats_live_home_insert();
CREATE TRIGGER stats_live_home_delete AFTER DELETE ON stats_plays
    REFERENCING OLD TABLE AS removed FOR EACH STATEMENT EXECUTE FUNCTION stats_live_home_delete();
CREATE TRIGGER stats_live_home_update AFTER UPDATE ON stats_plays
    REFERENCING OLD TABLE AS removed NEW TABLE AS added FOR EACH STATEMENT EXECUTE FUNCTION stats_live_home_update();
CREATE TRIGGER stats_live_home_truncate AFTER TRUNCATE ON stats_plays
    FOR EACH STATEMENT EXECUTE FUNCTION stats_live_home_truncate();`
}
