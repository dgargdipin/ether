package networkindex

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

const memberData = "t.content_rating_rank,CASE WHEN t.browsable=1 AND t.release_known=1 THEN 1 ELSE 0 END,t.released_ts,t.popularity,t.rating,t.key"
const studioJoin = " FROM catalog_titles t JOIN catalog_studios s ON s.key=t.key"
const networkTitle = "t.type='show' AND t.adult=0"
const memberIgnore = " ON CONFLICT(key,scope,studio) DO NOTHING;"

// The complete catalogue is the union of nonmanual and manual-all. Keeping
// one copy of a title in that partition also removes its duplicate facet rows.
func memberRows(key, studio string) string {
	return memberRowsFrom(studioJoin, key, studio)
}

func memberRowsFrom(from, key, studio string) string {
	if key != "" {
		key = "t.key=" + key
	}
	return memberRowsMatching(from, key, studio)
}

// memberRowsMatching is memberRowsFrom for the titles that match a condition
// on t, "" for every title. Each of its three parts repeats the condition.
func memberRowsMatching(from, match, studio string) string {
	if studio == "" {
		studio = "s.studio"
	} else {
		from = " FROM catalog_titles t"
	}
	where := " WHERE " + networkTitle + " AND " + studio + "<>''"
	if match != "" {
		where += " AND " + match
	}
	fields := ",LOWER(" + studio + ")," + memberData
	return "SELECT CASE WHEN t.manual_type='' THEN 'nonmanual' ELSE 'manual-all' END" + fields + from + where +
		" UNION SELECT 'manual:'||CAST(t.manual_library AS TEXT)" + fields + from + where + " AND t.manual_library>0" +
		" UNION SELECT l.scope" + fields + from + " JOIN network_index_links l ON l.key=t.key" + where
}

func addLink() string {
	return projection + "SELECT DISTINCT NEW.scope,LOWER(s.studio)," + memberData +
		studioJoin + " WHERE t.key=NEW.key AND " + networkTitle + " AND s.studio<>''" + memberIgnore
}

func removeStudio() string {
	return "DELETE FROM network_index_members WHERE key=OLD.key AND studio=LOWER(OLD.studio)" +
		" AND NOT EXISTS (SELECT 1 FROM catalog_studios s WHERE s.key=OLD.key AND LOWER(s.studio)=LOWER(OLD.studio));"
}

const removeLink = "DELETE FROM network_index_members WHERE key=OLD.key AND scope=OLD.scope;"

func sqliteMemberTriggers() string {
	var out strings.Builder
	countChange := func(row, delta string) string {
		return "INSERT INTO network_index_counts(scope,studio,eligible,rating_rank,titles) VALUES (" +
			row + ".scope," + row + ".studio," + row + ".eligible," + row + ".rating_rank," + delta + ")" +
			" ON CONFLICT(scope,studio,eligible,rating_rank) DO UPDATE SET titles=network_index_counts.titles+excluded.titles;"
	}
	out.WriteString("CREATE TRIGGER IF NOT EXISTS network_count_insert AFTER INSERT ON network_index_members WHEN NOT " + membershipBatchActive + " BEGIN " + countChange("NEW", "1") + sqliteMarkPresence + "; END;")
	out.WriteString("CREATE TRIGGER IF NOT EXISTS network_count_delete AFTER DELETE ON network_index_members WHEN NOT " + membershipBatchActive + " BEGIN " + countChange("OLD", "-1") +
		"DELETE FROM network_index_counts WHERE scope=OLD.scope AND studio=OLD.studio AND eligible=OLD.eligible AND rating_rank=OLD.rating_rank AND titles=0; " + sqliteMarkPresence + "; END;")
	for _, change := range []struct {
		table, watched, changed, add, remove string
	}{
		{"catalog_studios", "key,studio", "OLD.key IS NOT NEW.key OR OLD.studio IS NOT NEW.studio",
			projection + memberRows("NEW.key", "NEW.studio") + memberIgnore, removeStudio()},
		{"network_index_links", "key,scope", "OLD.key IS NOT NEW.key OR OLD.scope IS NOT NEW.scope", addLink(), removeLink},
	} {
		prefix := "a_network_" + change.table
		batch := titleBatchSQLite
		if change.table == "network_index_links" {
			batch = membershipBatchActive
		}
		out.WriteString("CREATE TRIGGER IF NOT EXISTS " + prefix + "_insert AFTER INSERT ON " + change.table + " WHEN NOT " + batch + " BEGIN " + change.add + " END;")
		out.WriteString("CREATE TRIGGER IF NOT EXISTS " + prefix + "_delete AFTER DELETE ON " + change.table + " WHEN NOT " + batch + " BEGIN " + change.remove + " END;")
		out.WriteString("CREATE TRIGGER IF NOT EXISTS " + prefix + "_update AFTER UPDATE OF " + change.watched + " ON " + change.table +
			" WHEN NOT " + batch + " AND (" + change.changed + ")" + " BEGIN " + change.remove + change.add + " END;")
	}
	const titleChanged = "OLD.key IS NOT NEW.key OR OLD.type IS NOT NEW.type OR OLD.adult IS NOT NEW.adult OR " +
		"OLD.browsable IS NOT NEW.browsable OR OLD.content_rating_rank IS NOT NEW.content_rating_rank OR " +
		"OLD.manual_type IS NOT NEW.manual_type OR OLD.manual_library IS NOT NEW.manual_library OR " +
		"OLD.release_known IS NOT NEW.release_known"
	add := projection + memberRows("NEW.key", "") + ";"
	const remove = "DELETE FROM network_index_members WHERE key=OLD.key;"
	out.WriteString("CREATE TRIGGER IF NOT EXISTS a_network_catalog_titles_insert AFTER INSERT ON catalog_titles WHEN NOT " + titleBatchSQLite + " AND NEW.type='show' AND" +
		" EXISTS (SELECT 1 FROM catalog_studios WHERE key=NEW.key LIMIT 1) BEGIN " + add + " END;")
	out.WriteString("CREATE TRIGGER IF NOT EXISTS a_network_catalog_titles_delete AFTER DELETE ON catalog_titles WHEN NOT " + titleBatchSQLite + " AND OLD.type='show' BEGIN " + remove + " END;")
	out.WriteString("CREATE TRIGGER IF NOT EXISTS a_network_catalog_titles_update AFTER UPDATE OF " + titleColumns + " ON catalog_titles WHEN " +
		"NOT " + titleBatchSQLite + " AND (OLD.type='show' OR NEW.type='show') AND (" + titleChanged + ") BEGIN " + remove + add + " END;")
	out.WriteString("CREATE TRIGGER IF NOT EXISTS network_member_dates_rank AFTER UPDATE OF released_ts,popularity,rating ON catalog_titles WHEN NOT " + titleBatchSQLite + " AND NEW.type='show' AND NOT (" +
		titleChanged + ") AND (OLD.released_ts IS NOT NEW.released_ts OR OLD.popularity IS NOT NEW.popularity OR OLD.rating IS NOT NEW.rating)" +
		" BEGIN UPDATE network_index_members SET released_ts=NEW.released_ts,popularity=NEW.popularity,score=NEW.rating WHERE key=NEW.key; END;")
	return out.String()
}

