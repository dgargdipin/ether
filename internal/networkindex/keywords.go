package networkindex

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/store"
)

// Only saved keywords get projected links and count buckets.
func keywordSchema(d store.Dialect) string {
	layout := ";"
	if d == store.SQLite {
		layout = " WITHOUT ROWID;"
	}
	return `
CREATE TABLE network_index_keywords (keyword TEXT PRIMARY KEY);
CREATE TABLE network_index_keyword_members (
 keyword TEXT NOT NULL, scope TEXT NOT NULL, studio TEXT NOT NULL, eligible BIGINT NOT NULL,
 rating_rank BIGINT NOT NULL, score DOUBLE PRECISION NOT NULL, released_ts BIGINT NOT NULL, key BIGINT NOT NULL,
 PRIMARY KEY(keyword,scope,studio,eligible,rating_rank,released_ts,key)
)` + layout + `
CREATE INDEX network_index_keyword_member_key ON network_index_keyword_members(key,scope,studio,keyword);
CREATE INDEX network_index_keyword_score ON network_index_keyword_members(keyword,scope,studio,eligible,rating_rank,score,released_ts,key);
CREATE TABLE network_index_keyword_counts (
 keyword TEXT NOT NULL, scope TEXT NOT NULL, studio TEXT NOT NULL, eligible BIGINT NOT NULL,
 rating_rank BIGINT NOT NULL, titles BIGINT NOT NULL,
 PRIMARY KEY(keyword,scope,studio,eligible,rating_rank)
);` + keywordGenreSchema + layout
}

const keywordDims = "keyword,scope,studio,eligible,rating_rank"
const insertKeywordMembers = "INSERT INTO network_index_keyword_members(" + keywordDims + ",score,released_ts,key) "
const memberKeywordFields = "m.scope,m.studio,m.eligible,m.rating_rank,m.score,m.released_ts,m.key"
const ignoreKeywordMember = " ON CONFLICT DO NOTHING;"
const clearTitleKeywords = "DELETE FROM network_index_keyword_members WHERE key=OLD.key AND scope=OLD.scope AND studio=OLD.studio;"
const countKeywordUpsert = " ON CONFLICT(" + keywordDims + ") DO UPDATE SET titles=network_index_keyword_counts.titles+excluded.titles;"
const countKeywordDelete = "DELETE FROM network_index_keyword_counts WHERE titles=0"
const clearKeyword = "DELETE FROM network_index_keyword_members WHERE keyword=OLD.keyword;"
const hasSavedKeywords = "EXISTS (SELECT 1 FROM network_index_keywords)"

func watchedKeyword(d store.Dialect, expression string) string {
	return "EXISTS (SELECT 1 FROM network_index_keywords WHERE keyword=" + keywordFold(d, expression) + ")"
}

func backfillKeyword(d store.Dialect) string {
	keys := "SELECT k.key FROM catalog_keywords k WHERE LOWER(k.keyword)=NEW.keyword"
	if d == store.SQLite {
		// Strip NEW.keyword's TEXT affinity so SQLite can seek the LOWER index.
		keys = "SELECT k.key FROM catalog_keywords k WHERE LOWER(k.keyword)=+NEW.keyword"
		raw := "k.keyword GLOB '" + store.SQLiteNonASCIIGlob + "'"
		// This trigger also runs during migrations, before the catalogue's
		// optional Unicode shadow column is installed. Fold the raw spelling
		// with the same built-in SQL used for subsequent keyword writes.
		keys += " UNION ALL SELECT k.key FROM catalog_keywords k WHERE " + raw + " AND LOWER(k.keyword)<>NEW.keyword AND " +
			keywordFold(d, "k.keyword") + "=NEW.keyword"
	}
	return insertKeywordMembers + "SELECT NEW.keyword," + memberKeywordFields +
		" FROM (" + keys + ") k CROSS JOIN network_index_members m WHERE m.key=k.key" + ignoreKeywordMember
}

const updateKeywordFacts = "UPDATE network_index_keyword_members SET score=NEW.score,released_ts=NEW.released_ts" +
	" WHERE key=OLD.key AND scope=OLD.scope AND studio=OLD.studio;"

func addTitleKeyword(d store.Dialect) string {
	return insertKeywordMembers + "SELECT w.keyword," + memberKeywordFields +
		" FROM network_index_keywords w CROSS JOIN network_index_members m" +
		" WHERE w.keyword=" + keywordFold(d, "NEW.keyword") + " AND m.key=NEW.key" + ignoreKeywordMember
}

