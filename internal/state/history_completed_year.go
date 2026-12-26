package state

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

var completedYearTables = []string{"state_completed_year_event", "state_completed_year_title", "state_completed_year_count"}
var completedYearHistoryTables = append([]string{"state_history"}, completedYearTables...)

func purgeViewerCompletedYears(ctx context.Context, tx *sql.Tx, id int64) error {
	// Deleting or moving the history already removes the projected plays.
	// The rollup also leaves empty year rows, so clear the source viewer's
	// projection in dependency order.
	for _, table := range completedYearTables {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE user_id=?", id); err != nil {
			return err
		}
	}
	return nil
}

func init() {
	const component = "state_completed_year"
	store.RegisterAfter(component, "state")
	store.RegisterAfter(component, "catalog_identity_ancestry")
	store.Register(component, 1, completedYearSchema(false))
	store.RegisterDialect(component, 1, store.Postgres,
		"LOCK TABLE state_history,catalog_allocated_child IN SHARE ROW EXCLUSIVE MODE;"+completedYearSchema(true))
	// The plays are projected after the server listens, in chunks of
	// history; the triggers above roll each one up as it lands. Until the
	// backfill is done, CompletedCounts counts the history as v0.4.1 did.
	store.RegisterBackfill(completedYearBackfill, component, 1, completedYearChunk(false), completedYearChunk(true))
	for _, table := range completedYearTables {
		store.RegisterLocalTable(table)
	}
	store.RegisterRestore(component, func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			for _, table := range completedYearTables {
				if _, err := tx.ExecContext(ctx, "DELETE FROM "+table); err != nil {
					return err
				}
			}
			project := completedYearProject(store.RestoreDialect(ctx) == store.Postgres)
			_, err := tx.ExecContext(ctx, "INSERT INTO state_completed_year_event "+project(""))
			return err
		}, nil
	}, completedYearTables...)
}

const completedYearBackfill = "state_completed_year_backfill"

// completedYearRows is the most history rows one chunk projects.
const completedYearRows = 2000

func completedYearChunk(pg bool) store.BackfillChunk {
	project := completedYearProject(pg)
	return func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		r, err := store.NextKeyRange(ctx, tx, "state_history", "state_history", "id", cursor, completedYearRows)
		if err != nil {
			return "", false, err
		}
		if pg {
			// The history and ancestry triggers keep the projection; hold
			// the range's plays, and the ancestry rows of their keys, still
			// while this chunk projects them: a reparent or unallocate
			// already written commits before the projection below reads
			// (each statement reads afresh), and one written after waits
			// and moves the rows this chunk wrote. A key's ancestry row is
			// written with its allocation (saveAllocatedAncestry), before
			// any play can name it, so no row is held for a key without one.
			if _, err := tx.ExecContext(ctx, "SELECT 1 FROM state_history WHERE "+r.Where+" ORDER BY id FOR SHARE", r.Args...); err != nil {
				return "", false, err
			}
			if _, err := tx.ExecContext(ctx, "SELECT 1 FROM catalog_allocated_child WHERE key IN (SELECT rating_key FROM state_history WHERE "+
				r.Where+" AND completed=1) ORDER BY key FOR SHARE", r.Args...); err != nil {
				return "", false, err
			}
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO state_completed_year_event "+project(" AND "+r.Where)+
			" ON CONFLICT(event_id) DO NOTHING", r.Args...); err != nil {
			return "", false, err
		}
		return r.Next, r.Last, nil
	}
}

func completedYearTitle(key, show string) string {
	return "CASE WHEN " + key + "/1000000000000000=1 THEN " + key + " ELSE " + store.CatalogShowKeySQL(key, show) + " END"
}

func completedYearProject(pg bool) func(string) string {
	year := "CAST(strftime('%Y',(viewed_at/1000000000 - CASE WHEN viewed_at<0 AND viewed_at%1000000000<>0 THEN 1 ELSE 0 END),'unixepoch') AS INTEGER)"
	if pg {
		year = "CAST(EXTRACT(YEAR FROM (TIMESTAMP 'epoch' + floor(viewed_at::numeric/1000000000) * INTERVAL '1 second')) AS INTEGER)"
	}

	return func(where string) string {
		return `SELECT id,user_id,` + year + `,viewed_at,rating_key,COALESCE(` + completedYearTitle("rating_key", "a.show_key") + `,0)
 FROM state_history LEFT JOIN catalog_allocated_child a ON a.key=rating_key
 WHERE completed=1` + where
	}
}

