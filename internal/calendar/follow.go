package calendar

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// calendar_follow is every followed show with the time its mirror next
// needs a check. The database keeps the set itself: a watch on an episode
// or a watchlist entry for a show, season or episode adds the show the
// moment it is written, whoever writes it (playback, imports, sync, any
// node). A show nobody follows any more leaves when it next comes due (see
// stillFollowed), so removals need no sweep. next_check is unix seconds; 0
// is due now and waitingCheck is "no clock makes it due".
const followComponent = "calendar_follow"

// waitingCheck parks a show no clock makes due (no metadata source can
// refresh it): a source change or a new follow is what wakes it.
const waitingCheck = math.MaxInt64 / 2

// followBackfillPage bounds one online backfill chunk.
const followBackfillPage = 500

var (
	packedEpisodeMin = int64(core.EpisodeKey(1, 0, 0))
	packedEpisodeMax = int64(core.EpisodeKey(100_000_000, 0, 0))
	allocatedMin     = core.AllocatedEpisodeBase
	allocatedMax     = core.AllocatedEpisodeBase + core.AllocatedKeyMaxSeq
	// keyKindBase divides a rating key down to its kind (core.KeyKind).
	keyKindBase = int64(core.ShowKey(0)) / int64(core.KindShow)
)

func init() {
	store.RegisterAfter(followComponent, "state", "watchlist", "catalog_identity_ancestry")
	store.Register(followComponent, 1, followSchema(store.SQLite))
	store.RegisterDialect(followComponent, 1, store.Postgres, followSchema(store.Postgres))
	// Shows followed before the table existed, added online in pages.
	store.Register(followComponent, 2, "")
	store.RegisterSQLiteChunks(followComponent, 2, backfillFollows)
	store.RegisterPostgresChunks(followComponent, 2, backfillFollows)
}

// followShowSQL is the show a watched or watchlisted key belongs to, NULL
// when it belongs to none.
func followShowSQL(key string) string {
	return store.CatalogShowKeySQL(key, "(SELECT a.show_key FROM catalog_allocated_child a WHERE a.key="+key+")")
}

// watchActiveSQL is FollowedShows' notion of activity on an episode.
func watchActiveSQL(row string) string {
	return fmt.Sprintf("(%[1]s.view_count>0 OR %[1]s.view_offset_ns>0) AND %[1]s.last_viewed_at>0", row)
}

func episodeKeySQL(key string) string {
	return fmt.Sprintf("((%[1]s>=%[2]d AND %[1]s<%[3]d) OR (%[1]s>%[4]d AND %[1]s<%[5]d))", key, packedEpisodeMin, packedEpisodeMax, allocatedMin, allocatedMax)
}

// showChildKeySQL is a show, season or episode key.
func showChildKeySQL(key string) string {
	return fmt.Sprintf("(%[1]s/%[2]d IN (%[3]d,%[4]d,%[5]d) OR (%[1]s>%[6]d AND %[1]s<%[7]d))",
		key, keyKindBase, core.KindShow, core.KindSeason, core.KindEpisode, allocatedMin, allocatedMax)
}

func followInsertSQL(key string) string {
	return `INSERT INTO calendar_follow(show_key,next_check) SELECT show_key,0 FROM (SELECT ` + followShowSQL(key) +
		` AS show_key) f WHERE show_key IS NOT NULL ON CONFLICT(show_key) DO NOTHING;`
}