func removeTitleKeyword(d store.Dialect) string {
	old := keywordFold(d, "OLD.keyword")
	return "DELETE FROM network_index_keyword_members WHERE key=OLD.key AND keyword=" + old +
		" AND NOT EXISTS (SELECT 1 FROM catalog_keywords k WHERE k.key=OLD.key AND " + keywordFold(d, "k.keyword") + "=" + old + ");"
}

func addMemberKeywords(d store.Dialect, members string) string {
	return insertKeywordMembers + "SELECT w.keyword," + memberKeywordFields + " FROM " + members +
		" JOIN catalog_keywords k ON k.key=m.key JOIN network_index_keywords w ON w.keyword=" +
		keywordFold(d, "k.keyword") + ignoreKeywordMember
}

func sqliteWatchKeywordInsertTrigger() string {
	return "CREATE TRIGGER IF NOT EXISTS network_keyword_watch_insert AFTER INSERT ON network_index_keywords BEGIN " + backfillKeyword(store.SQLite) + " END;"
}

func sqliteKeywordTriggers() string {
	const newByKey = "NEW.keyword,NEW.scope,NEW.studio,NEW.eligible,NEW.rating_rank"
	const oldByKey = "OLD.keyword,OLD.scope,OLD.studio,OLD.eligible,OLD.rating_rank"
	const countInsert = "INSERT INTO network_index_keyword_counts(" + keywordDims + ",titles) VALUES"
	const countTable = " ON network_index_keyword_members WHEN NOT " + membershipBatchActive
	add, remove := addTitleKeyword(store.SQLite), removeTitleKeyword(store.SQLite)
	return sqliteWatchKeywordInsertTrigger() +
		"CREATE TRIGGER IF NOT EXISTS network_keyword_watch_delete AFTER DELETE ON network_index_keywords BEGIN " + clearKeyword + " END;" +
		"CREATE TRIGGER IF NOT EXISTS network_keyword_title_insert AFTER INSERT ON catalog_keywords WHEN NOT " + titleBatchSQLite + " AND " + hasSavedKeywords + " AND " + watchedKeyword(store.SQLite, "NEW.keyword") + " BEGIN " + add + " END;" +
		"CREATE TRIGGER IF NOT EXISTS network_keyword_title_delete AFTER DELETE ON catalog_keywords WHEN NOT " + titleBatchSQLite + " AND " + hasSavedKeywords + " AND " + watchedKeyword(store.SQLite, "OLD.keyword") + " BEGIN " + remove + " END;" +
		"CREATE TRIGGER IF NOT EXISTS network_keyword_title_update AFTER UPDATE OF key,keyword ON catalog_keywords " +
		"WHEN NOT " + titleBatchSQLite + " AND (OLD.key IS NOT NEW.key OR OLD.keyword IS NOT NEW.keyword) AND " + hasSavedKeywords + " BEGIN " + remove + add + " END;" +
		"CREATE TRIGGER IF NOT EXISTS network_keyword_member_insert AFTER INSERT ON network_index_members WHEN NOT " + membershipBatchActive + " AND " + hasSavedKeywords + " BEGIN " +
		addMemberKeywords(store.SQLite, "(SELECT NEW.key AS key,NEW.scope AS scope,NEW.studio AS studio,NEW.eligible AS eligible,NEW.rating_rank AS rating_rank,NEW.score AS score,NEW.released_ts AS released_ts) m") + " END;" +
		"CREATE TRIGGER IF NOT EXISTS network_keyword_member_delete AFTER DELETE ON network_index_members WHEN NOT " + membershipBatchActive + " AND " + hasSavedKeywords + " BEGIN " + clearTitleKeywords + " END;" +
		"CREATE TRIGGER IF NOT EXISTS network_keyword_member_facts AFTER UPDATE OF score,released_ts ON network_index_members" +
		" WHEN NOT " + membershipBatchActive + " AND (OLD.score IS NOT NEW.score OR OLD.released_ts IS NOT NEW.released_ts) AND " + hasSavedKeywords + " BEGIN " + updateKeywordFacts + " END;" +
		"CREATE TRIGGER IF NOT EXISTS network_keyword_count_insert AFTER INSERT" + countTable + " BEGIN " +
		countInsert + "(" + newByKey + ",1)" + countKeywordUpsert + sqliteKeywordMemberGenres("NEW", "1") + " END;" +
		"CREATE TRIGGER IF NOT EXISTS network_keyword_count_delete AFTER DELETE" + countTable + " BEGIN " +
		countInsert + "(" + oldByKey + ",-1)" + countKeywordUpsert + countKeywordDelete +
		" AND keyword=OLD.keyword AND scope=OLD.scope AND studio=OLD.studio AND eligible=OLD.eligible AND rating_rank=OLD.rating_rank;" +
		sqliteKeywordMemberGenres("OLD", "-1") + "DELETE FROM " + keywordGenreTable +
		" WHERE titles=0 AND keyword=OLD.keyword AND scope=OLD.scope AND studio=OLD.studio AND eligible=OLD.eligible AND rating_rank=OLD.rating_rank; END;" +
		sqliteKeywordGenreTriggers()
}

