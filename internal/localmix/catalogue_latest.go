package localmix

import (
	"context"
	"database/sql"
	"errors"
	"strconv"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A Local folders library's "latest" (Emby and Jellyfin Items/Latest and
// Suggestions, Plex hubs) orders its matched catalogue titles by date added:
// a movie's release date, a series' latest aired episode. Read from the
// title table, that page reads and sorts every member of the library. Each
// local membership row therefore carries a copy of its title's type and date
// added (title_type, title_added_ts), and an index orders the members of a
// library by them, so the page walks the library in date order and stops at
// its LIMIT.
//
// The copies change with the title, in the same statement:
//
//   - a membership row takes them from its title when it is inserted or
//     moved (a title that does not exist yet leaves them NULL);
//   - a movie or series inserted, or a title whose key, type, release date
//     or series date added changes, writes them to every local membership
//     row of its key.
//
// A deleted title leaves its copies behind; every reader joins the title,
// so they are never read. A title inserted again rewrites them.
//
// The upgrade is online. Version 1 adds the two columns (no rows are read),
// version 2 builds the indexes as online index work, and version 3 installs
// the triggers in its first chunk and then copies a page of members per
// writer turn. Readers walk the projection only once version 3 is recorded
// (core.LocalCatalogueLatestComponent); until then they sort the members as
// before, so they are correct throughout the backfill.
const (
	latestComponent = core.LocalCatalogueLatestComponent
	latestIndexes   = 2
	latestBackfill  = core.LocalCatalogueLatestVersion
)

// latestPage is how many membership rows one backfill turn copies.
var latestPage = 2000

const latestColumns = `
ALTER TABLE libraries_catalogue_members ADD COLUMN title_type TEXT;
ALTER TABLE libraries_catalogue_members ADD COLUMN title_added_ts BIGINT;`

// The title triggers find a key's local membership rows through the first
// index; the page walks the second in (type, date added DESC, key) order.
const latestIndexSQL = `
CREATE INDEX local_catalogue_member_key ON libraries_catalogue_members(key) WHERE source_id LIKE 'local:%';
CREATE INDEX local_catalogue_latest ON libraries_catalogue_members(source_id,title_type,title_added_ts DESC,key) WHERE source_id LIKE 'local:%';`

// latestAdded is a title row's date added: the order of a movie or series
// "latest" page (catalog browseSortColumn for SortAdded).
func latestAdded(row string) string {
	return "CASE WHEN " + row + ".type='show' THEN " + row + ".show_added_ts ELSE " + row + ".released_ts END"
}

const latestTitleChanged = "OLD.key<>NEW.key OR OLD.type<>NEW.type OR OLD.released_ts<>NEW.released_ts OR OLD.show_added_ts<>NEW.show_added_ts"

// latestWriteMembers copies a title row's facts to its local memberships.
func latestWriteMembers(row string) string {
	return `UPDATE libraries_catalogue_members SET title_type=` + row + `.type,title_added_ts=` + latestAdded(row) + `
		WHERE key=` + row + `.key AND source_id LIKE 'local:%';`
}

func sqliteLatestTriggers() string {
	member := `UPDATE libraries_catalogue_members SET title_type=t.type,title_added_ts=` + latestAdded("t") + `
		FROM (SELECT type,released_ts,show_added_ts FROM catalog_titles WHERE key=NEW.key) t
		WHERE source_id=NEW.source_id AND key=NEW.key;`
	return `
CREATE TRIGGER libraries_catalogue_members_latest_insert AFTER INSERT ON libraries_catalogue_members
	WHEN NEW.source_id LIKE 'local:%' BEGIN ` + member + ` END;
CREATE TRIGGER libraries_catalogue_members_latest_move AFTER UPDATE OF source_id,key ON libraries_catalogue_members
	WHEN NEW.source_id LIKE 'local:%' BEGIN ` + member + ` END;
CREATE TRIGGER catalog_titles_local_latest_insert AFTER INSERT ON catalog_titles
	WHEN NEW.type IN ('movie','show') BEGIN ` + latestWriteMembers("NEW") + ` END;
CREATE TRIGGER catalog_titles_local_latest_update AFTER UPDATE OF key,type,released_ts,show_added_ts ON catalog_titles
	WHEN ` + latestTitleChanged + ` BEGIN ` + latestWriteMembers("NEW") + ` END;`
}

// On PostgreSQL a membership row takes its copies before it is written, so
// no UPDATE (and none of the statement triggers on the membership table)
// follows. A title change probes for local membership first: an UPDATE that
// changes no row would still fire those statement triggers.
func postgresLatestTriggers() string {
	return `
CREATE FUNCTION libraries_catalogue_members_latest() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	SELECT t.type,` + latestAdded("t") + ` INTO NEW.title_type,NEW.title_added_ts
		FROM catalog_titles t WHERE t.key=NEW.key;
	RETURN NEW;
END $$;
CREATE TRIGGER libraries_catalogue_members_latest BEFORE INSERT OR UPDATE OF source_id,key ON libraries_catalogue_members
	FOR EACH ROW WHEN (NEW.source_id LIKE 'local:%') EXECUTE FUNCTION libraries_catalogue_members_latest();
CREATE FUNCTION catalog_titles_local_latest() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	IF EXISTS (SELECT 1 FROM libraries_catalogue_members WHERE key=NEW.key AND source_id LIKE 'local:%') THEN
		` + latestWriteMembers("NEW") + `
	END IF;
	RETURN NULL;
END $$;
CREATE TRIGGER catalog_titles_local_latest_insert AFTER INSERT ON catalog_titles
	FOR EACH ROW WHEN (NEW.type IN ('movie','show')) EXECUTE FUNCTION catalog_titles_local_latest();
CREATE TRIGGER catalog_titles_local_latest_update AFTER UPDATE OF key,type,released_ts,show_added_ts ON catalog_titles
	FOR EACH ROW WHEN (` + latestTitleChanged + `) EXECUTE FUNCTION catalog_titles_local_latest();`
}

func init() {
	store.RegisterAfter(latestComponent, "catalog", "libraries", "localmedia", "localmedia_mixed")
	store.Register(latestComponent, 1, latestColumns)
	store.Register(latestComponent, latestIndexes, latestIndexSQL)
	store.Register(latestComponent, latestBackfill, "")
	store.RegisterSQLiteChunks(latestComponent, latestBackfill, latestChunk(store.SQLite))
	store.RegisterPostgresChunks(latestComponent, latestBackfill, latestChunk(store.Postgres))
	store.RegisterRestore(latestComponent, func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			// A dump from before the projection carries no copies.
			if store.RestoreSourceVersion(ctx, latestComponent) >= latestBackfill {
				return nil
			}
			_, err := tx.ExecContext(ctx, latestCopy(""))
			return err
		}, nil
	})
}

