package pluginitems

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Shelf admission answers "which items may this viewer see on a shelf, in
// this order" from an index instead of evaluating the viewer's policy on
// every row it passes.
//
// An admitted item has one entry row, and one more for each collection view
// it is a member of. The entry's cell names the exact set of (policy, label
// band) that admit it at its level, so an item's rows do not multiply with
// viewers or policies: a policy reads the cells that contain it, one index
// range per cell. Each entry has posting rows with the same cell for the
// declared shelf orders and facet values an entry order cannot seek.
//
// Everything here is derived. Rows are written by the transaction that
// changed an item, or by online work in bounded chunks; never by a migration,
// never by a read, and never for a whole library in one transaction.
const (
	shelfSchemaVersion              = 89
	shelfMarkVersion                = 81
	shelfAdmissionItemUpdateVersion = 84

	// One batch of items is evaluated, compared and rewritten together. It is
	// also the most a single online step holds the writer for.
	shelfChunk = 256
	// A writer maintains at most this many chunks of a library's marked
	// items in its own transaction. Beyond that the marks stay and online
	// work drains them, while readers use the exact predicate.
	shelfInlineChunks = 4
)

// The key every arm seeks after (library, cell, list, value), per order
// shape. A posting row is in exactly one of these indexes.
//
// A library breaks ties by item, ascending. A collection view breaks them in
// the direction of its order, except by release date, so its descending
// orders are the ascending indexes read backwards (shelfCollectionOrd).
var shelfPostingOrders = []string{
	"released DESC,item_ref",
	"released,item_ref",
	"n,item_ref,released",
	"n DESC,item_ref,released",
	"r,item_ref,released",
	"r DESC,item_ref,released",
	"t,item_ref,released",
	"t DESC,item_ref,released",
}

// The first shelf admission (beta 8 development builds) kept one copy of
// every row per policy. Nothing reads these any more.
var retiredShelfTables = []string{
	"plugin_shelf_admission", "plugin_shelf_admission_facet", "plugin_shelf_admission_collection",
	"plugin_shelf_admission_policy", "plugin_shelf_admission_viewer", "plugin_shelf_admission_recording_viewer",
	"plugin_shelf_admission_facet_count", "plugin_shelf_text_release",
}

var shelfTables = []string{
	"plugin_shelf_library", "plugin_shelf_policy", "plugin_shelf_viewer",
	"plugin_shelf_cell", "plugin_shelf_entry", "plugin_shelf_posting",
}

func init() {
	for _, d := range []store.Dialect{store.SQLite, store.Postgres} {
		if d == store.SQLite {
			store.Register("pluginitems", shelfMarkVersion, shelfMarkDDL(d))
			store.Register("pluginitems", shelfAdmissionItemUpdateVersion, shelfAdmissionItemUpdateTrigger(d))
			store.Register("pluginitems", shelfSchemaVersion, shelfSchemaDDL(d))
		} else {
			store.RegisterDialect("pluginitems", shelfMarkVersion, d, shelfMarkDDL(d))
			store.RegisterDialect("pluginitems", shelfAdmissionItemUpdateVersion, d, shelfAdmissionItemUpdateTrigger(d))
			store.RegisterDialect("pluginitems", shelfSchemaVersion, d, shelfSchemaDDL(d))
		}
	}
	// Version 83 counted postings per policy. Cells replace it.
	store.Register("pluginitems", 83, "")

	store.RegisterViewerPurge("pluginitems", []string{"plugin_shelf_viewer"}, purgeShelfAdmissionViewer)
	store.RegisterViewerMerge("pluginitems", []string{"plugin_shelf_viewer"}, mergeShelfAdmissionViewer)
	for _, table := range shelfTables {
		store.RegisterLocalTable(table)
	}
	store.RegisterLocalTable("plugin_shelf_admission_dirty")
	for _, table := range retiredShelfTables {
		store.RegisterRetiredTable(table)
	}
	// A restored catalogue is served by the exact predicate until the next
	// publication registers its policies and online work builds the index.
	maintained := append(append([]string(nil), shelfTables...), "plugin_shelf_admission_dirty")
	store.RegisterRestore("pluginitems_shelf_admission", func(ctx context.Context, tx *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		libraries, err := shelfLibraryIDs(ctx, tx, "SELECT library_id FROM plugin_shelf_library ORDER BY library_id")
		if err != nil {
			return nil, err
		}
		if err := lockShelfLibraries(ctx, tx, store.RestoreDialect(ctx), libraries); err != nil {
			return nil, err
		}
		for _, table := range shelfTables {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+table); err != nil {
				return nil, err
			}
		}
		return func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "DELETE FROM plugin_shelf_admission_dirty")
			return err
		}, nil
	}, maintained...)
	store.RegisterOnlineSource("plugin-shelf", resumeShelfWork)
}

