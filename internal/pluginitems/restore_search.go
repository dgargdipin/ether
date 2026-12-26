package pluginitems

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/store"
)

// restoreSearchRun is how many items one statement of the PostgreSQL
// restore's search rebuild writes.
const restoreSearchRun = 1000

// restoreSearchCurrent reports whether a PostgreSQL restore only has to
// compute the PostgreSQL-only search columns. A dump whose projection repair
// ran and whose kinds are all indexed at the current version carries every
// field row, tally and shelf row already consistent: replanning them per
// item, as the repair does, rewrites what the copy holds. The check reads
// the receipt and plugin_kinds, a row per installed kind.
func restoreSearchCurrent(ctx context.Context, tx *sql.Tx) (bool, error) {
	if store.RestoreSourceVersion(ctx, pluginProjectionRepair) < 1 {
		return false, nil
	}
	var stale bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM plugin_kinds WHERE fts_version<?)`, currentFTSVersion).Scan(&stale)
	return !stale, err
}

// rebuildPostgresSearchColumns computes search_tsv and title_fold, the two
// columns a dump never carries, for every item in one pass in item order:
// a statement per restoreSearchRun items, read through the primary key. An
// item of a kind that is no longer installed is searched by its title, as
// the repair's orphan pass does.
func rebuildPostgresSearchColumns(ctx context.Context, tx *sql.Tx) error {
	decls := map[[2]string]*plugins.MediaKindMeta{}
	rows, err := tx.QueryContext(ctx, `SELECT plugin_id,kind_key,decl FROM plugin_kinds`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var plugin, kind, raw string
		if err := rows.Scan(&plugin, &kind, &raw); err != nil {
			rows.Close()
			return err
		}
		var decl plugins.MediaKindMeta
		if json.Unmarshal([]byte(raw), &decl) == nil {
			decls[[2]string{plugin, kind}] = &decl
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for after := ""; ; {
		rows, err := tx.QueryContext(ctx, `SELECT item_ref,plugin_id,kind_key,title,fields FROM plugin_items
			WHERE item_ref>? ORDER BY item_ref LIMIT ?`, after, restoreSearchRun)
		if err != nil {
			return err
		}
		docs := make([]reindexFTSWrite, 0, restoreSearchRun)
		for rows.Next() {
			var doc reindexFTSWrite
			var plugin, kind, fields string
			if err := rows.Scan(&doc.itemRef, &plugin, &kind, &doc.title, &fields); err != nil {
				rows.Close()
				return err
			}
			if decl := decls[[2]string{plugin, kind}]; decl != nil {
				_, doc.fields, doc.people = extractIndexData(*decl, fields)
			}
			docs = append(docs, doc)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(docs) == 0 {
			return nil
		}
		if err := writeReindexFTS(ctx, tx, true, docs); err != nil {
			return err
		}
		after = docs[len(docs)-1].itemRef
	}
}