func postgresKeywordTriggers() string {
	row := func(name, event, table, body string) string {
		return postgresTriggerFunction(name, body) + "CREATE OR REPLACE TRIGGER " + name + " AFTER " + event + " ON " + table +
			" FOR EACH ROW EXECUTE FUNCTION " + name + "();"
	}
	statement := func(name, event, table, transition, body string) string {
		return postgresTriggerFunction(name, body) + "CREATE OR REPLACE TRIGGER " + name + " AFTER " + event + " ON " + table +
			" REFERENCING " + transition + " TABLE AS changed FOR EACH STATEMENT EXECUTE FUNCTION " + name + "();"
	}
	const lockChangedTitles = "PERFORM 1 FROM catalog_titles WHERE key IN (SELECT k.key FROM changed k JOIN network_index_keywords w ON w.keyword=LOWER(k.keyword))" +
		" AND type='show' ORDER BY key FOR NO KEY UPDATE;"
	const addChangedKeywords = insertKeywordMembers + "SELECT LOWER(k.keyword)," + memberKeywordFields +
		" FROM changed k JOIN network_index_keywords w ON w.keyword=LOWER(k.keyword) JOIN network_index_members m ON m.key=k.key WHERE true" + ignoreKeywordMember
	const removeChangedKeywords = "DELETE FROM network_index_keyword_members v" +
		" USING (SELECT DISTINCT k.key,w.keyword FROM changed k JOIN network_index_keywords w ON w.keyword=LOWER(k.keyword)) x" +
		" WHERE v.key=x.key AND v.keyword=x.keyword AND NOT EXISTS" +
		" (SELECT 1 FROM catalog_keywords k WHERE k.key=x.key AND LOWER(k.keyword)=x.keyword);"
	return row("network_keyword_watch_insert", "INSERT", "network_index_keywords", backfillKeyword(store.Postgres)) +
		row("network_keyword_watch_delete", "DELETE", "network_index_keywords", clearKeyword) +
		statement("network_keyword_title_insert", "INSERT", "catalog_keywords", "NEW", "IF "+hasSavedKeywords+" THEN "+lockChangedTitles+addChangedKeywords+" END IF;") +
		statement("network_keyword_title_delete", "DELETE", "catalog_keywords", "OLD", "IF "+hasSavedKeywords+" THEN "+lockChangedTitles+removeChangedKeywords+" END IF;") +
		row("network_keyword_title_update", "UPDATE OF key,keyword", "catalog_keywords",
			"IF (OLD.key=NEW.key AND OLD.keyword=NEW.keyword) OR NOT ("+watchedKeyword(store.Postgres, "OLD.keyword")+
				" OR "+watchedKeyword(store.Postgres, "NEW.keyword")+") THEN RETURN NULL; END IF;"+
				"PERFORM 1 FROM catalog_titles WHERE key IN (OLD.key,NEW.key) AND type='show' ORDER BY key FOR NO KEY UPDATE;"+
				removeTitleKeyword(store.Postgres)+addTitleKeyword(store.Postgres)) +
		statement("network_keyword_member_insert", "INSERT", "network_index_members", "NEW", "IF "+hasSavedKeywords+" THEN "+addMemberKeywords(store.Postgres, "changed m")+" END IF;") +
		statement("network_keyword_member_delete", "DELETE", "network_index_members", "OLD",
			"IF "+hasSavedKeywords+" THEN DELETE FROM network_index_keyword_members v USING changed x"+
				" WHERE v.key=x.key AND v.scope=x.scope AND v.studio=x.studio; END IF;") +
		row("network_keyword_member_facts", "UPDATE OF score,released_ts", "network_index_members",
			"IF (OLD.score IS DISTINCT FROM NEW.score OR OLD.released_ts IS DISTINCT FROM NEW.released_ts) AND "+hasSavedKeywords+" THEN "+updateKeywordFacts+" END IF;") +
		statement("network_keyword_count_insert", "INSERT", "network_index_keyword_members", "NEW", keywordCountUpsert("COUNT(*)")+postgresKeywordMemberGenres("COUNT(*)")) +
		statement("network_keyword_count_delete", "DELETE", "network_index_keyword_members", "OLD", keywordCountUpsert("-COUNT(*)")+
			"DELETE FROM network_index_keyword_counts v USING (SELECT DISTINCT "+keywordDims+" FROM changed) x"+
			" WHERE v.titles=0 AND v.keyword=x.keyword AND "+keywordMemberJoin+";"+postgresKeywordMemberGenres("-COUNT(*)")+
			"DELETE FROM "+keywordGenreTable+" v USING (SELECT DISTINCT "+keywordDims+" FROM changed) x"+
			" WHERE v.titles=0 AND v.keyword=x.keyword AND "+keywordMemberJoin+";") + postgresKeywordGenreStatements(false)
}