func followSchema(d store.Dialect) string {
	watchInsert := watchActiveSQL("NEW") + " AND " + episodeKeySQL("NEW.rating_key")
	watchUpdate := watchInsert + " AND (NEW.rating_key<>OLD.rating_key OR NEW.last_viewed_at<>OLD.last_viewed_at OR NOT (" + watchActiveSQL("OLD") + "))"
	listInsert := showChildKeySQL("NEW.item_key")
	listUpdate := "NEW.item_key<>OLD.item_key AND " + listInsert
	if d == store.Postgres {
		return `CREATE TABLE calendar_follow(show_key BIGINT PRIMARY KEY, next_check BIGINT NOT NULL);
CREATE INDEX calendar_follow_next ON calendar_follow(next_check);
CREATE FUNCTION calendar_follow_watch() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN ` + followInsertSQL("NEW.rating_key") + ` RETURN NULL; END; $$;
CREATE FUNCTION calendar_follow_watchlist() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN ` + followInsertSQL("NEW.item_key") + ` RETURN NULL; END; $$;
CREATE TRIGGER calendar_follow_watch_insert AFTER INSERT ON state_watch FOR EACH ROW WHEN (` + watchInsert + `) EXECUTE FUNCTION calendar_follow_watch();
CREATE TRIGGER calendar_follow_watch_update AFTER UPDATE ON state_watch FOR EACH ROW WHEN (` + watchUpdate + `) EXECUTE FUNCTION calendar_follow_watch();
CREATE TRIGGER calendar_follow_watchlist_insert AFTER INSERT ON watchlist_items FOR EACH ROW WHEN (` + listInsert + `) EXECUTE FUNCTION calendar_follow_watchlist();
CREATE TRIGGER calendar_follow_watchlist_update AFTER UPDATE OF item_key ON watchlist_items FOR EACH ROW WHEN (` + listUpdate + `) EXECUTE FUNCTION calendar_follow_watchlist();`
	}
	return `CREATE TABLE calendar_follow(show_key INTEGER PRIMARY KEY, next_check INTEGER NOT NULL);
CREATE INDEX calendar_follow_next ON calendar_follow(next_check);
CREATE TRIGGER calendar_follow_watch_insert AFTER INSERT ON state_watch WHEN ` + watchInsert + ` BEGIN ` + followInsertSQL("NEW.rating_key") + ` END;
CREATE TRIGGER calendar_follow_watch_update AFTER UPDATE ON state_watch WHEN ` + watchUpdate + ` BEGIN ` + followInsertSQL("NEW.rating_key") + ` END;
CREATE TRIGGER calendar_follow_watchlist_insert AFTER INSERT ON watchlist_items WHEN ` + listInsert + ` BEGIN ` + followInsertSQL("NEW.item_key") + ` END;
CREATE TRIGGER calendar_follow_watchlist_update AFTER UPDATE OF item_key ON watchlist_items WHEN ` + listUpdate + ` BEGIN ` + followInsertSQL("NEW.item_key") + ` END;`
}

// backfillFollows adds one page of the shows followed before
// calendar_follow existed: watch activity within followWindow first, then
// watchlists. The cursor is "w:<user>:<key>" or "l:<user>:<key>".
func backfillFollows(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
	phase, user, key := "w", int64(math.MinInt64), int64(math.MinInt64)
	if cursor != "" {
		parts := strings.Split(cursor, ":")
		if len(parts) != 3 {
			return cursor, false, fmt.Errorf("calendar: follow backfill cursor %q", cursor)
		}
		phase = parts[0]
		var err error
		if user, err = strconv.ParseInt(parts[1], 10, 64); err == nil {
			key, err = strconv.ParseInt(parts[2], 10, 64)
		}
		if err != nil {
			return cursor, false, fmt.Errorf("calendar: follow backfill cursor %q: %w", cursor, err)
		}
	}
	table, keyCol, where := "state_watch", "rating_key", watchActiveSQL("r")+" AND r.last_viewed_at>=? AND "+episodeKeySQL("r.rating_key")
	args := []any{time.Now().Add(-followWindow).UnixNano()}
	if phase == "l" {
		table, keyCol, where, args = "watchlist_items", "item_key", showChildKeySQL("r.item_key"), nil
	}
	var lastUser, lastKey int64
	err := tx.QueryRowContext(ctx, `SELECT user_id,`+keyCol+` FROM `+table+` WHERE (user_id,`+keyCol+`)>(?,?)
		ORDER BY user_id,`+keyCol+` LIMIT 1 OFFSET ?`, user, key, followBackfillPage-1).Scan(&lastUser, &lastKey)
	last := err == sql.ErrNoRows
	if err != nil && !last {
		return cursor, false, err
	}
	bound := ` AND (r.user_id,r.` + keyCol + `)<=(?,?)`
	if last {
		bound = ""
	}
	q := `INSERT INTO calendar_follow(show_key,next_check) SELECT DISTINCT show_key,0 FROM (SELECT ` + followShowSQL("r."+keyCol) +
		` AS show_key FROM ` + table + ` r WHERE (r.user_id,r.` + keyCol + `)>(?,?)` + bound + ` AND ` + where +
		`) f WHERE show_key IS NOT NULL ON CONFLICT(show_key) DO NOTHING`
	qargs := []any{user, key}
	if !last {
		qargs = append(qargs, lastUser, lastKey)
	}
	if _, err := tx.ExecContext(ctx, q, append(qargs, args...)...); err != nil {
		return cursor, false, err
	}
	switch {
	case !last:
		return fmt.Sprintf("%s:%d:%d", phase, lastUser, lastKey), false, nil
	case phase == "w":
		return fmt.Sprintf("l:%d:%d", int64(math.MinInt64), int64(math.MinInt64)), false, nil
	}
	return cursor, true, nil
}

// follows reads and keeps calendar_follow.
type follows struct{ db *sql.DB }

// built reports how far an update has brought calendar_follow while the
// server already runs: whether the table exists, and whether it also holds
// the shows followed before it did.
func (f follows) built(ctx context.Context) (table, filled bool, err error) {
	if filled, err = store.Applied(ctx, f.db, followComponent, 2); err != nil || filled {
		return filled, filled, err
	}
	table, err = store.Applied(ctx, f.db, followComponent, 1)
	return table, false, err
}

