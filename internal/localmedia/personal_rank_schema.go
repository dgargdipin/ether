package localmedia

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

const (
	personalRankRows   = "local_personal_rank_rows"
	personalRankCounts = "local_personal_rank_counts"
	personalRankSpan   = 128
)

// Rank buckets split only when they contain more than personalRankSpan rows.
// Internal buckets hold subtree sizes. Insertions and deletions adjust one
// path, leaving the boundaries of unrelated buckets intact. Encoded keys use
// byte order so both databases calculate the same bucket boundaries.
func personalRankMigration(dialect store.Dialect) string {
	collation := "BINARY"
	if dialect == store.Postgres {
		collation = `"C"`
	}
	schema := fmt.Sprintf(personalRankWatchSchema, collation) + fmt.Sprintf(`
	CREATE TABLE local_personal_rank_rows (
		library_id BIGINT NOT NULL, scope TEXT NOT NULL, kind INTEGER NOT NULL,
		coverage INTEGER NOT NULL, ordering INTEGER NOT NULL,
		sort_key TEXT COLLATE %[1]s NOT NULL, entry_id BIGINT NOT NULL,
		ranked INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (library_id, scope, kind, coverage, ordering, sort_key)
	);
	CREATE INDEX local_personal_rank_applied ON local_personal_rank_rows(library_id, scope, kind, coverage, ordering, sort_key) WHERE ranked=1;
	CREATE INDEX local_personal_rank_entry ON local_personal_rank_rows(kind, entry_id, scope);
	CREATE TABLE local_personal_rank_counts (
		library_id BIGINT NOT NULL, scope TEXT NOT NULL, kind INTEGER NOT NULL,
		coverage INTEGER NOT NULL, ordering INTEGER NOT NULL,
		prefix TEXT COLLATE %[1]s NOT NULL, parent TEXT COLLATE %[1]s NOT NULL,
		total BIGINT NOT NULL, split INTEGER NOT NULL,
		PRIMARY KEY (library_id, scope, kind, coverage, ordering, prefix)
	);
	CREATE INDEX local_personal_rank_children ON local_personal_rank_counts(library_id, scope, kind, coverage, ordering, parent, prefix);
	CREATE INDEX local_personal_rank_empty ON local_personal_rank_counts(library_id, scope, kind, coverage, ordering) WHERE total=0;

	`, collation)

	add := personalRankTriggerWhen(dialect, personalRankRows, "INSERT", "add_rank", "NEW.ranked=0", personalRankWatchLocks(dialect, personalRankRatingKey("NEW"))+personalRankLock(dialect, "NEW")+personalRankWatchPath("NEW", 1)+personalRankAddSQL())
	remove := personalRankTriggerWhen(dialect, personalRankRows, "DELETE", "remove_rank", "OLD.ranked=1", personalRankWatchLocks(dialect, personalRankRatingKey("OLD"))+personalRankLock(dialect, "OLD")+personalRankWatchPath("OLD", -1)+`
		UPDATE local_personal_rank_counts SET total=total-1
		WHERE `+personalRankGroup("local_personal_rank_counts", "OLD")+`
			AND prefix IN (WITH RECURSIVE keys(prefix) AS (
				SELECT CAST('' AS TEXT)
				UNION ALL
				SELECT substr(OLD.sort_key,1,length(keys.prefix)+1)
				FROM keys CROSS JOIN local_personal_rank_counts c WHERE `+personalRankGroup("c", "OLD")+`
					AND c.prefix=keys.prefix AND c.split=1
			) SELECT prefix FROM keys);
		DELETE FROM local_personal_rank_counts
		WHERE `+personalRankGroup("local_personal_rank_counts", "OLD")+` AND total=0
			AND prefix IN (WITH RECURSIVE keys(prefix) AS (
				SELECT CAST('' AS TEXT)
				UNION ALL
				SELECT substr(OLD.sort_key,1,length(keys.prefix)+1)
				FROM keys CROSS JOIN local_personal_rank_counts c WHERE `+personalRankGroup("c", "OLD")+`
					AND c.prefix=keys.prefix AND c.split=1
			 ) SELECT prefix FROM keys);
		DELETE FROM local_personal_rank_watch WHERE `+personalRankGroup("local_personal_rank_watch", "OLD")+` AND total=0;`)
	insertEntry := personalRankTrigger(dialect, personalEntriesTable, "INSERT", "rank", personalRankRowInsert(dialect, "SELECT NEW.library_id,NEW.scope,NEW.kind,NEW.entry_id,NEW.direct,NEW.title,NEW.mtime", false))
	deleteEntry := personalRankTrigger(dialect, personalEntriesTable, "DELETE", "unrank", `DELETE FROM local_personal_rank_rows
		WHERE kind=OLD.kind AND entry_id=OLD.entry_id AND scope=OLD.scope;`)
	when := fmt.Sprintf("NEW.total>%d AND NEW.split=0", personalRankSpan)
	split := personalRankTriggerWhen(dialect, personalRankCounts, "UPDATE OF total", "split", when, personalRankSplitSQL())
	return schema + add + remove + split + insertEntry + deleteEntry + personalRankWatchTriggers(dialect)
}

