package networkindex

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

const ruleFactSchema = `
CREATE TABLE network_index_rule_fields (field TEXT PRIMARY KEY);
CREATE TABLE network_index_rule_facts (
 field TEXT NOT NULL, scope TEXT NOT NULL, studio TEXT NOT NULL, eligible BIGINT NOT NULL,
 rating_rank BIGINT NOT NULL, number DOUBLE PRECISION NOT NULL, text_value TEXT NOT NULL, key BIGINT NOT NULL,
 PRIMARY KEY(field,scope,studio,eligible,rating_rank,number,text_value,key)
);
CREATE INDEX network_index_rule_facts_text ON network_index_rule_facts(field,scope,studio,eligible,rating_rank,text_value,key);
CREATE INDEX network_index_rule_facts_key ON network_index_rule_facts(key,scope,studio,field);`

type ruleFact struct {
	field, table, column string
	numeric              bool
}

var ruleFacts = []ruleFact{
	{"votes", "catalog_titles", "vote_count", true},
	{"popularity", "catalog_titles", "popularity", true},
	{"runtime", "catalog_titles", "runtime_sec", true},
	{"language", "catalog_titles", "language", false},
	{"country", "catalog_countries", "country", false},
	{"studio", "catalog_studios", "studio", false},
}

const ruleFactMembers = "network_index_members m"

const ruleFactColumns = "field,scope,studio,eligible,rating_rank,number,text_value,key"

func insertRuleFacts(facts []ruleFact, members, where string) string {
	return "INSERT INTO network_index_rule_facts(" + ruleFactColumns + ") " + ruleFactRows(facts, members, where) + " ON CONFLICT DO NOTHING;"
}

func ruleFactRows(facts []ruleFact, members, where string) string {
	var rows []string
	for _, fact := range facts {
		num, str := "0", "LOWER(t."+fact.column+")"
		if fact.numeric {
			num, str = "t."+fact.column, "''"
		}
		rows = append(rows, "SELECT w.field,m.scope,m.studio,m.eligible,m.rating_rank,"+num+","+str+",m.key"+
			" FROM network_index_rule_fields w CROSS JOIN "+members+" JOIN "+fact.table+" t ON t.key=m.key"+
			" WHERE w.field='"+fact.field+"' AND ("+where+")")
	}
	return strings.Join(rows, " UNION ALL ")
}

