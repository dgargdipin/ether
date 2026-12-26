package localmedia

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/braedonsaunders/ether/internal/store"
)

const localAddedSchemaVersion = 24
const localAddedMemberUpdatesVersion = 27

const localAddedColumn = `ALTER TABLE libraries_catalogue_members ADD COLUMN local_added_at BIGINT;`

// Two directions keep both undated rows and the ascending key tie in place.
const localAddedIndexes = `
CREATE INDEX local_catalogue_added_asc ON libraries_catalogue_members
	(source_id, (local_added_at IS NULL), local_added_at ASC, key) WHERE source_id LIKE 'local:%';
CREATE INDEX local_catalogue_added_desc ON libraries_catalogue_members
	(source_id, (local_added_at IS NULL), local_added_at DESC, key) WHERE source_id LIKE 'local:%';`

const localAddedBackfill = `
	WITH dates AS (
		SELECT 'local:' || CAST(r.library_id AS TEXT) AS source_id, f.title_key AS key,
			MIN(NULLIF(f.created_at,0)) AS added_at
		FROM local_files f JOIN local_roots r ON r.id=f.root_id
		WHERE f.match_state='matched' AND f.title_key<>0
		GROUP BY r.library_id,f.title_key
	)
	UPDATE libraries_catalogue_members AS m SET local_added_at=d.added_at
	FROM dates d WHERE m.source_id=d.source_id AND m.key=d.key;`

func init() {
	store.Register("localmedia", localAddedSchemaVersion, "SELECT 1;")
	store.RegisterSQLiteApply("localmedia", localAddedSchemaVersion, func(ctx context.Context, tx *sql.Tx) error {
		return execWithCatalogueMembers(ctx, tx, store.SQLite,
			localAddedColumn+localAddedBackfill+localAddedIndexes+sqliteLocalAddedTriggers())
	})
	store.RegisterPostgresApply("localmedia", localAddedSchemaVersion, func(ctx context.Context, tx *sql.Tx) error {
		return execWithCatalogueMembers(ctx, tx, store.Postgres,
			localAddedColumn+localAddedBackfill+localAddedIndexes+postgresLocalAddedTriggers(false))
	})
	store.Register("localmedia", localAddedMemberUpdatesVersion, "SELECT 1;")
	store.RegisterPostgresApply("localmedia", localAddedMemberUpdatesVersion, func(ctx context.Context, tx *sql.Tx) error {
		return execWithCatalogueMembers(ctx, tx, store.Postgres, postgresLocalAddedMemberUpdates()+postgresLocalAddedTriggers(true))
	})
	store.RegisterRestore("localmedia_added_times", func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			if store.RestoreSourceVersion(ctx, "localmedia") >= localAddedSchemaVersion {
				return nil
			}
			return execWithCatalogueMembers(ctx, tx, store.RestoreDialect(ctx), localAddedBackfill)
		}, nil
	})
}

// The migration order puts libraries first when it is registered. Binaries
// that register localmedia without libraries have no membership table.
func execWithCatalogueMembers(ctx context.Context, tx *sql.Tx, dialect store.Dialect, statement string) error {
	query := `SELECT EXISTS (SELECT 1 FROM sqlite_schema WHERE type='table' AND name='libraries_catalogue_members')`
	if dialect == store.Postgres {
		query = `SELECT to_regclass('libraries_catalogue_members') IS NOT NULL`
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, query).Scan(&exists); err != nil || !exists {
		return err
	}
	_, err := tx.ExecContext(ctx, statement)
	return err
}

func sqliteLocalAddedTriggers() string {
	updated := func(row string) string {
		return fmt.Sprintf(`UPDATE libraries_catalogue_members SET local_added_at=(
			SELECT MIN(NULLIF(f.created_at,0)) FROM local_files f JOIN local_roots r ON r.id=f.root_id
			WHERE f.match_state='matched' AND f.title_key<>0 AND f.title_key=%[1]s.title_key
			AND r.library_id=(SELECT library_id FROM local_roots WHERE id=%[1]s.root_id))
		WHERE %[1]s.match_state='matched' AND %[1]s.title_key<>0 AND key=%[1]s.title_key
		AND source_id=(SELECT 'local:' || CAST(library_id AS TEXT) FROM local_roots WHERE id=%[1]s.root_id);`, row)
	}
	schema := personalRankTriggerWhen(store.SQLite, "local_files", "INSERT", "added_time", "NEW.match_state='matched' AND NEW.title_key<>0", updated("NEW"))
	schema += personalRankTriggerWhen(store.SQLite, "local_files", "DELETE", "added_time_delete", "OLD.match_state='matched' AND OLD.title_key<>0", updated("OLD"))
	const groupChanged = "OLD.root_id<>NEW.root_id OR OLD.title_key<>NEW.title_key OR OLD.match_state<>NEW.match_state"
	// Recompute the destination once for an in-group timestamp edit, and
	// both affected groups when a file leaves or joins a different group.
	schema += personalRankTriggerWhen(store.SQLite, "local_files", "UPDATE OF root_id,title_key,match_state,created_at", "added_time_new",
		"("+groupChanged+" OR OLD.created_at<>NEW.created_at) AND NEW.match_state='matched' AND NEW.title_key<>0", updated("NEW"))
	schema += personalRankTriggerWhen(store.SQLite, "local_files", "UPDATE OF root_id,title_key,match_state", "added_time_old",
		"("+groupChanged+") AND OLD.match_state='matched' AND OLD.title_key<>0", updated("OLD"))
	// Match writes may insert membership after updating the file.
	schema += personalRankTriggerWhen(store.SQLite, "libraries_catalogue_members", "INSERT", "added_time", "NEW.source_id LIKE 'local:%'", `
		UPDATE libraries_catalogue_members SET local_added_at=(
			SELECT MIN(NULLIF(f.created_at,0)) FROM local_files f JOIN local_roots r ON r.id=f.root_id
			WHERE f.match_state='matched' AND f.title_key<>0 AND f.title_key=NEW.key
			AND r.library_id=CAST(substr(NEW.source_id,7) AS BIGINT))
		WHERE source_id=NEW.source_id AND key=NEW.key;`)
	return schema
}

