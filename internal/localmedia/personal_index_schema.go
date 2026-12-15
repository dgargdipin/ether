package localmedia

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/braedonsaunders/ether/internal/store"
)

// Each entry appears in its direct parent and every ancestor scope. Keeping
// the scope in the ordered index lets subtree reads seek by title or date
// without sorting the subtree or walking unrelated folders.
const personalIndexSchema = `
CREATE INDEX local_personal_library_chain ON local_personal(library_id, folder_chain, title, file_id);
CREATE TABLE local_personal_entries (
	library_id BIGINT NOT NULL,
	scope TEXT NOT NULL,
	kind INTEGER NOT NULL,
	entry_id BIGINT NOT NULL,
	direct INTEGER NOT NULL,
	title TEXT NOT NULL,
	mtime BIGINT NOT NULL,
	PRIMARY KEY (kind, entry_id, scope)
);
CREATE INDEX local_personal_entries_title ON local_personal_entries(library_id, scope, kind, title, entry_id);
CREATE INDEX local_personal_entries_date ON local_personal_entries(library_id, scope, kind, mtime, entry_id);
CREATE INDEX local_personal_entries_direct_title ON local_personal_entries(library_id, scope, kind, direct, title, entry_id);
CREATE INDEX local_personal_entries_direct_date ON local_personal_entries(library_id, scope, kind, direct, mtime, entry_id);
CREATE TABLE local_personal_counts (
	library_id BIGINT NOT NULL,
	scope TEXT NOT NULL,
	kind INTEGER NOT NULL,
	direct INTEGER NOT NULL,
	total BIGINT NOT NULL,
	PRIMARY KEY (library_id, scope, kind, direct)
);
`

func personalEntryInsert(seed string) string {
	return `INSERT INTO local_personal_entries(library_id, scope, kind, entry_id, direct, title, mtime)
	WITH RECURSIVE scopes(library_id, scope, kind, entry_id, direct, title, mtime) AS (
		` + seed + `
		UNION ALL
		SELECT s.library_id, COALESCE(f.parent_path, ''), s.kind, s.entry_id, 0, s.title, s.mtime
		FROM scopes s LEFT JOIN local_personal_folders f ON f.library_id=s.library_id AND f.path=s.scope
		WHERE s.scope<>''
	)
	SELECT library_id, scope, kind, entry_id, direct, title, mtime FROM scopes;`
}

const personalEntriesTable = "local_personal_entries"
const personalCountsTable = "local_personal_counts"

func personalEntriesBackfill() string {
	return personalEntryInsert(`SELECT library_id, parent_path, 0, id, 1, name, CAST(0 AS BIGINT) FROM local_personal_folders`) +
		personalEntryInsert(`SELECT library_id, parent_path, 1, file_id, 1, title, mtime FROM local_personal`)
}

func personalIndexBackfill() string {
	return personalEntriesBackfill() + `
	INSERT INTO local_personal_counts
	SELECT library_id, scope, kind, direct, COUNT(*) FROM local_personal_entries
	GROUP BY library_id, scope, kind, direct;
	`
}

func restorePersonalIndex(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
	return func(ctx context.Context, tx *sql.Tx) error {
		switch version := store.RestoreSourceVersion(ctx, "localmedia"); {
		case version < 5:
			// Derived tables are empty. The restore transaction has
			// resumed their triggers, which fill counts and ranks.
			_, err := tx.ExecContext(ctx, personalEntriesBackfill())
			return err
		case version < 6:
			return RebuildPersonalRanks(ctx, tx, store.RestoreDialect(ctx))
		case version < personalFilterSchemaVersion:
			return backfillPersonalRankFilters(ctx, tx, store.RestoreDialect(ctx))
		default:
			// The newer dump already includes both index generations.
			return nil
		}
	}, nil
}

func personalIndexMigration(dialect store.Dialect) string {
	migration := personalIndexSchema + personalIndexBackfill()
	trigger := func(table, event, suffix, body string) string {
		name := table + "_" + suffix
		if dialect == store.Postgres {
			return fmt.Sprintf(`CREATE FUNCTION %[1]s() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN %[4]s RETURN NULL; END; $$;
				CREATE TRIGGER %[1]s AFTER %[2]s ON %[3]s FOR EACH ROW EXECUTE FUNCTION %[1]s();`,
				name, event, table, body)
		}
		return fmt.Sprintf(`CREATE TRIGGER %s AFTER %s ON %s BEGIN %s END;`, name, event, table, body)
	}

	const entries = personalEntriesTable
	migration += trigger(entries, "INSERT", "add_count", `
		INSERT INTO local_personal_counts(library_id, scope, kind, direct, total)
		VALUES(NEW.library_id, NEW.scope, NEW.kind, NEW.direct, 1)
		ON CONFLICT(library_id, scope, kind, direct) DO UPDATE SET total=local_personal_counts.total+1;`)
	migration += trigger(entries, "DELETE", "remove_count", `
		UPDATE local_personal_counts SET total=total-1
		WHERE library_id=OLD.library_id AND scope=OLD.scope AND kind=OLD.kind AND direct=OLD.direct;
		DELETE FROM local_personal_counts WHERE library_id=OLD.library_id AND scope=OLD.scope
		AND kind=OLD.kind AND direct=OLD.direct AND total=0;`)

	for _, src := range []struct {
		table, id, title, mtime string
		kind                    int
	}{
		{"local_personal_folders", "id", "NEW.name", "CAST(0 AS BIGINT)", 0},
		{"local_personal", "file_id", "NEW.title", "NEW.mtime", 1},
	} {
		add := personalEntryInsert(fmt.Sprintf("SELECT NEW.library_id, NEW.parent_path, %d, NEW.%s, 1, %s, %s",
			src.kind, src.id, src.title, src.mtime))
		remove := fmt.Sprintf("DELETE FROM local_personal_entries WHERE kind=%d AND entry_id=OLD.%s;", src.kind, src.id)
		migration += trigger(src.table, "INSERT", "add_entries", add)
		migration += trigger(src.table, "DELETE", "remove_entries", remove)
		migration += trigger(src.table, "UPDATE", "replace_entries", remove+add)
	}
	return migration
}
