package collections

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// SharedMembership returns materialized shared members among the supplied keys.
func SharedMembership(ctx context.Context, db *sql.DB, collectionID int64, keys []core.RatingKey) ([]core.RatingKey, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(keys)+1)
	args = append(args, collectionID)
	for _, key := range keys {
		args = append(args, int64(key))
	}
	rows, err := db.QueryContext(ctx,
		`SELECT key FROM collections_members WHERE spec_id=? AND shared=1 AND key IN (`+store.Placeholders(len(keys))+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var members []core.RatingKey
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		members = append(members, key)
	}
	return members, rows.Err()
}

// SharedMemberCount counts materialized shared members of a collection.
func SharedMemberCount(ctx context.Context, db *sql.DB, collectionID int64) (int, error) {
	var count int
	err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM collections_members WHERE spec_id=? AND shared=1`, collectionID).Scan(&count)
	return count, err
}