func personalRankTrigger(dialect store.Dialect, table, event, suffix, body string) string {
	return personalRankTriggerWhen(dialect, table, event, suffix, "", body)
}

func personalRankTriggerWhen(dialect store.Dialect, table, event, suffix, when, body string) string {
	name := table + "_" + suffix
	if dialect == store.Postgres {
		body = strings.ReplaceAll(body, "CAST('' AS TEXT)", `CAST('' AS TEXT) COLLATE "C"`)
		body = strings.ReplaceAll(body, "CAST('~' AS TEXT)", `CAST('~' AS TEXT) COLLATE "C"`)
	}
	if when != "" {
		when = " WHEN (" + when + ")"
	}
	if dialect == store.Postgres {
		return fmt.Sprintf(`CREATE FUNCTION %[1]s() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN %[4]s RETURN NULL; END; $$;
			CREATE TRIGGER %[1]s AFTER %[2]s ON %[3]s FOR EACH ROW%[5]s EXECUTE FUNCTION %[1]s();`,
			name, event, table, body, when)
	}
	return fmt.Sprintf(`CREATE TRIGGER %s AFTER %s ON %s%s BEGIN %s END;`, name, event, table, when, body)
}

func personalRankGroup(a, b string) string {
	var parts []string
	for _, col := range []string{"library_id", "scope", "kind", "coverage", "ordering"} {
		parts = append(parts, a+"."+col+"="+b+"."+col)
	}
	return strings.Join(parts, " AND ")
}

func personalRankRowInsert(dialect store.Dialect, seed string, ranked bool) string {
	titleKey := "lower(hex(e.title))"
	chainKey := "lower(hex((SELECT p.folder_chain FROM local_personal p WHERE p.file_id=e.entry_id)))"
	hex := func(col string) string { return "printf('%016x', " + col + ")" }
	if dialect == store.Postgres {
		titleKey = "encode(convert_to(e.title,'UTF8'),'hex')"
		chainKey = "encode(convert_to((SELECT p.folder_chain FROM local_personal p WHERE p.file_id=e.entry_id),'UTF8'),'hex')"
		hex = func(col string) string { return "lpad(to_hex(" + col + "),16,'0')" }
	}
	dateKey := "(CASE WHEN e.mtime<0 THEN '0' ELSE '1' END)||" + hex("e.mtime")
	rank := "0"
	if ranked {
		rank = "1"
	}
	return `INSERT INTO local_personal_rank_rows(library_id,scope,kind,coverage,ordering,sort_key,entry_id,ranked)
		WITH source(library_id,scope,kind,entry_id,direct,title,mtime) AS (` + seed + `)
		SELECT e.library_id,e.scope,e.kind,c.coverage,o.ordering,
			(CASE o.ordering WHEN 0 THEN ` + titleKey + ` WHEN 1 THEN ` + dateKey + ` ELSE ` + chainKey + `||'!'||` + titleKey + ` END)||'!'||` + hex("e.entry_id") + `, e.entry_id,` + rank + `
		FROM source e
		CROSS JOIN (SELECT 0 AS coverage UNION ALL SELECT 1) c
		CROSS JOIN (SELECT 0 AS ordering UNION ALL SELECT 1 UNION ALL SELECT 2) o
		WHERE (c.coverage=0 OR e.direct=1) AND (o.ordering=0 OR e.kind=1)
		AND (o.ordering<>2 OR (c.coverage=0 AND e.scope=''));`
}