// Changed items are marked by triggers and consumed by the writer or by
// online work. PostgreSQL keys a mark by its writing transaction as well, so
// two transactions that touch the same item never wait on each other's mark.
func shelfMarkDDL(d store.Dialect) string {
	ref, writer := "TEXT", "0"
	if d == store.Postgres {
		ref, writer = `TEXT COLLATE "C"`, "txid_current()"
	}
	old := "INSERT INTO plugin_shelf_admission_dirty(library_id,item_ref) VALUES(OLD.library_id,OLD.item_ref) ON CONFLICT DO NOTHING;"
	added := "INSERT INTO plugin_shelf_admission_dirty(library_id,item_ref) VALUES(NEW.library_id,NEW.item_ref) ON CONFLICT DO NOTHING;"
	fieldMark := func(row string) string {
		return "INSERT INTO plugin_shelf_admission_dirty(library_id,item_ref) SELECT library_id,item_ref FROM plugin_items WHERE item_ref=" + row + ".item_ref ON CONFLICT DO NOTHING;"
	}
	return `CREATE TABLE IF NOT EXISTS plugin_shelf_admission_dirty (
	library_id BIGINT NOT NULL, item_ref ` + ref + ` NOT NULL, writer BIGINT NOT NULL DEFAULT (` + writer + `),
	PRIMARY KEY(library_id,item_ref,writer)
);
` +
		collectionDerivedTrigger(d, "plugin_items", "INSERT", "shelf_admission_add", "", added) +
		collectionDerivedTrigger(d, "plugin_items", "DELETE", "shelf_admission_remove", "", old) +
		collectionDerivedTrigger(d, "plugin_item_fields", "INSERT", "shelf_admission_add", "", fieldMark("NEW")) +
		collectionDerivedTrigger(d, "plugin_item_fields", "DELETE", "shelf_admission_remove", "", fieldMark("OLD")) +
		collectionDerivedTrigger(d, "plugin_item_fields", "UPDATE OF item_ref,field,v_text,v_int,v_real", "shelf_admission_change", triggerColumnsChanged(d == store.Postgres, "item_ref,field,v_text,v_int,v_real"), fieldMark("OLD")+fieldMark("NEW"))
}

func shelfAdmissionItemUpdateTrigger(d store.Dialect) string {
	const relevant = "library_id,level,fields,year,released,rating,sort_title,added_at,idx,track_order,rating_level,browse_display_level,browse_rating_kind,seq,item_ref"
	const marks = `INSERT INTO plugin_shelf_admission_dirty(library_id,item_ref)
		VALUES (OLD.library_id,OLD.item_ref),(NEW.library_id,NEW.item_ref) ON CONFLICT DO NOTHING;`
	return collectionDerivedTrigger(d, "plugin_items", "UPDATE OF "+relevant, "shelf_admission_change", triggerColumnsChanged(d == store.Postgres, relevant), marks)
}