// Keep one reference count per title and calendar year so deleting one of
// several plays cannot remove a title from the year's distinct counts.
func completedYearSchema(pg bool) string {
	project := completedYearProject(pg)
	var sql strings.Builder
	sql.WriteString(`
CREATE TABLE state_completed_year_event (
 event_id BIGINT PRIMARY KEY, user_id BIGINT NOT NULL, year INTEGER NOT NULL, viewed_at BIGINT NOT NULL,
 rating_key BIGINT NOT NULL, title_key BIGINT NOT NULL
);
CREATE INDEX state_completed_year_event_key ON state_completed_year_event(rating_key);
CREATE INDEX state_completed_year_event_window ON state_completed_year_event(user_id,viewed_at,title_key);
CREATE INDEX state_completed_year_event_title ON state_completed_year_event(user_id,title_key,viewed_at);
CREATE TABLE state_completed_year_title (
 user_id BIGINT NOT NULL, year INTEGER NOT NULL, title_key BIGINT NOT NULL, plays BIGINT NOT NULL,
 PRIMARY KEY(user_id,year,title_key)
);
CREATE TABLE state_completed_year_count (
 user_id BIGINT NOT NULL, year INTEGER NOT NULL, movies BIGINT NOT NULL, shows BIGINT NOT NULL,
 PRIMARY KEY(user_id,year)
);
` + store.BackfillPending(completedYearBackfill))
	// Update the year row first. On PostgreSQL this serializes changes to
	// the same year before checking whether a title crossed zero plays.
	lockYear := func(row string) string {
		conflict := "DO NOTHING"
		if pg {
			conflict = "DO UPDATE SET movies=state_completed_year_count.movies"
		}
		return fmt.Sprintf(`INSERT INTO state_completed_year_count VALUES (%[1]s.user_id,%[1]s.year,0,0)
 ON CONFLICT(user_id,year) %[2]s;
`, row, conflict)
	}
	titleMatch := func(row string) string {
		return fmt.Sprintf("user_id=%[1]s.user_id AND year=%[1]s.year AND title_key=%[1]s.title_key AND title_key<>0", row)
	}
	bump := func(row, direction string) string {
		return fmt.Sprintf(`UPDATE state_completed_year_count SET
 movies=movies %[2]s CASE WHEN %[1]s.title_key/1000000000000000=1 THEN 1 ELSE 0 END,
 shows=shows %[2]s CASE WHEN %[1]s.title_key/1000000000000000=2 THEN 1 ELSE 0 END
 WHERE user_id=%[1]s.user_id AND year=%[1]s.year AND EXISTS(
  SELECT 1 FROM state_completed_year_title WHERE %[3]s AND plays=1
 );
`, row, direction, titleMatch(row))
	}
	add := lockYear("new") + `INSERT INTO state_completed_year_title SELECT new.user_id,new.year,new.title_key,1 WHERE new.title_key<>0
 ON CONFLICT(user_id,year,title_key) DO UPDATE SET plays=state_completed_year_title.plays+1;
` + bump("new", "+")
	remove := lockYear("old") + bump("old", "-") + `UPDATE state_completed_year_title SET plays=plays-1 WHERE ` + titleMatch("old") + `;
DELETE FROM state_completed_year_title WHERE ` + titleMatch("old") + ` AND plays=0;
`
	insertEvent := "INSERT INTO state_completed_year_event " + project(" AND id=new.id") + ";"
	deleteEvent := "DELETE FROM state_completed_year_event WHERE event_id=old.id;"
	reparent := func(row, show string) string {
		key := "rating_key"
		return "UPDATE state_completed_year_event SET title_key=COALESCE(" + completedYearTitle(key, show) + ",0) WHERE " +
			key + "=" + row + ".key AND title_key<>COALESCE(" + completedYearTitle(key, show) + ",0);"
	}
	if pg {
		// History can arrive before or during allocation. Serialize the
		// projection and ancestry change for that leaf so the later writer
		// can read the earlier committed row.
		allocated := fmt.Sprintf(`(new.rating_key>%d AND new.rating_key<%d
 OR new.rating_key>%d AND new.rating_key<%d)`,
			core.AllocatedEpisodeBase, core.AllocatedEpisodeBase+core.AllocatedKeyMaxSeq,
			3_000_000_000_000_000+core.AllocatedTitleBase, 3_000_000_000_000_000+core.AllocatedTitleBase+core.AllocatedKeyMaxSeq)
		lockKey := func(key string) string {
			return "PERFORM pg_advisory_xact_lock(hashtextextended('state_completed_year:' || CAST(" + key + " AS TEXT),0));"
		}
		sql.WriteString(`
CREATE FUNCTION state_completed_year_rollup() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP IN ('DELETE','UPDATE') AND old.title_key<>0 THEN ` + remove + ` END IF;
 IF TG_OP IN ('INSERT','UPDATE') AND new.title_key<>0 THEN ` + add + ` END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER state_completed_year_rollup AFTER INSERT OR UPDATE OR DELETE ON state_completed_year_event
 FOR EACH ROW EXECUTE FUNCTION state_completed_year_rollup();
CREATE FUNCTION state_completed_year_history() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP IN ('INSERT','UPDATE') AND new.completed=1 AND ` + allocated + ` THEN ` + lockKey("new.rating_key") + ` END IF;
 IF TG_OP IN ('DELETE','UPDATE') AND old.completed=1 THEN ` + deleteEvent + ` END IF;
 IF TG_OP IN ('INSERT','UPDATE') AND new.completed=1 THEN ` + insertEvent + ` END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER state_completed_year_history AFTER INSERT OR DELETE OR UPDATE OF id,user_id,rating_key,viewed_at,completed ON state_history
 FOR EACH ROW EXECUTE FUNCTION state_completed_year_history();
CREATE FUNCTION state_completed_year_ancestry() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='DELETE' THEN ` + lockKey("old.key") + reparent("old", "NULL") + `
 ELSE ` + lockKey("new.key") + reparent("new", "new.show_key") + ` END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER state_completed_year_ancestry AFTER INSERT OR DELETE OR UPDATE OF show_key ON catalog_allocated_child
 FOR EACH ROW EXECUTE FUNCTION state_completed_year_ancestry();
`)
		return sql.String()
	}
	trigger := func(name, event, table, guard, body string) {
		fmt.Fprintf(&sql, "CREATE TRIGGER state_completed_year_%s AFTER %s ON %s WHEN %s BEGIN %s END;\n", name, event, table, guard, body)
	}
	trigger("add", "INSERT", "state_completed_year_event", "new.title_key<>0", add)
	trigger("remove", "DELETE", "state_completed_year_event", "old.title_key<>0", remove)
	trigger("move", "UPDATE OF title_key", "state_completed_year_event", "old.title_key<>new.title_key",
		remove+add)
	trigger("insert", "INSERT", "state_history", "new.completed=1", insertEvent)
	trigger("delete", "DELETE", "state_history", "old.completed=1", deleteEvent)
	trigger("update", "UPDATE OF id,user_id,rating_key,viewed_at,completed", "state_history",
		"old.completed=1 OR new.completed=1", deleteEvent+insertEvent)
	trigger("allocate", "INSERT", "catalog_allocated_child", "1=1", reparent("new", "new.show_key"))
	trigger("reparent", "UPDATE OF show_key", "catalog_allocated_child", "old.show_key<>new.show_key", reparent("new", "new.show_key"))
	trigger("unallocate", "DELETE", "catalog_allocated_child", "1=1", reparent("old", "NULL"))
	return sql.String()
}

