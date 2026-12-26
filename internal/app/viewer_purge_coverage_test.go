package app

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// Every table that holds a viewer column must say how a viewer's rows are
// purged and merged (store.RegisterViewerTable and friends, in the owning
// package) or be explicitly exempt. This walks the fully migrated schema
// of the real binary so a future per-viewer table cannot slip through.
func TestViewerPurgeCoverage(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	viewerColumns := map[string]bool{"user_id": true, "viewer_id": true, "viewer": true, "owner_user_id": true}

	holders := map[string][]string{} // table -> viewer columns
	tables := map[string]bool{}
	if store.DialectOf(db) == store.Postgres {
		rows, err := db.QueryContext(ctx, `SELECT c.table_name, c.column_name
			FROM information_schema.columns c
			JOIN information_schema.tables t USING (table_catalog, table_schema, table_name)
			WHERE c.table_schema = current_schema() AND t.table_type = 'BASE TABLE'
			ORDER BY c.table_name, c.column_name`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var table, column string
			if err := rows.Scan(&table, &column); err != nil {
				t.Fatal(err)
			}
			tables[table] = true
			if viewerColumns[column] {
				holders[table] = append(holders[table], column)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
	} else {
		rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			names = append(names, name)
			tables[name] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		for _, table := range names {
			cols, err := db.QueryContext(ctx, fmt.Sprintf(`SELECT name FROM pragma_table_info(%q)`, table))
			if err != nil {
				t.Fatal(err)
			}
			for cols.Next() {
				var column string
				if err := cols.Scan(&column); err != nil {
					cols.Close()
					t.Fatal(err)
				}
				if viewerColumns[column] {
					holders[table] = append(holders[table], column)
				}
			}
			cols.Close()
			if err := cols.Err(); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(holders) == 0 {
		t.Fatal("no per-viewer tables found; schema walk is broken")
	}
	covered, exempt := store.ViewerCoverage()
	var missing []string
	for table, cols := range holders {
		if _, ok := covered[table]; ok {
			continue
		}
		if _, ok := exempt[table]; ok {
			continue
		}
		missing = append(missing, table+" ("+strings.Join(cols, ",")+")")
	}
	if len(missing) > 0 {
		t.Fatalf("per-viewer tables with no registered purge/merge or exemption:\n%s", strings.Join(missing, "\n"))
	}
	// Custom callbacks can hold viewer references in documents, as
	// personalize_pages does. Every registration must still name a real table.
	for table := range covered {
		if !tables[table] {
			t.Errorf("viewer registration for %s, but no such table in the schema", table)
		}
	}
}
