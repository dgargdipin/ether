package state

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// ContinueSuccessorsBefore checks for watch state that could lift an unvisited
// successor to the page boundary. InProgress alone can't prove this: a cleared
// or below-threshold position can still have a recent viewing timestamp.
func (s *State) ContinueSuccessorsBefore(ctx context.Context, uid int64, cutoff time.Time, accounted []core.RatingKey) (bool, error) {
	stamp := cutoff.UnixNano()
	if stamp <= 0 || (s.pending != nil && len(s.pending.userKeys(uid)) != 0) {
		return false, nil
	}
	source, arg := store.IntegerKeyRows(store.DialectOf(s.db), accounted)
	const query = `SELECT EXISTS (
		SELECT 1 FROM state_watch
		WHERE user_id=? AND last_viewed_at>0 AND last_viewed_at>=?
		  AND ((rating_key>=? AND rating_key<?) OR (rating_key>? AND rating_key<?))
		  AND (view_count<=0 OR view_offset_ns>0)
		  AND rating_key NOT IN (`
	var newer bool
	err := store.WorkDB(ctx, s.db).QueryRowContext(ctx, query+source+"))",
		uid, stamp, core.EpisodeKey(0, 0, 0), core.CollectionKey(0),
		core.AllocatedEpisodeBase, core.AllocatedEpisodeBase+core.AllocatedKeyMaxSeq, arg).Scan(&newer)
	return !newer && (s.pending == nil || len(s.pending.userKeys(uid)) == 0), err
}
