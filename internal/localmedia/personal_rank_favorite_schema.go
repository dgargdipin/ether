package localmedia

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const personalRankFavorite = "local_personal_rank_favorite"

func personalFavoriteRankSchema(dialect store.Dialect) string {
	collation := "BINARY"
	if dialect == store.Postgres {
		collation = `"C"`
	}
	schema := fmt.Sprintf(`
	CREATE TABLE local_personal_rank_favorite (
		library_id BIGINT NOT NULL, scope TEXT NOT NULL, kind INTEGER NOT NULL,
		coverage INTEGER NOT NULL, ordering INTEGER NOT NULL,
		prefix TEXT COLLATE %s NOT NULL, user_id BIGINT NOT NULL, total BIGINT NOT NULL,
		PRIMARY KEY (library_id,scope,kind,coverage,ordering,prefix,user_id)
	);
	CREATE INDEX local_personal_rank_favorite_empty ON local_personal_rank_favorite
		(library_id,scope,kind,coverage,ordering) WHERE total=0;
	`, collation)
	const split = "local_personal_rank_counts_split"
	if dialect == store.Postgres {
		schema += "DROP TRIGGER " + split + " ON local_personal_rank_counts; DROP FUNCTION " + split + "();"
	} else {
		schema += "DROP TRIGGER " + split + ";"
	}
	const unrank = "local_personal_entries_unrank"
	if dialect == store.Postgres {
		schema += "DROP TRIGGER " + unrank + " ON local_personal_entries; DROP FUNCTION " + unrank + "();"
	} else {
		schema += "DROP TRIGGER " + unrank + ";"
	}
	schema += personalRankTrigger(dialect, personalEntriesTable, "DELETE", "unrank", `
		DELETE FROM local_personal_rank_rows WHERE library_id=OLD.library_id
		AND kind=OLD.kind AND entry_id=OLD.entry_id AND scope=OLD.scope;`)
	// Both engines run the favorite write before the ordinary rank write:
	// PostgreSQL uses name order and SQLite uses reverse creation order.
	schema += personalRankTriggerWhen(dialect, personalRankRows, "INSERT", "00_add_favorite", "NEW.ranked=0 AND NEW.ordering<>2",
		personalRankWatchLocks(dialect, personalRankRatingKey("NEW"))+personalRankLock(dialect, "NEW")+personalFavoriteRankPath("NEW", 1))
	schema += personalRankTriggerWhen(dialect, personalRankRows, "DELETE", "00_remove_favorite", "OLD.ranked=1 AND OLD.ordering<>2",
		personalRankWatchLocks(dialect, personalRankRatingKey("OLD"))+personalRankLock(dialect, "OLD")+personalFavoriteRankPath("OLD", -1)+
			"DELETE FROM "+personalRankFavorite+" WHERE "+personalRankGroup(personalRankFavorite, "OLD")+" AND total=0;")
	body := personalRankSplitSQL()
	i := strings.LastIndex(body, "UPDATE local_personal_rank_counts")
	schema += personalRankTriggerWhen(dialect, personalRankCounts, "UPDATE OF total", "split",
		fmt.Sprintf("NEW.total>%d AND NEW.split=0", personalRankSpan), body[:i]+personalFavoriteSplitSQL()+body[i:])
	schema += personalFavoriteItemTriggers(dialect)

	schema += personalRankTriggerWhen(dialect, personalRankRows, "INSERT", "global_console_add",
		"NEW.library_id>0 AND NEW.kind=1 AND NEW.scope='' AND NEW.ordering=2 AND NEW.ranked=0", `
		INSERT INTO local_personal_rank_rows(library_id,scope,kind,coverage,ordering,sort_key,entry_id)
		VALUES(0,NEW.scope,NEW.kind,NEW.coverage,NEW.ordering,NEW.sort_key,NEW.entry_id);`)
	schema += personalRankTriggerWhen(dialect, personalRankRows, "DELETE", "global_console_remove",
		"OLD.library_id>0 AND OLD.kind=1 AND OLD.scope='' AND OLD.ordering=2 AND OLD.ranked=1", `
		DELETE FROM local_personal_rank_rows WHERE library_id=0 AND scope=OLD.scope
		AND kind=OLD.kind AND coverage=OLD.coverage AND ordering=OLD.ordering AND sort_key=OLD.sort_key;`)
	return schema
}

func personalFavoriteRankPath(row string, delta int) string {
	return personalRankMembershipDelta(personalRankFavorite, fmt.Sprintf(`
		SELECT %[1]s.library_id,%[1]s.scope,%[1]s.kind,%[1]s.coverage,%[1]s.ordering,%[1]s.sort_key,f.viewer_id
		FROM favorites_items f WHERE f.kind='title' AND f.subject_id=CAST(%[2]s AS TEXT)`,
		row, personalRankRatingKey(row)), delta)
}

func personalFavoriteSubject(dialect store.Dialect, row string) (key, valid string) {
	subject := row + ".subject_id"
	key = "CAST(" + subject + " AS BIGINT)"
	if dialect == store.Postgres {
		key = "CASE WHEN " + subject + " ~ '^[0-9]{16}$' THEN " + key + " END"
	}
	valid = fmt.Sprintf(`%[1]s.kind='title' AND length(%[2]s)=16 AND
	((%[2]s>'%[3]d' AND %[2]s<'%[4]d') OR (%[2]s>'%[5]d' AND %[2]s<'%[6]d'))`,
		row, subject, rankVideoBase, rankVideoBase+core.PluginKeyBase, rankFolderBase, rankFolderBase+core.LocalFolderMaxSeq)
	return key, valid
}

