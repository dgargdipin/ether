package pluginitems

import (
	"context"
	"database/sql"
	"github.com/braedonsaunders/ether/internal/store"
)

const shelfProjectionBackfill = "plugin_shelf_projection_backfill"

const shelfProjectionItemChunk = 32

// SQLite fills a projection in larger pages than PostgreSQL: there is one
// writer and no row lock to hold. Every page is one short writer turn after
// the server listens (store.RegisterSQLiteChunks).
const shelfProjectionSQLitePage = 256

// shelfProjectionRefPage returns the last of the next page of distinct item
// references in table, or "" when none follow after.
func shelfProjectionRefPage(ctx context.Context, tx *sql.Tx, table, after string) (string, error) {
	var last sql.NullString
	err := tx.QueryRowContext(ctx, "SELECT MAX(item_ref) FROM (SELECT DISTINCT item_ref FROM "+table+
		" WHERE item_ref>? ORDER BY item_ref LIMIT ?)", after, store.ChunkRows(ctx, shelfProjectionSQLitePage)).Scan(&last)
	return last.String, err
}

// A new item inserted behind this cursor is already maintained by its
// triggers. Never skip locked rows, since the cursor must cover every old key.
func shelfProjectionItemPage(ctx context.Context, tx *sql.Tx, after string, lock bool) ([]string, error) {
	query := "SELECT item_ref FROM plugin_items WHERE item_ref>? ORDER BY item_ref LIMIT ?"
	if lock {
		query += " FOR SHARE"
	}
	rows, err := tx.QueryContext(ctx, query, after, store.ChunkRows(ctx, shelfProjectionItemChunk))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var refs []string
	for rows.Next() {
		var ref string
		if err := rows.Scan(&ref); err != nil {
			return nil, err
		}
		refs = append(refs, ref)
	}
	return refs, rows.Err()
}