// Every table is created empty, so this migration does no work that follows
// the size of a library. It also stops maintaining the text projection that
// version 78 used to fill; the retired tables themselves are dropped online.
func shelfSchemaDDL(d store.Dialect) string {
	pg := d == store.Postgres
	ref, value := "TEXT", "value"
	if pg {
		ref, value = `TEXT COLLATE "C"`, "(md5(value))"
	}
	var b strings.Builder
	b.WriteString(`
CREATE TABLE IF NOT EXISTS plugin_shelf_library (
	library_id BIGINT PRIMARY KEY, epoch BIGINT NOT NULL, built BIGINT NOT NULL,
	pass BIGINT NOT NULL, pass_seq BIGINT NOT NULL,
	plan_hash TEXT NOT NULL, plan TEXT NOT NULL, plan_since BIGINT NOT NULL,
	next_policy BIGINT NOT NULL, next_cell BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS plugin_shelf_policy (
	library_id BIGINT NOT NULL, policy_id BIGINT NOT NULL, collection_id BIGINT NOT NULL,
	program_hash TEXT NOT NULL, predicate TEXT NOT NULL, arguments TEXT NOT NULL, since BIGINT NOT NULL,
	PRIMARY KEY(library_id,policy_id)
);
CREATE UNIQUE INDEX IF NOT EXISTS plugin_shelf_policy_program ON plugin_shelf_policy(library_id,program_hash);
CREATE TABLE IF NOT EXISTS plugin_shelf_viewer (
	viewer_id BIGINT NOT NULL, view_id BIGINT NOT NULL, library_id BIGINT NOT NULL, policy_id BIGINT NOT NULL,
	PRIMARY KEY(viewer_id,view_id)
);
CREATE INDEX IF NOT EXISTS plugin_shelf_viewer_policy ON plugin_shelf_viewer(library_id,policy_id);
CREATE TABLE IF NOT EXISTS plugin_shelf_cell (
	library_id BIGINT NOT NULL, policy_id BIGINT NOT NULL, band INTEGER NOT NULL, cell_id BIGINT NOT NULL,
	level ` + ref + ` NOT NULL,
	PRIMARY KEY(library_id,policy_id,band,cell_id)
);
CREATE INDEX IF NOT EXISTS plugin_shelf_cell_id ON plugin_shelf_cell(library_id,cell_id);
CREATE TABLE IF NOT EXISTS plugin_shelf_entry (
	library_id BIGINT NOT NULL, source_ref ` + ref + ` NOT NULL, collection_id BIGINT NOT NULL, item_ref ` + ref + ` NOT NULL,
	cell BIGINT NOT NULL, digest BIGINT NOT NULL,
	released BIGINT NOT NULL, added_at BIGINT NOT NULL, rating DOUBLE PRECISION NOT NULL,
	PRIMARY KEY(library_id,source_ref,collection_id,item_ref)
);
CREATE INDEX IF NOT EXISTS plugin_shelf_entry_released ON plugin_shelf_entry(library_id,cell,released DESC,item_ref);
CREATE INDEX IF NOT EXISTS plugin_shelf_entry_added ON plugin_shelf_entry(library_id,cell,added_at DESC,item_ref,released) WHERE collection_id=0;
CREATE INDEX IF NOT EXISTS plugin_shelf_entry_rating ON plugin_shelf_entry(library_id,cell,rating DESC,item_ref,released) WHERE collection_id=0;
CREATE INDEX IF NOT EXISTS plugin_shelf_entry_scope_added ON plugin_shelf_entry(library_id,cell,added_at,item_ref,released) WHERE collection_id>0;
CREATE INDEX IF NOT EXISTS plugin_shelf_entry_scope_rating ON plugin_shelf_entry(library_id,cell,rating,item_ref,released) WHERE collection_id>0;
CREATE TABLE IF NOT EXISTS plugin_shelf_posting (
	library_id BIGINT NOT NULL, cell BIGINT NOT NULL, source_ref ` + ref + ` NOT NULL, item_ref ` + ref + ` NOT NULL,
	list TEXT NOT NULL, value TEXT NOT NULL, ord INTEGER NOT NULL,
	released BIGINT NOT NULL, n BIGINT NOT NULL, r DOUBLE PRECISION NOT NULL, t ` + ref + ` NOT NULL
);
CREATE INDEX IF NOT EXISTS plugin_shelf_posting_source ON plugin_shelf_posting(library_id,source_ref);
`)
	for ord, key := range shelfPostingOrders {
		fmt.Fprintf(&b, "CREATE INDEX IF NOT EXISTS %s ON plugin_shelf_posting(library_id,cell,list,%s,%s) WHERE ord=%d;\n",
			shelfPostingIndex(ord), value, key, ord)
	}
	for _, trigger := range [][2]string{
		{"plugin_item_fields", "shelf_release_add"}, {"plugin_item_fields", "shelf_release_remove"},
		{"plugin_item_fields", "shelf_release_replace"}, {"plugin_items", "shelf_release_move"},
		{"plugin_items", "shelf_release_remove"},
	} {
		name := trigger[0] + "_" + trigger[1]
		if pg {
			fmt.Fprintf(&b, "DROP TRIGGER IF EXISTS %s ON %s;\nDROP FUNCTION IF EXISTS %s();\n", name, trigger[0], name)
		} else {
			fmt.Fprintf(&b, "DROP TRIGGER IF EXISTS %s;\n", name)
		}
	}
	return b.String()
}