const keywordMemberJoin = "v.scope=x.scope AND v.studio=x.studio AND v.eligible=x.eligible AND v.rating_rank=x.rating_rank"

// keywordCountUpsert adds a statement's keyword member changes to their
// buckets, one row per bucket in key order.
func keywordCountUpsert(delta string) string {
	return "INSERT INTO network_index_keyword_counts(" + keywordDims + ",titles) SELECT " + keywordDims + "," + delta +
		" FROM changed GROUP BY " + keywordDims +
		" ORDER BY " + keywordDims + countKeywordUpsert
}

func postgresTriggerFunction(name, body string) string {
	return "CREATE FUNCTION " + name + "() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN " + body + " RETURN NULL; END $$;"
}

func init() {
	for _, table := range []string{"network_index_keywords", "network_index_keyword_members", "network_index_keyword_counts", keywordGenreTable, "network_index_keyword_case"} {
		store.RegisterLocalTable(table)
	}

}

// RegisterLibraryRuleFacets keeps sparse rule projections in sync with
// library and tab edits, including direct SQL writes and logical restores.
func RegisterLibraryRuleFacets() {
	const component = "network_index_rule_keywords"
	store.RegisterAfter(component, "network_index", "libraries")
	for _, d := range []store.Dialect{store.SQLite, store.Postgres} {
		view := "CREATE VIEW network_index_wanted_keywords AS SELECT 'anime' AS keyword UNION " + wantedKeywords(d) + ";" +
			"CREATE VIEW network_index_wanted_rule_fields AS " + wantedRuleFields(d) + ";"
		refresh := "DELETE FROM network_index_keywords WHERE NOT EXISTS (SELECT 1 FROM network_index_wanted_keywords w WHERE w.keyword=network_index_keywords.keyword);" +
			"INSERT INTO network_index_keywords SELECT keyword FROM network_index_wanted_keywords WHERE true ON CONFLICT DO NOTHING;" +
			"DELETE FROM network_index_rule_fields WHERE NOT EXISTS (SELECT 1 FROM network_index_wanted_rule_fields w WHERE w.field=network_index_rule_fields.field);" +
			"INSERT INTO network_index_rule_fields SELECT field FROM network_index_wanted_rule_fields WHERE true ON CONFLICT DO NOTHING;"
		if d == store.SQLite {
			store.Register(component, 1, view+refresh+
				"CREATE TRIGGER IF NOT EXISTS network_keyword_library_insert AFTER INSERT ON libraries BEGIN "+refresh+" END;"+
				"CREATE TRIGGER IF NOT EXISTS network_keyword_library_delete AFTER DELETE ON libraries BEGIN "+refresh+" END;"+
				"CREATE TRIGGER IF NOT EXISTS network_keyword_library_update AFTER UPDATE OF rules,tabs,deleted ON libraries "+
				"WHEN OLD.rules IS NOT NEW.rules OR OLD.tabs IS NOT NEW.tabs OR OLD.deleted IS NOT NEW.deleted BEGIN "+refresh+" END;")
		} else {
			const lock = "LOCK TABLE catalog_titles,catalog_keywords,catalog_genres,catalog_countries,catalog_studios,network_index_members,network_index_keyword_members IN SHARE ROW EXCLUSIVE MODE;"
			store.RegisterDialect(component, 1, store.Postgres, "LOCK TABLE libraries IN SHARE ROW EXCLUSIVE MODE;"+lock+view+refresh+
				postgresTriggerFunction("network_keyword_library", "IF TG_OP='UPDATE' AND OLD.rules=NEW.rules AND OLD.tabs=NEW.tabs AND OLD.deleted=NEW.deleted THEN RETURN NULL; END IF;"+lock+refresh)+
				"CREATE OR REPLACE TRIGGER network_keyword_library AFTER INSERT OR DELETE OR UPDATE OF rules,tabs,deleted ON libraries"+
				" FOR EACH ROW EXECUTE FUNCTION network_keyword_library();")
		}
	}
	tables := []string{"network_index_keywords", "network_index_keyword_members", "network_index_keyword_counts", keywordGenreTable}
	store.RegisterRestore("network_index_zzzz_keywords", func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			steps := []string{
				"DELETE FROM " + keywordGenreTable + "; DELETE FROM network_index_keyword_counts; DELETE FROM network_index_keyword_members; DELETE FROM network_index_keywords;",
				"INSERT INTO network_index_keywords SELECT keyword FROM network_index_wanted_keywords",
				addMemberKeywords(store.RestoreDialect(ctx), "network_index_members m"),
				"INSERT INTO network_index_keyword_counts SELECT " + keywordDims + ",COUNT(*) FROM network_index_keyword_members" +
					" WHERE keyword IN (SELECT keyword FROM network_index_keywords) GROUP BY " + keywordDims,
				backfillKeywordGenres,
			}
			if store.RestoreDialect(ctx) == store.Postgres {
				steps[0] += "DELETE FROM " + keywordGenrePendingTable + ";"
			}
			return restoreRuleProjections(ctx, tx, tables, steps)
		}, nil
	}, tables...)
	registerRuleFactsRestore()
}

