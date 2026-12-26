package collections

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/core"
)

func readPluginShelfMembers(ctx context.Context, tx *sql.Tx, id int64) (map[core.RatingKey]bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT key, shared FROM collections_members WHERE spec_id=? AND key>? AND key<?`,
		id, core.LocalKey(0), core.AllocatedEpisodeBase)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	prior := make(map[core.RatingKey]bool)
	for rows.Next() {
		var key core.RatingKey
		var shared int
		if err := rows.Scan(&key, &shared); err != nil {
			return nil, err
		}
		if key.IsPluginKey() {
			prior[key] = shared != 0
		}
	}
	return prior, rows.Err()
}

func changedPluginShelfMembers(prior map[core.RatingKey]bool, keys []core.RatingKey, unshared map[core.RatingKey]bool) []core.RatingKey {
	var changed []core.RatingKey
	for _, key := range keys {
		if !key.IsPluginKey() {
			continue
		}
		shared, known := prior[key]
		if !known || shared != !unshared[key] {
			changed = append(changed, key)
		}
		delete(prior, key)
	}
	for key := range prior {
		changed = append(changed, key)
	}
	return changed
}
