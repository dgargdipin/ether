package app

import (
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	const component = "section_hub_membership"
	store.RegisterAfter(component, "libraries", "arr_sync", "catalog_browse_invalidation")
	store.Register(component, 1, sectionMembershipSQL(false))
	store.RegisterDialect(component, 1, store.Postgres, sectionMembershipSQL(true))
	store.Register(component, 2, "")
	store.RegisterDialect(component, 2, store.Postgres, `
CREATE TRIGGER ether_catalog_library_members_change AFTER INSERT OR UPDATE OR DELETE OR TRUNCATE ON libraries_catalogue_members
	FOR EACH STATEMENT EXECUTE FUNCTION ether_catalog_tallies_changed();
`)
}

func sectionMembershipSQL(postgres bool) string {
	var sql strings.Builder
	sql.WriteString(`CREATE TABLE section_hub_membership (
		source TEXT PRIMARY KEY, generation BIGINT NOT NULL, visibility BIGINT NOT NULL
	);`)
	for _, table := range []string{"libraries_catalogue_members", "arr_downloaded_titles"} {
		for _, change := range []struct {
			event, row string
			loss       int
		}{
			{"INSERT", "NEW", 0}, {"DELETE", "OLD", 1},
		} {
			name := "section_hubs_" + table + "_" + strings.ToLower(change.event)
			body := fmt.Sprintf(`INSERT INTO section_hub_membership(source,generation,visibility)
				VALUES (%s.source_id,1,%d) ON CONFLICT(source) DO UPDATE SET
				generation=section_hub_membership.generation+1, visibility=section_hub_membership.visibility+%d;`, change.row, change.loss, change.loss)
			if postgres {
				fmt.Fprintf(&sql, "CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN %s RETURN NULL; END; $$;", name, body)
				fmt.Fprintf(&sql, "CREATE TRIGGER %s AFTER %s ON %s FOR EACH ROW EXECUTE FUNCTION %s();", name, change.event, table, name)
			} else {
				fmt.Fprintf(&sql, "CREATE TRIGGER %s AFTER %s ON %s BEGIN %s END;", name, change.event, table, body)
			}
		}
	}
	return sql.String()
}