func personalFavoriteItemTriggers(dialect store.Dialect) string {
	on, onValid := personalFavoriteSubject(dialect, "NEW")
	off, offValid := personalFavoriteSubject(dialect, "OLD")
	changed := " AND (NEW.subject_id<>OLD.subject_id OR NEW.kind<>OLD.kind OR NEW.viewer_id<>OLD.viewer_id)"
	return personalRankTriggerWhen(dialect, "favorites_items", "INSERT", "personal_add", onValid, personalFavoriteItemDelta(dialect, "NEW", on, 1)) +
		personalRankTriggerWhen(dialect, "favorites_items", "DELETE", "personal_remove", offValid, personalFavoriteItemDelta(dialect, "OLD", off, -1)) +
		personalRankTriggerWhen(dialect, "favorites_items", "UPDATE", "personal_update_remove", offValid+changed, personalFavoriteItemDelta(dialect, "OLD", off, -1)) +
		personalRankTriggerWhen(dialect, "favorites_items", "UPDATE", "personal_update_write", onValid+changed, personalFavoriteItemDelta(dialect, "NEW", on, 1))
}

func personalFavoriteItemDelta(dialect store.Dialect, row, key string, delta int) string {
	kind, id := personalRankEntryFromKey(key)
	lock := personalRankWatchLocks(dialect, "("+key+")")
	if dialect == store.Postgres {
		lock += personalRankLockEntry(kind, id)
	}
	seed := fmt.Sprintf(`
		SELECT r.library_id,r.scope,r.kind,r.coverage,r.ordering,r.sort_key,%[1]s.viewer_id
		FROM local_personal_rank_rows r WHERE r.kind=(%[2]s) AND r.entry_id=(%[3]s) AND r.ordering<>2`, row, kind, id)
	if delta > 0 {
		return lock + personalRankMembershipDelta(personalRankFavorite, seed, delta)
	}
	return lock + personalRankMembershipDelta(personalRankFavorite, seed, delta) +
		fmt.Sprintf(`DELETE FROM local_personal_rank_favorite WHERE user_id=%s.viewer_id AND total=0
			AND (%s) IN (SELECT %s FROM local_personal_rank_rows WHERE kind=(%s) AND entry_id=(%s));`,
			row, rankGroupColumns, rankGroupColumns, kind, id)
}

func personalFavoriteSplitSQL() string {
	return fmt.Sprintf(`
	INSERT INTO local_personal_rank_favorite(library_id,scope,kind,coverage,ordering,prefix,user_id,total)
	WITH leaf AS MATERIALIZED (
		SELECT r.entry_id,r.kind,r.sort_key FROM local_personal_rank_rows r
		WHERE %[1]s AND r.sort_key>=NEW.prefix AND r.sort_key<NEW.prefix||'~' AND r.ranked=1 AND NEW.ordering<>2
	), liked AS MATERIALIZED (
		SELECT r.sort_key,f.viewer_id FROM leaf r
		JOIN favorites_items f ON f.kind='title' AND f.subject_id=CAST(%[2]s AS TEXT)
	)
	SELECT NEW.library_id,NEW.scope,NEW.kind,NEW.coverage,NEW.ordering,c.prefix,f.viewer_id,COUNT(*)
	FROM liked f JOIN local_personal_rank_counts c ON %[3]s
		AND c.prefix>NEW.prefix AND c.prefix<NEW.prefix||'~'
		AND c.prefix=substr(f.sort_key,1,length(c.prefix))
	GROUP BY c.prefix,f.viewer_id;
	`, personalRankGroup("r", "NEW"), personalRankRatingKey("r"), personalRankGroup("c", "NEW"))
}

func migratePersonalRankFilters(ctx context.Context, tx *sql.Tx, dialect store.Dialect) error {
	if _, err := tx.ExecContext(ctx, personalFavoriteRankSchema(dialect)); err != nil {
		return err
	}
	return backfillPersonalRankFilters(ctx, tx, dialect)
}

func backfillPersonalRankFilters(ctx context.Context, tx *sql.Tx, dialect store.Dialect) error {
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO local_personal_rank_rows(library_id,scope,kind,coverage,ordering,sort_key,entry_id,ranked)
		SELECT 0,scope,kind,coverage,ordering,sort_key,entry_id,1
		FROM local_personal_rank_rows WHERE library_id>0 AND ordering=2`); err != nil {
		return err
	}
	if err := rebuildPersonalRankCounts(ctx, tx, "library_id=0"); err != nil {
		return err
	}
	return rebuildPersonalFavoriteOrders(ctx, tx, dialect, " AND r.ordering<3")
}

func rebuildPersonalFavoriteOrders(ctx context.Context, tx *sql.Tx, dialect store.Dialect, modeFilter string) error {
	key, valid := personalFavoriteSubject(dialect, "f")
	kind, id := personalRankEntryFromKey(key)
	seed := fmt.Sprintf(`SELECT r.library_id,r.scope,r.kind,r.coverage,r.ordering,r.sort_key,f.viewer_id
	FROM favorites_items f JOIN local_personal_rank_rows r ON r.kind=(%s) AND r.entry_id=(%s)
	WHERE %s AND r.ordering<>2`, kind, id, valid)
	return rebuildPersonalMembership(ctx, tx, dialect, personalRankFavorite, seed+modeFilter)
}
