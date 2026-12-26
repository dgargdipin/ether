package store

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	sqlite3 "modernc.org/sqlite/lib"
)

func TestSQLiteImportPolicy(t *testing.T) {
	for _, tc := range []struct {
		action                     int32
		object, argument, database string
		allowed                    bool
	}{
		{sqlite3.SQLITE_READ, "items", "name", "main", true},
		{sqlite3.SQLITE_INSERT, "items", "", "main", true},
		{sqlite3.SQLITE_UPDATE, "items", "name", "main", true},
		{sqlite3.SQLITE_DELETE, "items", "", "main", true},
		{sqlite3.SQLITE_FUNCTION, "", "coalesce", "", true},
		{sqlite3.SQLITE_FUNCTION, "", "writefile", "", false},
		{sqlite3.SQLITE_FUNCTION, "", "readfile", "", false},
		{sqlite3.SQLITE_FUNCTION, "", "load_extension", "", false},
		{sqlite3.SQLITE_ATTACH, "", "", "", false},
		{sqlite3.SQLITE_DETACH, "", "", "", false},
		{sqlite3.SQLITE_PRAGMA, "temp_store", "", "", false},
		{sqlite3.SQLITE_SAVEPOINT, "BEGIN", "fixture", "", false},
		{sqlite3.SQLITE_CREATE_VTABLE, "items", "", "main", false},
		{sqlite3.SQLITE_CREATE_TEMP_TABLE, "items", "", "temp", false},
		{sqlite3.SQLITE_UPDATE, "sqlite_schema", "sql", "main", false},
		{sqlite3.SQLITE_READ, "items", "name", "temp", false},
		{sqlite3.SQLITE_READ, "items", "name", "other", false},
	} {
		got := sqliteImportPolicy(tc.action, tc.object, tc.argument, tc.database)
		if tc.allowed && got != sqlite3.SQLITE_OK || !tc.allowed && got != sqlite3.SQLITE_DENY {
			t.Errorf("action %d on %q (%q, %q) returned %d", tc.action, tc.object, tc.argument, tc.database, got)
		}
	}
}