// nextCheck is the earliest scheduled check; ok is false when no clock
// makes any followed show due. While an update still builds the schedule it
// is at most followBuildPause after now.
func (f follows) nextCheck(ctx context.Context, now time.Time) (next time.Time, ok bool, err error) {
	table, filled, err := f.built(ctx)
	if err != nil {
		return time.Time{}, false, err
	}
	if table {
		next, ok, err = f.earliest(ctx)
	}
	if again := now.Add(followBuildPause); err == nil && !filled && (!ok || next.After(again)) {
		return again, true, nil
	}
	return next, ok, err
}

func (f follows) earliest(ctx context.Context) (next time.Time, ok bool, err error) {
	var at sql.NullInt64
	if err := f.db.QueryRowContext(ctx, `SELECT MIN(next_check) FROM calendar_follow WHERE next_check<?`, waitingCheck).Scan(&at); err != nil || !at.Valid {
		return time.Time{}, false, err
	}
	return time.Unix(at.Int64, 0), true, nil
}

// due lists up to limit shows whose check is due at now, oldest first.
func (f follows) due(ctx context.Context, now time.Time, limit int) ([]core.RatingKey, error) {
	rows, err := f.db.QueryContext(ctx, `SELECT show_key FROM calendar_follow WHERE next_check<=? ORDER BY next_check,show_key LIMIT ?`, now.Unix(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.RatingKey
	for rows.Next() {
		var k core.RatingKey
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// followedSQL is true while someone follows show ?: watch activity on one of
// its episodes since ?, or a watchlist entry for it, a season or an episode.
// Arguments: see followedArgs.
const followedSQL = `EXISTS(SELECT 1 FROM state_watch w WHERE w.rating_key BETWEEN ? AND ? AND w.last_viewed_at>=? AND (w.view_count>0 OR w.view_offset_ns>0))
 OR EXISTS(SELECT 1 FROM catalog_allocated_child a JOIN state_watch w ON w.rating_key=a.key WHERE a.show_key=? AND a.kind=? AND w.last_viewed_at>=? AND (w.view_count>0 OR w.view_offset_ns>0))
 OR EXISTS(SELECT 1 FROM watchlist_items l WHERE l.item_key=? OR l.item_key BETWEEN ? AND ? OR l.item_key BETWEEN ? AND ?)
 OR EXISTS(SELECT 1 FROM catalog_allocated_child a JOIN watchlist_items l ON l.item_key=a.key WHERE a.show_key=?)`

func followedArgs(show core.RatingKey, since time.Time) []any {
	// Packed child keys exist only for a TMDB show; an allocated show's
	// children are allocated too.
	episodes, seasons := [2]int64{1, 0}, [2]int64{1, 0}
	if !show.Allocated() {
		first := int64(core.EpisodeKey(show.TMDB(), 0, 0))
		episodes = [2]int64{first, first + 9_999_999}
		seasons = [2]int64{int64(core.SeasonKey(show.TMDB(), 0)), int64(core.SeasonKey(show.TMDB(), 9_999))}
	}
	ns := since.UnixNano()
	return []any{episodes[0], episodes[1], ns, show, core.KindEpisode, ns,
		show, seasons[0], seasons[1], episodes[0], episodes[1], show}
}

func (f follows) stillFollowed(ctx context.Context, show core.RatingKey, since time.Time) (bool, error) {
	var followed bool
	err := f.db.QueryRowContext(ctx, `SELECT `+followedSQL, followedArgs(show, since)...).Scan(&followed)
	return followed, err
}

// drop removes a show nobody follows; one followed again since the check
// stays.
func (f follows) drop(ctx context.Context, show core.RatingKey, since time.Time) error {
	_, err := f.db.ExecContext(store.MaintenanceWrite(ctx), `DELETE FROM calendar_follow WHERE show_key=? AND NOT (`+followedSQL+`)`,
		append([]any{show}, followedArgs(show, since)...)...)
	return err
}

func (f follows) schedule(ctx context.Context, show core.RatingKey, next int64) error {
	_, err := f.db.ExecContext(store.MaintenanceWrite(ctx), `UPDATE calendar_follow SET next_check=? WHERE show_key=?`, next, show)
	return err
}

// wakeWaiting makes every parked show due, after a metadata source change.
func (f follows) wakeWaiting(ctx context.Context) error {
	if table, _, err := f.built(ctx); err != nil || !table {
		return err // No table yet, so no show is parked in it.
	}
	_, err := store.ExecIfAny(ctx, f.db, `SELECT 1 FROM calendar_follow WHERE next_check=?`, []any{waitingCheck},
		`UPDATE calendar_follow SET next_check=0 WHERE next_check=?`, waitingCheck)
	return err
}
