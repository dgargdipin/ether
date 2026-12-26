package catalog

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// StoredSeasonEpisodeCount reads the requested season's catalogue size without
// asking a metadata provider or loading the show's episode details.
func (c *Catalog) StoredSeasonEpisodeCount(ctx context.Context, t *core.Title) (int, error) {
	show := t.EpisodeShowKey()
	if show == 0 {
		return 0, nil
	}
	order := t.EpisodeOrder.Normalized()
	var count int
	err := c.db.QueryRowContext(ctx, `
SELECT COALESCE(
  (SELECT episode_count FROM catalog_order_seasons
   WHERE show_key=? AND provider=? AND order_kind=? AND season=? AND episode_count>0),
  (SELECT MAX(child_count) FROM catalog_titles
   WHERE show_key=? AND season=? AND type='season' AND child_count>0 AND ?<>0),
  (SELECT COUNT(*) FROM catalog_titles
   WHERE show_key=? AND season=? AND type='episode' AND ?<>0)
)`, show, order.Source, order.Kind, t.Season,
		show, t.Season, order == tmdbAired,
		show, t.Season, order == tmdbAired).Scan(&count)
	return count, err
}