func TestSQLiteDataImportUsesNativePolicy(t *testing.T) {
	ctx := t.Context()
	const schema = `CREATE TABLE items (name TEXT);`
	const importItems = `
		BEGIN;
		INSERT INTO items VALUES ('a label with SQL punctuation');
		UPDATE items SET name = upper(name);
		COMMIT;
	`
	err := WithSQLiteDataImport(ctx, schema, []string{importItems}, func(conn *sql.Conn) error {
		var name string
		if err := conn.QueryRowContext(ctx, "SELECT name FROM items").Scan(&name); err != nil {
			return err
		}
		if name != "A LABEL WITH SQL PUNCTUATION" {
			t.Fatalf("imported name %q", name)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// A later statement in a batch still receives authorization.
	err = WithSQLiteDataImport(ctx, schema, []string{importItems + "CREATE TABLE spare (name TEXT)"}, func(*sql.Conn) error {
		t.Fatal("read ran after import exceeded its schema permissions")
		return nil
	})
	if err == nil {
		t.Fatal("import changed the schema")
	}
}

func TestSQLiteDataImportHasAnAggregateInstructionBudget(t *testing.T) {
	ctx := t.Context()
	const schema = `CREATE TABLE items (name TEXT);`
	const insert = `INSERT INTO items VALUES ('example');`
	const steps = 65
	read := func(*sql.Conn) error { return nil }
	if err := withSQLiteDataImport(ctx, schema, []string{insert}, steps, read); err != nil {
		t.Fatalf("one normal query was refused: %v", err)
	}
	for _, batch := range [][]string{slices.Repeat([]string{insert}, 20), {strings.Repeat(insert, 20)}} {
		if err := withSQLiteDataImport(ctx, schema, batch, steps, read); !errors.Is(err, errSQLiteImportBudget) {
			t.Fatalf("short operations bypassed the aggregate budget: %v", err)
		}
	}
}

func TestSQLiteDataImportBoundsOperationShape(t *testing.T) {
	ctx := t.Context()
	const schema = `
		CREATE TABLE items (name TEXT);
		CREATE TABLE labels (name TEXT UNIQUE);
		CREATE TABLE kinds (name TEXT UNIQUE);
		INSERT INTO labels VALUES ('source');
		INSERT INTO kinds VALUES ('lookup');
	`
	// Keywords inside inert values, quoted column names and comments
	// remain valid, as do constant multi-row VALUES.
	normal := "INSERT INTO [items] (\"name\") VALUES ('order'), ('owner''s copy'); /* ordinary select comment */"
	lookup := `INSERT INTO items SELECT label.name FROM labels label, kinds kind WHERE kind.name = 'lookup';`
	filter := `UPDATE items SET name = 'selected' WHERE name IN ('order', 'source');`
	if err := WithSQLiteDataImport(ctx, schema, []string{normal, lookup, filter}, func(conn *sql.Conn) error {
		var count int
		if err := conn.QueryRowContext(ctx, "SELECT count(name) FROM items WHERE name = 'selected'").Scan(&count); err != nil {
			return err
		}
		if count != 2 {
			t.Fatalf("updated %d rows, want 2", count)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, operation string
		expected        error
	}{
		{"same-table source", "INSERT INTO items SELECT name FROM items;", errSQLiteImportShape},
		{"sorted lookup", "INSERT INTO items SELECT name FROM labels ORDER BY name;", errSQLiteImportShape},
		{"return rows", "INSERT INTO items VALUES ('label') RETURNING name;", errSQLiteImportRows},
		{"unclosed transaction", "BEGIN; INSERT INTO items VALUES ('label');", nil},
		{"savepoint", "SAVEPOINT fixture; RELEASE fixture;", nil},
		{"long expression list", "UPDATE items SET name = 'selected' WHERE name IN (" + strings.Repeat("'fixture',", sqliteImportMaxListItems) + "'last');", errSQLiteImportShape},
		{"many value rows", "INSERT INTO items VALUES " + strings.Repeat("('fixture'),", sqliteImportMaxListItems) + "('last');", errSQLiteImportShape},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := WithSQLiteDataImport(ctx, schema, []string{tc.operation}, func(*sql.Conn) error {
				t.Fatal("read ran after rejected operation")
				return nil
			})
			if result == nil || tc.expected != nil && !errors.Is(result, tc.expected) {
				t.Fatalf("operation returned %v, want rejection", result)
			}
		})
	}
}

func TestSQLiteDataImportBoundsStatementLength(t *testing.T) {
	const schema = `CREATE TABLE items (name TEXT);`
	const statement = `INSERT INTO items VALUES ('example');`
	operations := []string{strings.Repeat(statement, sqliteImportMaxStatementSQL/len(statement)+1)}
	if err := WithSQLiteDataImport(t.Context(), schema, operations, func(*sql.Conn) error { return nil }); err != nil {
		t.Fatalf("operation of individually small statements was refused: %v", err)
	}
	operations[0] = "INSERT INTO items /*" + strings.Repeat(" ", sqliteImportMaxStatementSQL) + "*/ VALUES ('example');"
	if err := WithSQLiteDataImport(t.Context(), schema, operations, func(*sql.Conn) error {
		t.Fatal("read ran after oversized statement")
		return nil
	}); err == nil {
		t.Fatal("oversized statement was accepted")
	}
}

func TestSQLiteImportCountsListsAcrossOneStatement(t *testing.T) {
	list := func(size int) string { return strings.Repeat("'fixture',", size-1) + "'last'" }
	const update = "UPDATE items SET name = 'selected' WHERE name IN (%s) OR name IN (%s);"
	half := sqliteImportMaxListItems / 2
	if !sqliteImportDataShape(fmt.Sprintf(update, list(half), list(half))) {
		t.Fatal("two short lists at the statement limit were refused")
	}
	if sqliteImportDataShape(fmt.Sprintf(update, list(half), list(half+1))) {
		t.Fatal("two short lists exceeded the statement limit")
	}
}
