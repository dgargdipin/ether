package pluginitems

import (
	"context"
	"database/sql"
)

// Read the identifying values that affect admission before a collection
// replaces its rows. Order positions elsewhere in the collection do not
// force re-evaluation of unchanged shelf entries.
func collectionShelfMembers(ctx context.Context, tx *sql.Tx, id int64) (map[string]collectionShelfMember, error) {
	rows, err := tx.QueryContext(ctx, `SELECT item_ref,source_ref,sort_title,idx FROM plugin_collection_items
		WHERE collection_id=? AND live=1`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]collectionShelfMember)
	for rows.Next() {
		var ref string
		var m collectionShelfMember
		if err := rows.Scan(&ref, &m.source, &m.title, &m.idx); err != nil {
			return nil, err
		}
		out[ref] = m
	}
	return out, rows.Err()
}

type collectionShelfMember struct {
	source, title string
	idx           int
}