// On SQLite a series' network memberships are rebuilt at commit
// (store.SQLiteKeyWork) for the series the catalog_titles triggers queue.
// As trigger bodies the rebuild put the membership's own triggers (the
// network counts, the rule facts, the presence marks) into every title
// upsert: 129 KiB of it. The bulk membership batch still sets the
// triggers aside and keeps the memberships itself.
const titleMemberQueue = "network_index_title_pending"

var titleMemberWork = store.SQLiteKeyWork{
	Name:    "network memberships",
	Queue:   titleMemberQueue,
	Columns: []string{"key"},
	Tables:  []string{"catalog_titles"},
	Apply: func(ctx context.Context, conn store.SQLiteWorkConn, high int64) error {
		for _, statement := range sqliteTitleMemberApply {
			if _, err := conn.Exec(ctx, statement, high); err != nil {
				return err
			}
		}
		return nil
	},
}

var sqliteTitleMemberApply = func() []string {
	queued := store.SQLiteKeyQueued(titleMemberQueue)
	// NOT INDEXED keeps the rowid lookup of each queued key: the planner
	// otherwise reads every manually typed title through its index.
	from := " FROM " + queued + " q CROSS JOIN catalog_titles t NOT INDEXED ON t.key=q.key AND q.id<=?1 JOIN catalog_studios s ON s.key=t.key"
	return []string{
		"DELETE FROM network_index_members WHERE key IN (SELECT q.key FROM " + queued + " q WHERE q.id<=?1)",
		projection + memberRowsFrom(from, "", "") + strings.TrimSuffix(memberIgnore, ";"),
	}
}()

func sqliteTitleMemberQueueTriggers() string {
	const titleChanged = "OLD.key IS NOT NEW.key OR OLD.type IS NOT NEW.type OR OLD.adult IS NOT NEW.adult OR " +
		"OLD.browsable IS NOT NEW.browsable OR OLD.content_rating_rank IS NOT NEW.content_rating_rank OR " +
		"OLD.manual_type IS NOT NEW.manual_type OR OLD.manual_library IS NOT NEW.manual_library OR " +
		"OLD.release_known IS NOT NEW.release_known"
	return titleMemberWork.Schema() + `
DROP TRIGGER IF EXISTS a_network_catalog_titles_insert;
DROP TRIGGER IF EXISTS a_network_catalog_titles_delete;
DROP TRIGGER IF EXISTS a_network_catalog_titles_update;
CREATE TRIGGER a_network_catalog_titles_insert AFTER INSERT ON catalog_titles WHEN NOT ` + titleBatchSQLite + ` AND NEW.type='show' AND
 EXISTS (SELECT 1 FROM catalog_studios WHERE key=NEW.key LIMIT 1) BEGIN ` + titleMemberWork.Enqueue("NEW.key") + ` END;
CREATE TRIGGER a_network_catalog_titles_delete AFTER DELETE ON catalog_titles WHEN NOT ` + titleBatchSQLite + ` AND OLD.type='show' BEGIN ` +
		titleMemberWork.Enqueue("OLD.key") + ` END;
CREATE TRIGGER a_network_catalog_titles_update AFTER UPDATE OF ` + titleColumns + ` ON catalog_titles WHEN
 NOT ` + titleBatchSQLite + ` AND (OLD.type='show' OR NEW.type='show') AND (` + titleChanged + `) BEGIN
 ` + titleMemberWork.Enqueue("NEW.key") + `
 ` + titleMemberWork.EnqueueWhen("OLD.key<>NEW.key", "OLD.key") + `
END;
`
}