func personalRankAddSQL() string {
	return `
	UPDATE local_personal_rank_rows SET ranked=1
	WHERE ` + personalRankGroup("local_personal_rank_rows", "NEW") + ` AND sort_key=NEW.sort_key;

	INSERT INTO local_personal_rank_counts(library_id,scope,kind,coverage,ordering,prefix,parent,total,split)
	WITH RECURSIVE path(prefix, parent) AS (
		SELECT CAST('' AS TEXT), CAST('~' AS TEXT)
		UNION ALL
		SELECT substr(NEW.sort_key,1,length(path.prefix)+1),path.prefix
		FROM path CROSS JOIN local_personal_rank_counts c WHERE ` + personalRankGroup("c", "NEW") + ` AND c.prefix=path.prefix AND c.split=1
	)
	SELECT NEW.library_id,NEW.scope,NEW.kind,NEW.coverage,NEW.ordering,prefix,parent,1,0 FROM path WHERE 1=1
	ON CONFLICT(library_id,scope,kind,coverage,ordering,prefix)
	DO UPDATE SET total=local_personal_rank_counts.total+1;`
}

func personalRankSplitSQL() string {
	return fmt.Sprintf(`
	INSERT INTO local_personal_rank_counts(library_id,scope,kind,coverage,ordering,prefix,parent,total,split)
	WITH RECURSIVE keys AS MATERIALIZED (
		SELECT r.sort_key FROM local_personal_rank_rows r
		WHERE %[1]s AND r.sort_key>=NEW.prefix AND r.sort_key<NEW.prefix||'~' AND r.ranked=1
	), ends AS (
		SELECT MIN(sort_key) AS first,MAX(sort_key) AS last FROM keys
	), shared(depth) AS (
		SELECT length(NEW.prefix)
		UNION ALL
		SELECT depth+1 FROM shared CROSS JOIN ends
		WHERE substr(first,depth+1,1)=substr(last,depth+1,1) AND depth<length(first)
	), split_at AS (
		SELECT MAX(depth) AS depth FROM shared
	), children AS (
		SELECT substr(sort_key,1,depth+1) AS prefix,substr(sort_key,1,depth) AS parent,COUNT(*) AS total
		FROM keys CROSS JOIN split_at GROUP BY substr(sort_key,1,depth+1),substr(sort_key,1,depth)
		UNION ALL
		SELECT substr(first,1,shared.depth),substr(first,1,shared.depth-1),NEW.total
		FROM shared CROSS JOIN ends WHERE shared.depth>length(NEW.prefix)
	)
	SELECT NEW.library_id,NEW.scope,NEW.kind,NEW.coverage,NEW.ordering,prefix,parent,total,
		CASE WHEN total>%[2]d THEN 1 ELSE 0 END FROM children;

	INSERT INTO local_personal_rank_watch(library_id,scope,kind,coverage,ordering,prefix,user_id,total)
	WITH leaf AS MATERIALIZED (
		SELECT r.entry_id,r.kind,r.sort_key FROM local_personal_rank_rows r
		WHERE %[1]s AND r.sort_key>=NEW.prefix AND r.sort_key<NEW.prefix||'~' AND r.ranked=1 AND NEW.ordering<>2
	), viewed AS MATERIALIZED (
		SELECT r.sort_key,w.user_id FROM leaf r
		JOIN state_watch w ON w.rating_key=%[4]s AND w.view_count>0
	)
	SELECT NEW.library_id,NEW.scope,NEW.kind,NEW.coverage,NEW.ordering,c.prefix,w.user_id,COUNT(*)
	FROM viewed w JOIN local_personal_rank_counts c ON %[5]s
		AND c.prefix>NEW.prefix AND c.prefix<NEW.prefix||'~'
		AND c.prefix=substr(w.sort_key,1,length(c.prefix))
	GROUP BY c.prefix,w.user_id;

	UPDATE local_personal_rank_counts SET split=1 WHERE %[3]s AND prefix=NEW.prefix;
	`, personalRankGroup("r", "NEW"), personalRankSpan, personalRankGroup("local_personal_rank_counts", "NEW"), personalRankRatingKey("r"), personalRankGroup("c", "NEW"))
}

func personalRankLock(dialect store.Dialect, row string) string {
	if dialect != store.Postgres {
		return ""
	}
	return fmt.Sprintf(`
		INSERT INTO local_personal_rank_counts
		VALUES(%[1]s.library_id,%[1]s.scope,%[1]s.kind,%[1]s.coverage,%[1]s.ordering,'','~',0,0)
		ON CONFLICT DO NOTHING;
		UPDATE local_personal_rank_counts SET total=total WHERE %[2]s AND prefix='';
	`, row, personalRankGroup("local_personal_rank_counts", row))
}

func migratePersonalRank(ctx context.Context, tx *sql.Tx, dialect store.Dialect) error {
	if _, err := tx.ExecContext(ctx, personalRankMigration(dialect)); err != nil {
		return err
	}
	return rebuildPersonalRankData(ctx, tx, dialect)
}