func ruleFactTriggers(d store.Dialect) string {
	const clearMember = "DELETE FROM network_index_rule_facts WHERE key=OLD.key AND scope=OLD.scope AND studio=OLD.studio;"
	const clearField = "DELETE FROM network_index_rule_facts WHERE field=OLD.field;"
	const watched = "EXISTS (SELECT 1 FROM network_index_rule_fields)"
	addField := insertRuleFacts(ruleFacts, ruleFactMembers, "w.field=NEW.field")
	changed := sqliteBumpChangedPresence
	watchChanged := sqliteMarkPresence + ";"
	if d == store.Postgres {
		changed = pgBumpChangedPresence
		watchChanged = "PERFORM network_presence_changed();"
	}
	var sql strings.Builder
	row := func(name, events, table, when, body string) {
		if d == store.SQLite {
			if when != "" {
				when = " WHEN " + when
			}
			sql.WriteString("CREATE TRIGGER IF NOT EXISTS " + name + " AFTER " + events + " ON " + table + when + " BEGIN " + body + " END;")
			return
		}
		if when != "" {
			body = "IF " + when + " THEN " + body + " END IF;"
		}
		sql.WriteString(postgresTriggerFunction(name, body) + "CREATE OR REPLACE TRIGGER " + name + " AFTER " + events + " ON " + table +
			" FOR EACH ROW EXECUTE FUNCTION " + name + "();")
	}
	row("network_rule_fact_watch_insert", "INSERT", "network_index_rule_fields", "", addField+watchChanged)
	row("network_rule_fact_watch_delete", "DELETE", "network_index_rule_fields", "", clearField+watchChanged)
	if d == store.SQLite {
		row("network_rule_fact_member_insert", "INSERT", "network_index_members", "NOT "+membershipBatchActive+" AND "+watched,
			insertRuleFacts(ruleFacts, "(SELECT NEW.key AS key,NEW.scope AS scope,NEW.studio AS studio,NEW.eligible AS eligible,NEW.rating_rank AS rating_rank) m", "1=1"))
		row("network_rule_fact_member_delete", "DELETE", "network_index_members", "NOT "+membershipBatchActive+" AND "+watched, clearMember)
	} else {
		add := "IF " + watched + " THEN " + insertRuleFacts(ruleFacts, "changed m", "1=1") + " END IF;"
		del := "IF " + watched + " THEN DELETE FROM network_index_rule_facts f USING changed m" +
			" WHERE f.key=m.key AND f.scope=m.scope AND f.studio=m.studio; END IF;"
		sql.WriteString(postgresTriggerFunction("network_rule_fact_member_insert", add) +
			"CREATE OR REPLACE TRIGGER network_rule_fact_member_insert AFTER INSERT ON network_index_members" +
			" REFERENCING NEW TABLE AS changed FOR EACH STATEMENT EXECUTE FUNCTION network_rule_fact_member_insert();" +
			postgresTriggerFunction("network_rule_fact_member_delete", del) +
			"CREATE OR REPLACE TRIGGER network_rule_fact_member_delete AFTER DELETE ON network_index_members" +
			" REFERENCING OLD TABLE AS changed FOR EACH STATEMENT EXECUTE FUNCTION network_rule_fact_member_delete();")
	}
	different := " IS NOT "
	if d == store.Postgres {
		different = " IS DISTINCT FROM "
	}
	for _, fact := range ruleFacts {
		name := "network_rule_fact_" + fact.field
		when := "EXISTS (SELECT 1 FROM network_index_rule_fields WHERE field='" + fact.field + "')"
		if d == store.SQLite {
			when = "NOT " + titleBatchSQLite + " AND " + when

		}
		clear := func(key string) string {
			return "DELETE FROM network_index_rule_facts WHERE field='" + fact.field + "' AND key=" + key + ";" + changed
		}
		add := func(key string) string {
			return insertRuleFacts([]ruleFact{fact}, ruleFactMembers, "m.key="+key) + changed
		}
		change := "OLD." + fact.column + different + "NEW." + fact.column
		if fact.table == "catalog_titles" {
			row(name, "UPDATE OF "+fact.column, fact.table, "NEW.type='show' AND ("+change+") AND "+when, clear("NEW.key")+add("NEW.key"))
			continue
		}
		change = "OLD.key" + different + "NEW.key OR " + change
		// A studio or country value can change while another transaction
		// updates the same title's network membership. Serialize by title
		// before rebuilding the affected value rows.
		lock := func(key string) string { return "" }
		if d == store.Postgres {
			lock = func(key string) string {
				return "PERFORM 1 FROM catalog_titles WHERE key=" + key + " FOR NO KEY UPDATE;"
			}
		}
		row(name+"_insert", "INSERT", fact.table, when, lock("NEW.key")+clear("NEW.key")+add("NEW.key"))
		row(name+"_delete", "DELETE", fact.table, when, lock("OLD.key")+clear("OLD.key")+add("OLD.key"))
		row(name+"_update", "UPDATE OF key,"+fact.column, fact.table, "("+change+") AND "+when,
			lock("OLD.key")+clear("OLD.key")+add("OLD.key")+lock("NEW.key")+clear("NEW.key")+add("NEW.key"))
	}
	return sql.String()
}

func wantedRuleFields(d store.Dialect) string {
	const allow = " IN ('votes','popularity','runtime','language','country','studio','network')"
	if d == store.Postgres {
		return `SELECT DISTINCT CASE WHEN c.value='network' THEN 'studio' ELSE c.value END AS field
 FROM libraries l CROSS JOIN LATERAL jsonb_path_query(
 ` + pgLibraryRuleJSON + `, 'strict $.** ? (@.type() == "object" && exists (@.field)).field'
 ) j(value) CROSS JOIN LATERAL (SELECT j.value #>> '{}' AS value) c
 WHERE l.deleted=0 AND c.value` + allow
	}
	return `SELECT DISTINCT CASE WHEN c.value='network' THEN 'studio' ELSE c.value END AS field
 FROM libraries l CROSS JOIN json_tree(` + sqliteLibraryRuleJSON + `) c
 WHERE l.deleted=0 AND c.key='field' AND c.type='text' AND c.value` + allow
}

var ruleFactTables = []string{"network_index_rule_fields", "network_index_rule_facts"}

func init() {
	for _, table := range ruleFactTables {
		store.RegisterLocalTable(table)
	}
}

func registerRuleFactsRestore() {
	store.RegisterRestore("network_index_zzzz_rule_facts", func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			steps := []string{
				"DELETE FROM network_index_rule_facts; DELETE FROM network_index_rule_fields;",
				"INSERT INTO network_index_rule_fields SELECT field FROM network_index_wanted_rule_fields",
				insertRuleFacts(ruleFacts, ruleFactMembers, "1=1"),
			}
			return restoreRuleProjections(ctx, tx, ruleFactTables, steps)
		}, nil
	}, ruleFactTables...)
}