// Version 24 creates the original triggers. Version 25 replaces just their
// functions so existing triggers keep their bindings and transition tables.
func postgresLocalAddedTriggers(replace bool) string {
	const before = "OLD TABLE AS old_files"
	const after = "NEW TABLE AS new_files"
	// Each ID can appear once in each transition table. A file whose added-date
	// inputs are unchanged contributes two identical rows and can be skipped.
	// Grouping the two inputs avoids a nested-loop join between unindexed tables.
	const edits = `SELECT root_id,title_key,match_state FROM (
			SELECT id,root_id,title_key,match_state,created_at FROM old_files
			UNION ALL
			SELECT id,root_id,title_key,match_state,created_at FROM new_files
		) versions GROUP BY id,root_id,title_key,match_state,created_at HAVING COUNT(*)=1`
	schema := postgresLocalAddedTrigger(replace, "local_files", "INSERT", "insert", after, localAddedPairs("SELECT root_id,title_key,match_state FROM new_files"), replace)
	schema += postgresLocalAddedTrigger(replace, "local_files", "DELETE", "delete", before, localAddedPairs("SELECT root_id,title_key,match_state FROM old_files"), replace)
	schema += postgresLocalAddedTrigger(replace, "local_files", "UPDATE", "update", before+" "+after, localAddedPairs(edits), replace)
	schema += postgresLocalAddedTrigger(replace, "libraries_catalogue_members", "INSERT", "members", "NEW TABLE AS new_members", `
		SELECT source_id, key, CAST(substr(source_id,7) AS BIGINT) AS library_id FROM new_members
		WHERE source_id LIKE 'local:%'`, replace)
	return schema
}

func localAddedPairs(rows string) string {
	return `SELECT DISTINCT 'local:' || CAST(r.library_id AS TEXT) AS source_id, f.title_key AS key, r.library_id
		FROM (` + rows + `) f JOIN local_roots r ON r.id=f.root_id
		WHERE f.match_state='matched' AND f.title_key<>0`
}

func postgresLocalAddedMemberUpdates() string {
	// A date-only update preserves the membership key. EXCEPT also avoids
	// repeating work when an update keeps the same set of membership keys.
	return postgresLocalAddedTrigger(false, "libraries_catalogue_members", "UPDATE", "members_update",
		"OLD TABLE AS old_members NEW TABLE AS new_members", `
		SELECT source_id,key,CAST(substr(source_id,7) AS BIGINT) AS library_id
		FROM (
			SELECT source_id,key FROM new_members WHERE source_id LIKE 'local:%'
			EXCEPT
			SELECT source_id,key FROM old_members WHERE source_id LIKE 'local:%'
		) joined_members`, true) + `
		CREATE FUNCTION local_added_time_members_leave() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			NEW.local_added_at := NULL;
			RETURN NEW;
		END; $$;
		CREATE TRIGGER local_added_time_members_leave BEFORE UPDATE OF source_id ON libraries_catalogue_members
		FOR EACH ROW WHEN (OLD.source_id LIKE 'local:%' AND NEW.source_id NOT LIKE 'local:%')
		EXECUTE FUNCTION local_added_time_members_leave();`
}

func postgresLocalAddedTrigger(replace bool, table, event, suffix, references, pairs string, skipEmpty bool) string {
	name := "local_added_time_" + suffix
	// Take one lock per affected library for both file and membership
	// changes, even when the statement touches thousands of titles. A
	// separate statement sees the changes of a writer we waited for.
	//
	// The lateral aggregate lets PostgreSQL look up each affected title
	// through local_files_title_key and returns NULL if its last file left.
	create := "CREATE"
	if replace {
		create = "CREATE OR REPLACE"
	}
	guard := ""
	if skipEmpty {
		guard = "\n\t\t\tIF NOT FOUND THEN RETURN NULL; END IF;"
	}
	schema := fmt.Sprintf(`%[3]s FUNCTION %[1]s() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			PERFORM pg_advisory_xact_lock(lock_id) FROM (
				SELECT DISTINCT hashtextextended('ether.local-added:' || source_id, 0) AS lock_id FROM (%[2]s) p
			) locks ORDER BY lock_id;%[4]s
			WITH dates AS (
				SELECT p.source_id,p.key,d.added_at
				FROM (%[2]s) p CROSS JOIN LATERAL (
					SELECT MIN(NULLIF(f.created_at,0)) AS added_at
					FROM local_files f JOIN local_roots r ON r.id=f.root_id
					WHERE f.match_state='matched' AND f.title_key<>0 AND f.title_key=p.key AND r.library_id=p.library_id
				) d
			)
			UPDATE libraries_catalogue_members m SET local_added_at=d.added_at FROM dates d
			WHERE m.source_id=d.source_id AND m.key=d.key AND m.local_added_at IS DISTINCT FROM d.added_at;
			RETURN NULL;
		END; $$;`, name, pairs, create, guard)
	if replace {
		return schema
	}
	return schema + fmt.Sprintf(`
		CREATE TRIGGER %[1]s AFTER %[2]s ON %[3]s REFERENCING %[4]s FOR EACH STATEMENT EXECUTE FUNCTION %[1]s();`,
		name, event, table, references)
}