// The backfill walks local membership in key order, through the key index
// version 2 builds. A page ends at a key, so a title that belongs to several
// libraries is copied for all of them in one turn. The cursor is the last
// key copied.
const latestFirstCursor = "start"

// latestCopy copies every title's facts to its local memberships in the
// range where (an empty where copies all of them).
func latestCopy(where string) string {
	if where != "" {
		where = " AND " + where
	}
	return `UPDATE libraries_catalogue_members SET
		title_type=(SELECT t.type FROM catalog_titles t WHERE t.key=libraries_catalogue_members.key),
		title_added_ts=(SELECT ` + latestAdded("t") + ` FROM catalog_titles t WHERE t.key=libraries_catalogue_members.key)
		WHERE source_id LIKE 'local:%'` + where
}

func latestChunk(dialect store.Dialect) func(context.Context, *sql.Tx, string) (string, bool, error) {
	return func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		if cursor == "" {
			// The triggers keep every row current from here on, before and
			// after the backfill copies it.
			ddl := sqliteLatestTriggers()
			if dialect == store.Postgres {
				ddl = postgresLatestTriggers()
			}
			_, err := tx.ExecContext(ctx, ddl)
			return latestFirstCursor, false, err
		}
		after, bounds := "", []any(nil)
		if cursor != latestFirstCursor {
			at, err := strconv.ParseInt(cursor, 10, 64)
			if err != nil {
				return cursor, false, err
			}
			after, bounds = " AND key>?", []any{at}
		}
		page := "SELECT key FROM libraries_catalogue_members WHERE source_id LIKE 'local:%'" + after
		var last int64
		err := tx.QueryRowContext(ctx, page+" ORDER BY key LIMIT 1 OFFSET ?", append(bounds[:len(bounds):len(bounds)], latestPage-1)...).Scan(&last)
		if errors.Is(err, sql.ErrNoRows) {
			err = tx.QueryRowContext(ctx, page+" ORDER BY key DESC LIMIT 1", bounds...).Scan(&last)
		}
		if errors.Is(err, sql.ErrNoRows) {
			return cursor, true, nil
		}
		if err != nil {
			return cursor, false, err
		}
		if _, err := tx.ExecContext(ctx, latestCopy("key<=?"+after), append([]any{last}, bounds...)...); err != nil {
			return cursor, false, err
		}
		return strconv.FormatInt(last, 10), false, nil
	}
}