func shelfPostingIndex(ord int) string {
	return fmt.Sprintf("plugin_shelf_posting_o%d", ord)
}

func shelfLibraryIDs(ctx context.Context, q queryer, query string, args ...any) ([]core.LibraryID, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var libraries []core.LibraryID
	for rows.Next() {
		var library core.LibraryID
		if err := rows.Scan(&library); err != nil {
			return nil, err
		}
		libraries = append(libraries, library)
	}
	return libraries, rows.Err()
}

// retiredShelfObject names one table or index of the first shelf admission
// that still exists, or "" when none does.
func retiredShelfObject(ctx context.Context, q queryer, d store.Dialect) (name string, table bool, err error) {
	names := append([]string(nil), retiredShelfTables...)
	for _, field := range shelfRatingSorts {
		for _, dir := range []string{"ASC", "DESC"} {
			names = append(names, shelfRatingIndex(field, dir))
		}
	}
	args := make([]any, len(names))
	for i, name := range names {
		args[i] = name
	}
	query := `SELECT name,type FROM sqlite_schema WHERE type IN ('table','index') AND name IN (` + store.Placeholders(len(names)) + `) ORDER BY name LIMIT 1`
	if d == store.Postgres {
		query = `SELECT c.relname,CASE WHEN c.relkind='i' THEN 'index' ELSE 'table' END FROM pg_class c
			JOIN pg_namespace n ON n.oid=c.relnamespace
			WHERE n.nspname=current_schema() AND c.relkind IN ('r','i') AND c.relname IN (` + store.Placeholders(len(names)) + `) ORDER BY c.relname LIMIT 1`
	}
	var kind string
	err = q.QueryRowContext(ctx, query, args...).Scan(&name, &kind)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	return name, kind == "table", err
}

const shelfRetireWork = "plugin-shelf-retire"

// retireShelfObjects drops one retired table or index per step. Dropping
// frees pages without visiting the rows, and no statement reads these
// objects, so a step is short whatever the old tables held.
func retireShelfObjects(d store.Dialect) store.OnlineStep {
	return func(ctx context.Context, tx *sql.Tx) (bool, error) {
		name, table, err := retiredShelfObject(ctx, tx, d)
		if err != nil || name == "" {
			return err == nil, err
		}
		if d == store.Postgres {
			// Never queue the catalogue's readers behind this lock request.
			if _, err := tx.ExecContext(ctx, "SET LOCAL lock_timeout='500ms'"); err != nil {
				return false, err
			}
		}
		statement := "DROP INDEX IF EXISTS " + name
		if table {
			statement = "DROP TABLE IF EXISTS " + name
		}
		_, err = tx.ExecContext(ctx, statement)
		return false, err
	}
}
