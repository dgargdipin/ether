package networkindex

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

// RegisterScope mirrors an existing physical library membership table,
// whose primary key is order. SQL identifiers and expressions here come only
// from package init calls.
func RegisterScope(component, table, scopePrefix, scopeColumn, predicate, watch, order string) {
	name := "network_index_links_" + component
	store.RegisterAfter(name, "network_index", component)
	scope := func(row string) string {
		return "'" + scopePrefix + ":'||CAST(" + row + "." + scopeColumn + " AS TEXT)"
	}
	active := func(row string) string { return strings.ReplaceAll(predicate, "$.", row+".") }
	backfill := "INSERT INTO network_index_links(key,scope) SELECT DISTINCT m.key," + scope("m") +
		" FROM " + table + " m WHERE " + active("m") + " ON CONFLICT(key,scope) DO NOTHING;"
	upsert := "INSERT INTO network_index_links(key,scope) SELECT NEW.key," + scope("NEW") +
		" WHERE " + active("NEW") + " ON CONFLICT(key,scope) DO NOTHING;"
	remove := "DELETE FROM network_index_links WHERE key=OLD.key AND scope=" + scope("OLD") +
		" AND NOT EXISTS(SELECT 1 FROM " + table + " m WHERE m.key=OLD.key AND m." + scopeColumn +
		"=OLD." + scopeColumn + " AND " + active("m") + ");"
	trigger := "a_network_scope_" + component
	sqliteWhen := ""
	if component == "libraries" {
		sqliteWhen = " WHEN NOT EXISTS (SELECT 1 FROM network_index_membership_bulk WHERE fresh=0)"
	}
	// The links are filled after the server listens (backfill.go).
	pending := store.BackfillPending(name + "_backfill")
	registerScopeBackfill(name+"_backfill", name, table, order,
		"INSERT INTO network_index_links(key,scope) SELECT DISTINCT m.key,"+scope("m")+
			" FROM "+table+" m WHERE "+active("m")+" AND $range ON CONFLICT(key,scope) DO NOTHING")
	store.Register(name, 1, pending+
		"CREATE TRIGGER IF NOT EXISTS "+trigger+"_insert AFTER INSERT ON "+table+sqliteWhen+" BEGIN "+upsert+" END;"+
		"CREATE TRIGGER IF NOT EXISTS "+trigger+"_delete AFTER DELETE ON "+table+sqliteWhen+" BEGIN "+remove+" END;"+
		"CREATE TRIGGER IF NOT EXISTS "+trigger+"_update AFTER UPDATE OF "+watch+" ON "+table+sqliteWhen+" BEGIN "+remove+upsert+" END;")
	pgUpsert := "INSERT INTO network_index_links(key,scope) SELECT DISTINCT c.key," + scope("c") +
		" FROM changed c WHERE " + active("c") + " ON CONFLICT(key,scope) DO NOTHING;"
	pgRemove := "DELETE FROM network_index_links l USING changed c WHERE l.key=c.key AND l.scope=" + scope("c") +
		" AND NOT EXISTS(SELECT 1 FROM " + table + " m WHERE m.key=c.key AND m." + scopeColumn + "=c." + scopeColumn +
		" AND " + active("m") + ");"
	store.RegisterDialect(name, 1, store.Postgres, "LOCK TABLE "+table+" IN SHARE ROW EXCLUSIVE MODE;"+pending+
		postgresScopeStatement(trigger+"_insert", "INSERT", table, "NEW", pgUpsert)+
		postgresScopeStatement(trigger+"_delete", "DELETE", table, "OLD", pgRemove)+
		postgresTriggerFunction(trigger+"_update", remove+upsert)+
		"CREATE OR REPLACE TRIGGER "+trigger+"_update AFTER UPDATE OF "+watch+" ON "+table+
		" FOR EACH ROW EXECUTE FUNCTION "+trigger+"_update();")
	store.RegisterRestore(name, func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			clear := "DELETE FROM network_index_links WHERE scope LIKE '" + scopePrefix + ":%'"
			if store.RestoreDialect(ctx) == store.Postgres {
				return store.RebuildPostgresRestoreTables(ctx, tx, []string{"network_index_links"}, clear, backfill)
			}
			if _, err := tx.ExecContext(ctx, clear); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, backfill)
			return err
		}, nil
	}, "network_index_links")
}

// Keep the entire membership wave in one statement for the next projection.
func postgresScopeStatement(name, event, table, transition, body string) string {
	return postgresTriggerFunction(name, "IF EXISTS (SELECT 1 FROM changed) THEN "+body+" END IF;") +
		"CREATE OR REPLACE TRIGGER " + name + " AFTER " + event + " ON " + table + " REFERENCING " + transition +
		" TABLE AS changed FOR EACH STATEMENT EXECUTE FUNCTION " + name + "();"
}
