package pluginitems

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/store"
)

const pluginProjectionRepair = "plugin_item_projection_repair"

// projectionRepairRun is how many items one repair chunk reads, whether or
// not any of them needs repair. A chunk holds the writer, and the first one
// runs before the server listens, so what it reads cannot follow the size of
// a kind: almost every item of a healthy kind needs nothing.
const projectionRepairRun = 512

func init() {
	const component = pluginProjectionRepair
	store.RegisterAfterVersion(component, 1, "pluginitems", reindexCursorMigrationVersion)
	store.RegisterAfterVersion(component, 1, "plugin_parent_leaf_repair", 1)
	store.Register(component, 1, "")
	store.RegisterSQLiteChunks(component, 1, func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		return repairPluginProjectionChunk(ctx, tx, false, cursor)
	})
	store.RegisterPostgresChunks(component, 1, func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		return repairPluginProjectionChunk(ctx, tx, true, cursor)
	})
}

type projectionRepairCursor struct {
	Plugin, Kind, Item string
	Orphans            bool
}

func repairPluginProjectionsTx(ctx context.Context, tx *sql.Tx, isPG bool) error {
	for cursor := ""; ; {
		next, done, err := repairPluginProjectionChunk(ctx, tx, isPG, cursor)
		if err != nil || done {
			return err
		}
		cursor = next
	}
}

// BuildFixtureProjections finishes plugin kinds a fixture loaded straight
// into plugin_items: it marks each kind's index current and writes the
// search projection of every item that lacks one, in the bounded chunks a
// restore uses. Without it the first start rebuilds the whole library in
// the background.
func BuildFixtureProjections(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, `UPDATE plugin_kinds SET fts_version=?, reindex_after_ref='' WHERE fts_version<?`,
		currentFTSVersion, currentFTSVersion); err != nil {
		return err
	}
	isPG := store.DialectOf(db) == store.Postgres
	for cursor := ""; ; {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		next, done, err := repairPluginProjectionChunk(ctx, tx, isPG, cursor)
		if err == nil {
			err = tx.Commit()
		}
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		if done {
			return nil
		}
		cursor = next
	}
}