func restoreRuleProjections(ctx context.Context, tx *sql.Tx, tables, steps []string) error {
	if store.RestoreDialect(ctx) == store.Postgres {
		return store.RebuildPostgresRestoreTables(ctx, tx, tables, steps...)
	}
	for _, step := range steps {
		if _, err := tx.ExecContext(ctx, step); err != nil {
			return err
		}
	}
	return nil
}

const pgLibraryRuleJSON = `jsonb_build_array(CAST(l.rules AS jsonb), CAST(COALESCE(NULLIF(l.tabs,''),'[]') AS jsonb))`
const sqliteLibraryRuleJSON = `json_array(json(CASE WHEN json_valid(l.rules) THEN l.rules ELSE '[]' END),json(CASE WHEN json_valid(l.tabs) THEN l.tabs ELSE '[]' END))`

func wantedKeywords(d store.Dialect) string {
	if d == store.Postgres {
		return `SELECT DISTINCT LOWER(BTRIM(v.value #>> '{}', E' \t\n\r\f\013')) AS keyword
 FROM libraries l
 CROSS JOIN LATERAL jsonb_path_query(
   ` + pgLibraryRuleJSON + `,
   'strict $.** ? (@.type() == "object" && exists (@.field) && @.field == "keyword").value'
 ) AS c(value)
 CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(c.value)='array' THEN c.value ELSE jsonb_build_array(c.value) END) v(value)
 WHERE l.deleted=0 AND jsonb_typeof(v.value)='string' AND BTRIM(v.value #>> '{}', E' \t\n\r\f\013')<>''`
	}
	trimmed := sqliteKeywordTrim("v.value")
	return `SELECT DISTINCT ` + keywordFold(store.SQLite, trimmed) + ` AS keyword
 FROM libraries l
 CROSS JOIN json_tree(` + sqliteLibraryRuleJSON + `) c
 CROSS JOIN json_each(CASE WHEN c.type='object' THEN
   CASE json_type(c.value,'$.value') WHEN 'array' THEN json_extract(c.value,'$.value') ELSE json_array(json_extract(c.value,'$.value')) END
   ELSE '[]' END) v
 WHERE l.deleted=0 AND CASE WHEN c.type='object' THEN json_extract(c.value,'$.field')='keyword' END
   AND v.type='text' AND ` + trimmed + `<>''`
}
