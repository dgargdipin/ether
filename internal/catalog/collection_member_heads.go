package catalog

import (
	"context"
	"encoding/json"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// collectionMemberReleasedSQL mirrors Title.IsReleased for the catalog_titles
// alias t. Pass the current Unix second twice to the two cutoffs.
const collectionMemberReleasedSQL = `((t.release_known=1 AND t.released_ts <= ?)
				    OR (t.type = 'movie' AND EXISTS (
				      SELECT 1 FROM catalog_home_release h WHERE h.key = t.key
				        AND h.checked <> 0 AND h.earliest_ts <> 0 AND h.earliest_ts <= ? LIMIT 1 OFFSET 0
				    )))`

type CollectionMemberHead struct {
	Keys  []core.RatingKey
	Count int
}

// CollectionReleasedMemberPresence returns 1 for collections with a released
// member and 0 otherwise, using the same release predicate as the head count.
func (m *Mirror) CollectionReleasedMemberPresence(ctx context.Context, ids []int64) (map[int64]int, error) {
	if len(ids) == 0 {
		return map[int64]int{}, nil
	}
	now := m.now().Unix()
	encoded, _ := json.Marshal(ids)
	rows, err := m.db.QueryContext(ctx, collectionMemberPresenceSQL(m.db, false, "t.adult=0 AND "+collectionMemberReleasedSQL),
		string(encoded), now, now)
	return scanCollectionMemberValues(rows, err, len(ids))
}

// CollectionMemberHeads returns a released prefix and an exact count per collection.
// In postersOnly mode it seeks the same prefix and returns only poster candidates.
func (m *Mirror) CollectionMemberHeads(ctx context.Context, ids []int64, limit int, postersOnly bool) (map[int64]CollectionMemberHead, error) {
	return m.collectionMemberHeads(ctx, ids, limit, postersOnly, !postersOnly)
}

func (m *Mirror) CollectionMemberPrefix(ctx context.Context, id int64, limit int) ([]core.RatingKey, error) {
	heads, err := m.collectionMemberHeads(ctx, []int64{id}, limit, false, false)
	return heads[id].Keys, err
}

func (m *Mirror) collectionMemberHeads(ctx context.Context, ids []int64, limit int, postersOnly, countMembers bool) (map[int64]CollectionMemberHead, error) {
	out := make(map[int64]CollectionMemberHead, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	encoded, _ := json.Marshal(ids)
	now := m.now().Unix()
	array := "json_group_array"
	if store.DialectOf(m.db) == store.Postgres {
		array = "json_agg"
	}
	eligible := ` FROM collections_members cm
		CROSS JOIN catalog_titles t
		WHERE cm.spec_id = r.spec_id AND t.key = cm.key AND t.adult = 0
		  AND ` + collectionMemberReleasedSQL
	count := "0"
	args := []any{string(encoded)}
	if countMembers {
		count = "(SELECT COUNT(*)" + eligible + ")"
		args = append(args, now, now)
	}
	prefix := "'[]'"
	if limit > 0 {
		head := "SELECT cm.key, cm.pos, t.poster" + eligible + " ORDER BY cm.pos LIMIT ?"
		posterFilter := ""
		if postersOnly {
			// Keep the poster candidates in the same member prefix.
			posterFilter = " WHERE poster <> ''"
		}
		prefix = "COALESCE((SELECT CAST(" + array + "(key ORDER BY pos) AS TEXT) FROM (" + head + ") head" + posterFilter + "), '[]')"
		args = append(args, now, now, limit)
	}
	rows, err := m.db.QueryContext(ctx, `WITH requested(spec_id) AS (`+jsonIntegerRows(m.db)+`)
		SELECT r.spec_id, `+count+`, `+prefix+`
		FROM requested r`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var head CollectionMemberHead
		var keys []byte
		if err := rows.Scan(&id, &head.Count, &keys); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(keys, &head.Keys); err != nil {
			return nil, err
		}
		if len(head.Keys) > 0 || head.Count > 0 {
			out[id] = head
		}
	}
	return out, rows.Err()
}
