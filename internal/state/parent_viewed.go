package state

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// viewingParentRange and parentViewedStampSQL recover a parent's display
// timestamp when imported leaf state did not cascade. getMany batches the
// indexed leaf ranges so a browse page does not issue a separate SQL
// statement for every unwatched show or season.
func viewingParentRange(k core.RatingKey) (lo, hi core.RatingKey) {
	if !k.Allocated() {
		lo, hi = core.EpisodeKey(k.TMDB(), 0, 0), core.EpisodeKey(k.TMDB()+1, 0, 0)
		if k.Kind() == core.KindSeason {
			lo, hi = core.EpisodeKey(k.TMDB(), k.Season(), 0), core.EpisodeKey(k.TMDB(), k.Season()+1, 0)
		}
	}
	return lo, hi
}

const parentViewedStampSQL = `COALESCE((
 SELECT MAX(stamp) FROM (
  SELECT MAX(last_viewed_at) AS stamp FROM state_watch WHERE user_id=viewer.id AND rating_key>=parents.lo AND rating_key<parents.hi
  UNION ALL
  SELECT MAX(w.last_viewed_at) FROM catalog_allocated_child a JOIN state_watch w ON w.rating_key=a.key AND w.user_id=viewer.id
  WHERE a.kind=4 AND (a.show_key=parents.key OR a.parent_key=parents.key)
 ) AS touches
),0)`

func init() {
	store.RegisterAfter("state_watch_activity", "state")
	store.Register("state_watch_activity", 1, `CREATE INDEX state_watch_activity_title ON state_watch(rating_key) WHERE view_count>0 OR view_offset_ns>0;`)
}

// HasViewingActivity reports whether any viewer has watched or started either title.
func (s *State) HasViewingActivity(ctx context.Context, key, parent core.RatingKey) bool {
	var found bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM state_watch WHERE rating_key IN (?,?) AND (view_count>0 OR view_offset_ns>0))`, key, parent).Scan(&found)
	return err == nil && found
}
