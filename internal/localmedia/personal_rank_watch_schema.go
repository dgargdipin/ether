package localmedia

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const personalRankWatch = "local_personal_rank_watch"

// The watch ranks are derived from state_watch by triggers, which already
// follow a viewer's rows when they are deleted or moved to another viewer.
// The purge only clears any zero-total leftovers; a merge needs no work.
func init() {
	store.RegisterViewerPurge("localmedia", []string{personalRankWatch, personalRankFavorite}, func(ctx context.Context, tx *sql.Tx, viewerID int64) error {
		for _, table := range []string{personalRankWatch, personalRankFavorite} {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE user_id=? AND total=0`, viewerID); err != nil {
				return fmt.Errorf("purge %s: %w", table, err)
			}
		}

		return nil
	})
	store.RegisterViewerMerge("localmedia", []string{personalRankWatch, personalRankFavorite}, func(context.Context, *sql.Tx, int64, int64) error { return nil })
}

var (
	rankFolderBase = int64(core.LocalFolderKey(1) - 1)
	rankVideoBase  = int64(core.LocalKey(0))
)

const personalRankWatchSchema = `
CREATE TABLE local_personal_rank_watch (
	library_id BIGINT NOT NULL, scope TEXT NOT NULL, kind INTEGER NOT NULL,
	coverage INTEGER NOT NULL, ordering INTEGER NOT NULL,
	prefix TEXT COLLATE %s NOT NULL, user_id BIGINT NOT NULL, total BIGINT NOT NULL,
	PRIMARY KEY (library_id,scope,kind,coverage,ordering,prefix,user_id)
);
CREATE INDEX local_personal_rank_watch_empty ON local_personal_rank_watch
	(library_id,scope,kind,coverage,ordering) WHERE total=0;
CREATE INDEX local_personal_completed_by_key ON state_watch(rating_key,user_id) WHERE view_count>0;
`

func personalRankRatingKey(row string) string {
	return fmt.Sprintf("(%s.entry_id+CASE WHEN %s.kind=0 THEN %d ELSE %d END)",
		row, row, core.LocalFolderKey(1)-1, core.LocalKey(0))
}

func personalRankWatchLocks(dialect store.Dialect, ratingKey string) string {
	if dialect != store.Postgres {
		return ""
	}
	// The file or watch row is inserted before its AFTER trigger. Serializing
	// on the rating key ensures whichever trigger runs second sees both rows.
	return "PERFORM pg_advisory_xact_lock(" + ratingKey + ");"
}

func personalRankWatchPath(row string, delta int) string {
	return personalRankWatchDelta(fmt.Sprintf(`SELECT %[1]s.library_id,%[1]s.scope,%[1]s.kind,
		%[1]s.coverage,%[1]s.ordering,%[1]s.sort_key,w.user_id FROM state_watch w
		WHERE w.rating_key=%[2]s AND w.view_count>0 AND %[1]s.ordering<>2`, row, personalRankRatingKey(row)), delta)
}

func personalRankWatchState(dialect store.Dialect, row string, delta int) string {
	key := row + ".rating_key"
	kind, entry := personalRankEntryFromKey(key)
	lock := personalRankWatchLocks(dialect, key)
	if dialect == store.Postgres {
		lock += personalRankLockEntry(kind, entry)
	}

	maintain := lock + personalRankWatchDelta(fmt.Sprintf(`
		SELECT r.library_id,r.scope,r.kind,r.coverage,r.ordering,r.sort_key,%[1]s.user_id
		FROM local_personal_rank_rows r WHERE r.kind=(%[2]s) AND r.entry_id=(%[3]s) AND r.ordering<>2`, row, kind, entry), delta)
	if delta > 0 {
		return maintain
	}
	return maintain + fmt.Sprintf(`DELETE FROM local_personal_rank_watch WHERE user_id=%s.user_id AND total=0
			AND (%s) IN (SELECT %s FROM local_personal_rank_rows WHERE kind=(%s) AND entry_id=(%s));`, row, rankGroupColumns, rankGroupColumns, kind, entry)
}

func personalRankEntryFromKey(key string) (kind, entry string) {
	kind = fmt.Sprintf("CASE WHEN (%s)>%d THEN 0 ELSE 1 END", key, rankFolderBase)
	entry = fmt.Sprintf("(%s)-CASE WHEN (%s)>%d THEN %d ELSE %d END", key, key, rankFolderBase, rankFolderBase, rankVideoBase)
	return
}

func personalRankLockEntry(kind, entry string) string {
	return fmt.Sprintf(`UPDATE local_personal_rank_counts c SET total=c.total
		WHERE c.prefix='' AND EXISTS(SELECT 1 FROM local_personal_rank_rows r
			WHERE %s AND r.kind=(%s) AND r.entry_id=(%s));`, personalRankGroup("c", "r"), kind, entry)
}

func personalRankWatchDelta(seed string, delta int) string {
	return personalRankMembershipDelta(personalRankWatch, seed, delta)
}

func personalRankMembershipDelta(table, seed string, delta int) string {
	return fmt.Sprintf(`
	INSERT INTO %[4]s(library_id,scope,kind,coverage,ordering,prefix,user_id,total)
	WITH RECURSIVE path(library_id,scope,kind,coverage,ordering,sort_key,user_id,prefix) AS (
		SELECT t.*,CAST('' AS TEXT) FROM (%[1]s) t
		UNION ALL
		SELECT p.library_id,p.scope,p.kind,p.coverage,p.ordering,p.sort_key,p.user_id,
			substr(p.sort_key,1,length(p.prefix)+1)
		FROM path p CROSS JOIN local_personal_rank_counts c WHERE %[2]s AND c.prefix=p.prefix AND c.split=1
	)
	SELECT library_id,scope,kind,coverage,ordering,prefix,user_id,%[3]d FROM path WHERE 1=1
	ON CONFLICT(library_id,scope,kind,coverage,ordering,prefix,user_id)
	DO UPDATE SET total=%[4]s.total+(%[3]d);
	`, seed, personalRankGroup("p", "c"), delta, table)
}

func personalRankWatchTriggers(dialect store.Dialect) string {
	condition := func(row string) string {
		return fmt.Sprintf("%[1]s.view_count>0 AND ((%[1]s.rating_key>%[2]d AND %[1]s.rating_key<%[3]d) OR (%[1]s.rating_key>%[4]d AND %[1]s.rating_key<%[5]d))",
			row, core.LocalKey(0), core.LocalKey(0)+core.RatingKey(core.PluginKeyBase),
			core.LocalFolderKey(1)-1, core.LocalFolderKey(1)-1+core.RatingKey(core.LocalFolderMaxSeq))
	}
	changed := " AND (NEW.rating_key<>OLD.rating_key OR NEW.user_id<>OLD.user_id OR (NEW.view_count>0)<>(OLD.view_count>0))"
	return personalRankTriggerWhen(dialect, "state_watch", "INSERT", "personal_add", condition("NEW"), personalRankWatchState(dialect, "NEW", 1)) +
		personalRankTriggerWhen(dialect, "state_watch", "DELETE", "personal_remove", condition("OLD"), personalRankWatchState(dialect, "OLD", -1)) +
		// Prefix the remove trigger so PostgreSQL executes it first for a rekey.
		personalRankTriggerWhen(dialect, "state_watch", "UPDATE", "personal_update_remove", condition("OLD")+changed, personalRankWatchState(dialect, "OLD", -1)) +
		personalRankTriggerWhen(dialect, "state_watch", "UPDATE", "personal_update_write", condition("NEW")+changed, personalRankWatchState(dialect, "NEW", 1))
}
