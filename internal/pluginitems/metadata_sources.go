package pluginitems

import (
	"context"
	"encoding/json"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type MetadataSourceKey struct {
	Ref  core.ItemRef
	Part *int
}

// MetadataSources returns the saved winner, or the sole remaining candidate,
// for each requested item or part. Resolution TTLs do not expire file facts.
func (s *Service) MetadataSources(ctx context.Context, keys map[core.RatingKey]MetadataSourceKey) (map[core.RatingKey]core.PlayableSource, error) {
	out := make(map[core.RatingKey]core.PlayableSource)
	if len(keys) == 0 {
		return out, nil
	}
	byRef := make(map[core.ItemRef][]core.RatingKey)
	var refs []core.ItemRef
	for key, request := range keys {
		ref := core.ItemRef(resolutionStorageKey(request.Ref, request.Part))
		if _, seen := byRef[ref]; !seen {
			refs = append(refs, ref)
		}
		byRef[ref] = append(byRef[ref], key)
	}
	set, arg := memberRefSource(store.DialectOf(s.db) == store.Postgres, refs)
	rows, err := s.db.QueryContext(ctx, `SELECT item_ref, pattern, source, candidates FROM plugin_resolutions WHERE negative = 0 AND item_ref IN (`+set+`)`, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := s.now().Unix()
	for rows.Next() {
		var ref core.ItemRef
		var pattern, winner, candidates string
		if err := rows.Scan(&ref, &pattern, &winner, &candidates); err != nil {
			return nil, err
		}
		var source core.PlayableSource
		if pattern == "" || winner == "{}" || json.Unmarshal([]byte(winner), &source) != nil || source.ExpiresAt > 0 && now >= source.ExpiresAt {
			var pool []core.PlayableSource
			if json.Unmarshal([]byte(candidates), &pool) != nil {
				continue
			}
			var active int
			for _, candidate := range pool {
				if candidate.ExpiresAt == 0 || now < candidate.ExpiresAt {
					source = candidate
					active++
				}
			}
			if active != 1 {
				continue
			}
		}
		for _, key := range byRef[ref] {
			out[key] = source
		}
	}
	return out, rows.Err()
}