func repairPluginProjectionChunk(ctx context.Context, tx *sql.Tx, isPG bool, cursor string) (string, bool, error) {
	var pos projectionRepairCursor
	if cursor != "" {
		if err := json.Unmarshal([]byte(cursor), &pos); err != nil {
			return cursor, false, err
		}
	}
	advance := func() (string, bool, error) {
		next, err := json.Marshal(pos)
		return string(next), false, err
	}
	missing := `NOT EXISTS (SELECT 1 FROM plugin_item_fts f WHERE f.rowid=plugin_items.seq)
		AND (trim(title)<>'' OR fields<>'{}')`
	if isPG {
		missing = `title_fold IS NULL OR (search_tsv=''::tsvector AND (title<>'' OR fields<>'{}'))`
	}
	if pos.Orphans {
		next, done, err := repairOrphanProjectionChunk(ctx, tx, isPG, pos.Item, missing)
		if err != nil || done {
			return cursor, done, err
		}
		pos.Item = next
		return advance()
	}

	query := `SELECT plugin_id,kind_key,library_id,decl,fts_version FROM plugin_kinds`
	var args []any
	if cursor != "" {
		op := ">"
		if pos.Item != "" {
			op = ">="
		}
		query += ` WHERE (plugin_id,kind_key)` + op + ` (?,?)`
		args = append(args, pos.Plugin, pos.Kind)
	}
	query += ` ORDER BY plugin_id,kind_key LIMIT 1`
	if isPG {
		query += " FOR UPDATE"
	}
	var k pendingKindRow
	var lib, version int64
	err := tx.QueryRowContext(ctx, query, args...).Scan(&k.pluginID, &k.kindKey, &lib, &k.declJSON, &version)
	if errors.Is(err, sql.ErrNoRows) {
		pos = projectionRepairCursor{Orphans: true}
		return advance()
	}
	if err != nil {
		return cursor, false, err
	}
	if pos.Plugin != k.pluginID || pos.Kind != k.kindKey {
		pos = projectionRepairCursor{Plugin: k.pluginID, Kind: k.kindKey}
	}
	k.libraryID = core.LibraryID(lib)
	var decl plugins.MediaKindMeta
	if err := json.Unmarshal([]byte(k.declJSON), &decl); err != nil {
		// As with the legacy repair, an unreadable declaration does not
		// block healthy plugin kinds from upgrading.
		pos.Item = ""
		return advance()
	}
	var candidate string
	var fields []any
	if version >= currentFTSVersion {
		candidate = " AND (" + missing
		for _, field := range decl.Fields {
			if isArtistStringField(field) {
				fields = append(fields, field.Key)
			}
		}
		if len(fields) != 0 {
			candidate += ` OR EXISTS (SELECT 1 FROM plugin_item_fields f WHERE f.item_ref=plugin_items.item_ref
				AND f.v_text<>'' AND f.v_int=0 AND f.field IN (` + store.Placeholders(len(fields)) + `))`
		}
		candidate += ")"
	}
	// Use the same presence lock and projection diff as item writes.
	if err := lockFieldPresence(ctx, tx, isPG, k.libraryID); err != nil {
		return cursor, false, err
	}
	// The kind's items are the references that begin with its prefix. Bound
	// the run on the reference and on the external id, so that the read is a
	// run of one index whichever of the two the planner walks.
	prefix := string(core.NewItemRef(k.pluginID, k.kindKey, ""))
	after := strings.TrimPrefix(pos.Item, prefix)
	var last string
	err = tx.QueryRowContext(ctx, `SELECT external_id FROM plugin_items WHERE plugin_id=? AND kind_key=? AND external_id>?
		ORDER BY external_id LIMIT 1 OFFSET ?`, k.pluginID, k.kindKey, after, projectionRepairRun-1).Scan(&last)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return cursor, false, err
	}
	run, runArgs := ` AND item_ref<? AND external_id>?`, []any{prefix[:len(prefix)-1] + ";", after}
	if last != "" {
		run, runArgs = ` AND item_ref<=? AND external_id>? AND external_id<=?`, []any{prefix + last, after, last}
	}
	_, next, done, write, err := planKindReindexChunk(ctx, tx, isPG, true, k.pluginID, k.kindKey, k.libraryID, decl,
		max(pos.Item, prefix), 64, run+candidate, append(runArgs, fields...))
	if err != nil {
		return cursor, false, err
	}
	if done && last != "" {
		// Nothing else in this run needs repair; the kind goes on after it.
		next, done = prefix+last, false
	}
	if write != nil {
		if err := write(ctx, tx); err != nil {
			return cursor, false, err
		}
		dialect := store.SQLite
		if isPG {
			dialect = store.Postgres
		}
		if err := maintainShelfAdmissions(ctx, tx, dialect, k.libraryID); err != nil {
			return cursor, false, err
		}
	}
	pos.Item = next
	if done {
		if version < currentFTSVersion {
			if err := saveKindReindexProgress(ctx, tx, k.pluginID, k.kindKey, "", true); err != nil {
				return cursor, false, err
			}
		}
		pos.Item = ""
	}
	return advance()
}

func repairOrphanProjectionChunk(ctx context.Context, tx *sql.Tx, isPG bool, cursor, missing string) (string, bool, error) {
	// Orphans are rare, so the read is bounded by the items it passes, not
	// by the orphans it finds.
	var last string
	err := tx.QueryRowContext(ctx, `SELECT item_ref FROM plugin_items WHERE item_ref>? ORDER BY item_ref LIMIT 1 OFFSET ?`,
		cursor, projectionRepairRun-1).Scan(&last)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return cursor, false, err
	}
	run, args := "", []any{cursor}
	if last != "" {
		run, args = " AND item_ref<=?", append(args, last)
	}
	rows, err := tx.QueryContext(ctx, `SELECT item_ref,seq,library_id,title FROM plugin_items WHERE item_ref>?`+run+` AND (`+missing+`)
		AND NOT EXISTS (SELECT 1 FROM plugin_kinds k WHERE k.plugin_id=plugin_items.plugin_id AND k.kind_key=plugin_items.kind_key)
		ORDER BY item_ref LIMIT 64`, args...)
	if err != nil {
		return cursor, false, err
	}
	var batch []reindexFTSWrite
	for rows.Next() {
		var r reindexFTSWrite
		if err := rows.Scan(&r.itemRef, &r.seq, &r.libraryID, &r.title); err != nil {
			rows.Close()
			return cursor, false, err
		}
		batch = append(batch, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return cursor, false, err
	}
	if len(batch) == 0 {
		// The table goes on after a full run without an orphan.
		return last, last == "", nil
	}
	if err := writeReindexFTS(ctx, tx, isPG, batch); err != nil {
		return cursor, false, err
	}
	return batch[len(batch)-1].itemRef, false, nil
}
