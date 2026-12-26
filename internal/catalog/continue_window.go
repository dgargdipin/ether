package catalog

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// ContinueAnchorShows reads only the stored parent used by the successor
// walk. A missing row leaves the caller on its full-window fallback.
func (c *Catalog) ContinueAnchorShows(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]core.RatingKey, error) {
	query := keyedTitleRows(c.db, "t.key,t.show_key", "", "t.type='episode'")
	rows, err := store.QueryRead(ctx, store.CatalogueReader(ctx, c.db), query, ratingKeyJSON(keys))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	shows := make(map[core.RatingKey]core.RatingKey, len(keys))
	for rows.Next() {
		var episode, show core.RatingKey
		if err := rows.Scan(&episode, &show); err != nil {
			return nil, err
		}
		shows[episode] = show
	}
	return shows, rows.Err()
}
