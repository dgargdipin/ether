package favorites

import (
	"context"
	"encoding/json"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// TitleMembership reports which keys are in the viewer's title favourites
// without re-running title policy. Callers must already have established that
// the viewer may see every key (frontend adapters do, through the library's
// visibility filter); it exists because HasTitles' per-title revalidation
// loads every title and costs several queries per key on a list page.
func (s *Service) TitleMembership(ctx context.Context, viewerID int64, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
	out := make(map[core.RatingKey]bool, len(keys))
	if viewerID <= 0 {
		return nil, ErrForbidden
	}
	if len(keys) == 0 {
		return out, nil
	}
	ids := make([]string, len(keys))
	for n, key := range keys {
		ids[n] = key.String()
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	source := "SELECT value FROM json_each(?)"
	if store.DialectOf(s.o.DB) == store.Postgres {
		source = "SELECT value FROM json_array_elements_text(CAST(? AS JSON))"
	}
	rows, err := s.o.DB.QueryContext(ctx, `SELECT subject_id FROM favorites_items
		WHERE viewer_id=? AND kind=? AND subject_id IN (`+source+`)`, viewerID, string(KindTitle), string(raw))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		if key, err := core.ParseRatingKey(id); err == nil {
			out[key] = true
		}
	}
	return out, rows.Err()
}