// Adjust the UTC tally for a local calendar year using only the titles in
// the two boundary ranges. A repeat play elsewhere in either window means
// that a title in a boundary range might contribute no change.
const completedLocalYearQuery = `
WITH boundary(title_key) AS (
 SELECT title_key FROM state_completed_year_event WHERE user_id=? AND viewed_at>=? AND viewed_at<? AND title_key<>0
 UNION
 SELECT title_key FROM state_completed_year_event WHERE user_id=? AND viewed_at>=? AND viewed_at<? AND title_key<>0
), changes AS (
 SELECT b.title_key,
  CASE WHEN EXISTS(SELECT 1 FROM state_completed_year_event e
   WHERE e.user_id=? AND e.title_key=b.title_key AND e.viewed_at>=? AND e.viewed_at<? LIMIT 1 OFFSET 0) THEN 1 ELSE 0 END
  - CASE WHEN EXISTS(SELECT 1 FROM state_completed_year_event e
   WHERE e.user_id=? AND e.title_key=b.title_key AND e.viewed_at>=? AND e.viewed_at<? LIMIT 1 OFFSET 0) THEN 1 ELSE 0 END AS delta
 FROM boundary b
)
SELECT
 COALESCE((SELECT movies FROM state_completed_year_count WHERE user_id=? AND year=?),0)
 + COALESCE(SUM(CASE WHEN title_key/1000000000000000=1 THEN delta ELSE 0 END),0),
 COALESCE((SELECT shows FROM state_completed_year_count WHERE user_id=? AND year=?),0)
 + COALESCE(SUM(CASE WHEN title_key/1000000000000000=2 THEN delta ELSE 0 END),0)
FROM changes`
