package state

import (
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// continueSource is a table the Continue Watching projection reads.
type continueSource struct {
	table, name, id, order, stamp, eligibilityColumn, eligible string
}

var continueSources = []continueSource{
	{"state_history", "history", "id", "id", "viewed_at", "completed", "completed=1"},
	{"state_watch", "watch", "rating_key", "user_id,rating_key", "last_viewed_at", "view_count", "view_count>0"},
}

// continueProjection is the candidate rows of the source rows alias of from:
// user_id, source_id, rating_key, series and stamp.
func continueProjection(src continueSource, pg bool, alias, from string) string {
	key := alias + ".rating_key"
	allocated := "(SELECT NULLIF(a.show_key,0) FROM catalog_allocated_child a WHERE a.key=" + key + ")"
	snapshot := ""
	if src.name == "history" {
		extract := "CAST(json_extract(" + alias + ".snapshot,'$.showKey') AS BIGINT)"
		if pg {
			extract = "CAST(CAST(NULLIF(" + alias + ".snapshot,'') AS JSON)->>'showKey' AS BIGINT)"
		} else {
			extract = "CASE WHEN json_valid(" + alias + ".snapshot) THEN " + extract + " END"
		}
		snapshot = ",NULLIF(" + extract + ",0)"
	}
	return "SELECT " + alias + ".user_id AS user_id," + alias + "." + src.id + " AS source_id," + key + " AS rating_key" +
		",COALESCE(" + store.CatalogShowKeySQL(key, allocated) + snapshot + "," + key + ") AS series," + alias + "." + src.stamp + " AS stamp" +
		from + " WHERE " + alias + "." + src.eligible + " AND " + store.RatingKeyKindSQL(key) + "=" + fmt.Sprint(core.KindEpisode)
}

// continueLeaders is the leader of each series among candidates.
func continueLeaders(candidates string) string {
	return "SELECT user_id,source_id,rating_key,series,stamp FROM (" +
		"SELECT c.*,ROW_NUMBER() OVER(PARTITION BY user_id,series ORDER BY stamp DESC,source_id DESC) AS position" +
		" FROM " + candidates + " c) ranked WHERE position=1"
}

func init() {
	const component = "state_continue_projection"
	store.RegisterAfter(component, "state", "catalog_identity_ancestry")
	var sqlite, postgres, sqliteRepair, postgresRepair strings.Builder
	for _, src := range continueSources {
		candidates := "state_continue_" + src.name + "_candidates"
		leaders := "state_continue_" + src.name + "_leaders"
		// The source tables merge first. Their triggers update the destination
		// projection, and the lifecycle registrations clear any source leftovers.
		store.RegisterViewerTable(component, candidates, "user_id", store.ViewerMergeDrop)
		store.RegisterViewerTable(component, leaders, "user_id", store.ViewerMergeDrop)
		build := func(pg bool, repair *strings.Builder) string {
			var schema, triggers strings.Builder
			columns := "(user_id,source_id,rating_key,series,stamp)"
			fmt.Fprintf(&schema, `CREATE TABLE %s (
 user_id BIGINT NOT NULL, source_id BIGINT NOT NULL, rating_key BIGINT NOT NULL,
 series BIGINT NOT NULL, stamp BIGINT NOT NULL, PRIMARY KEY(user_id,source_id));
CREATE INDEX %s_series ON %s(user_id,series,stamp DESC,source_id DESC);
CREATE TABLE %s (
 user_id BIGINT NOT NULL, source_id BIGINT NOT NULL, rating_key BIGINT NOT NULL,
 series BIGINT NOT NULL, stamp BIGINT NOT NULL, PRIMARY KEY(user_id,series));
CREATE INDEX %s_recency ON %s(user_id,stamp DESC,source_id DESC);
`, candidates, candidates, candidates, leaders, leaders, leaders)
			projection := func(alias, from string) string { return continueProjection(src, pg, alias, from) }
			lock := func(row string) string {
				if !pg {
					return ""
				}
				return "PERFORM pg_advisory_xact_lock(hashtextextended('state_continue:' || CAST(" + row + ".user_id AS TEXT),0));\n"
			}
			match := func(row string) string {
				return "user_id=" + row + ".user_id AND source_id=" + row + "." + src.id
			}
			remove := func(row, condition string) string {
				group := "user_id=" + row + ".user_id AND series=(SELECT series FROM " + candidates + " WHERE " + match(row) + ")"
				// Keep the old candidate's series available until the leader has been replaced.
				return "DELETE FROM " + leaders + " WHERE " + group + " AND source_id=" + row + "." + src.id + condition + ";\n" +
					"INSERT INTO " + leaders + columns + " SELECT user_id,source_id,rating_key,series,stamp FROM " + candidates +
					" WHERE " + group + " AND source_id<>" + row + "." + src.id + condition +
					" ORDER BY stamp DESC,source_id DESC LIMIT 1 ON CONFLICT(user_id,series) DO NOTHING;\n" +
					"DELETE FROM " + candidates + " WHERE " + match(row) + condition + ";\n"
			}
			write := "INSERT INTO " + candidates + columns + " " + projection("new", "") +
				" ON CONFLICT(user_id,source_id) DO UPDATE SET rating_key=excluded.rating_key,series=excluded.series,stamp=excluded.stamp;\n" +
				"INSERT INTO " + leaders + columns + " SELECT user_id,source_id,rating_key,series,stamp FROM " + candidates + " WHERE " + match("new") +
				" ON CONFLICT(user_id,series) DO UPDATE SET source_id=excluded.source_id,rating_key=excluded.rating_key,stamp=excluded.stamp" +
				" WHERE excluded.stamp>" + leaders + ".stamp OR (excluded.stamp=" + leaders + ".stamp AND excluded.source_id>=" + leaders + ".source_id);\n"
			// SQLite's PMS export trigger performs a nested watch UPDATE to
			// set pms_export_seq. Projection-neutral updates must stay out.
			updateColumns := "user_id,rating_key," + src.stamp + "," + src.eligibilityColumn
			if src.name == "history" {
				updateColumns += ",id,snapshot"
			}
			moved := " AND (old.user_id<>new.user_id OR old." + src.id + "<>new." + src.id + ")"
			if pg {
				fmt.Fprintf(repair, "DROP TRIGGER IF EXISTS %s_refresh ON %s;\nDROP FUNCTION IF EXISTS %s_refresh();\n", leaders, src.table, leaders)
			}
			for _, operation := range []string{"INSERT", "UPDATE", "DELETE"} {
				name := leaders + "_" + strings.ToLower(operation)
				event := operation
				var body string
				switch operation {
				case "INSERT":
					// A replay can find a pre-existing candidate in a different series.
					body = lock("new") + remove("new", "") + write
				case "UPDATE":
					event += " OF " + updateColumns
					body = lock("old") + lock("new") + remove("old", "") + remove("new", moved) + write
				case "DELETE":
					body = lock("old") + remove("old", "")
				}
				if pg {
					fmt.Fprintf(repair, "DROP TRIGGER IF EXISTS %s ON %s;\nDROP FUNCTION IF EXISTS %s();\n", name, src.table, name)
					fmt.Fprintf(&triggers, `CREATE FUNCTION %[1]s() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
%[4]s RETURN NULL;
END; $$;
CREATE TRIGGER %[1]s AFTER %[2]s ON %[3]s FOR EACH ROW EXECUTE FUNCTION %[1]s();
`, name, event, src.table, body)
				} else {
					fmt.Fprintf(repair, "DROP TRIGGER %s;\n", name)
					fmt.Fprintf(&triggers, "CREATE TRIGGER %s AFTER %s ON %s BEGIN\n%sEND;\n", name, event, src.table, body)
				}
			}
			// The rows are projected after the server listens, in chunks
			// (continueProjectionChunk), once /3 has repaired the triggers.
			fmt.Fprintf(repair, "DELETE FROM %s;\nDELETE FROM %s;\n", leaders, candidates)
			repair.WriteString(triggers.String())
			return schema.String() + triggers.String()
		}
		sqlite.WriteString(build(false, &sqliteRepair))
		postgres.WriteString(build(true, &postgresRepair))
	}
	store.Register(component, 1, sqlite.String())
	store.RegisterDialect(component, 1, store.Postgres, postgres.String())
	store.Register(component, 2, continueAncestryProjection(false))
	store.RegisterDialect(component, 2, store.Postgres, continueAncestryProjection(true))
	store.Register(component, 3, sqliteRepair.String()+store.BackfillPending(continueProjectionBackfill))
	store.RegisterDialect(component, 3, store.Postgres, postgresRepair.String()+store.BackfillPending(continueProjectionBackfill))
	store.RegisterBackfill(continueProjectionBackfill, component, 3, continueProjectionChunk(false), continueProjectionChunk(true))
}

// Allocated identity can acquire a parent after a history import, and
// provider rematches can move an existing child to another show.
func continueAncestryProjection(pg bool) string {
	var schema, update strings.Builder
	for _, name := range []string{"history", "watch"} {
		candidates := "state_continue_" + name + "_candidates"
		leaders := "state_continue_" + name + "_leaders"
		fmt.Fprintf(&schema, "CREATE INDEX %s_leaf ON %s(rating_key,user_id,series);\n", candidates, candidates)
		if pg {
			fmt.Fprintf(&update, `PERFORM pg_advisory_xact_lock(hashtextextended('state_continue:' || CAST(viewers.user_id AS TEXT),0))
 FROM (SELECT DISTINCT user_id FROM %s WHERE rating_key=new.key ORDER BY user_id) viewers;
`, candidates)
		}
		fmt.Fprintf(&update, `
DELETE FROM %[2]s WHERE rating_key=new.key AND series<>new.show_key AND user_id IN
 (SELECT user_id FROM %[1]s WHERE rating_key=new.key);
INSERT INTO %[2]s(user_id,source_id,rating_key,series,stamp)
 SELECT c.user_id,c.source_id,c.rating_key,c.series,c.stamp
 FROM (SELECT DISTINCT user_id,series FROM %[1]s WHERE rating_key=new.key AND series<>new.show_key) g
 JOIN %[1]s c ON c.user_id=g.user_id AND c.source_id=(
  SELECT x.source_id FROM %[1]s x WHERE x.user_id=g.user_id AND x.series=g.series AND x.rating_key<>new.key
  ORDER BY x.stamp DESC,x.source_id DESC LIMIT 1
 ) WHERE true ON CONFLICT(user_id,series) DO NOTHING;
UPDATE %[1]s SET series=new.show_key WHERE rating_key=new.key AND series<>new.show_key;
INSERT INTO %[2]s(user_id,source_id,rating_key,series,stamp)
 SELECT c.user_id,c.source_id,c.rating_key,c.series,c.stamp
 FROM (SELECT DISTINCT user_id FROM %[1]s WHERE rating_key=new.key) g
 JOIN %[1]s c ON c.user_id=g.user_id AND c.source_id=(
  SELECT x.source_id FROM %[1]s x WHERE x.user_id=g.user_id AND x.series=new.show_key
  ORDER BY x.stamp DESC,x.source_id DESC LIMIT 1
 ) WHERE true ON CONFLICT(user_id,series) DO UPDATE SET
 source_id=excluded.source_id,rating_key=excluded.rating_key,stamp=excluded.stamp;
`, candidates, leaders)
		schema.WriteString("CREATE INDEX " + leaders + "_leaf ON " + leaders + "(rating_key,user_id);\n")
	}
	if pg {
		fmt.Fprintf(&schema, `CREATE FUNCTION state_continue_reparent() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF new.kind=4 AND new.show_key<>0 THEN %s END IF;
 RETURN NULL;
END; $$;
CREATE TRIGGER state_continue_reparent AFTER INSERT OR UPDATE OF show_key ON catalog_allocated_child
 FOR EACH ROW EXECUTE FUNCTION state_continue_reparent();
`, update.String())
	} else {
		for _, event := range []string{"INSERT", "UPDATE OF show_key"} {
			fmt.Fprintf(&schema, `CREATE TRIGGER state_continue_reparent_%s AFTER %s ON catalog_allocated_child
 WHEN new.kind=4 AND new.show_key<>0 BEGIN %s END;
`, strings.ToLower(strings.Fields(event)[0]), event, update.String())
		}
	}
	return schema.String()
}
