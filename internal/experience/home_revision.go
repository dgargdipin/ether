package experience

import (
	"context"
	"database/sql"
	"strconv"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// HomeRevision is the frontend host contract type.
type HomeRevision = frontend.HomeRevision

const watchRevisionSQL = `COALESCE((SELECT committed FROM state_watch_listing WHERE user_id=?),0)`
const watchlistRevisionSQL = `COALESCE((SELECT generation FROM watchlist_items_revision WHERE user_id=?),0)`

type WatchlistRevision struct {
	Generation, Revision, Count int64
}

func ReadWatchlistRevision(ctx context.Context, db *sql.DB, id int64) (WatchlistRevision, error) {
	var rev WatchlistRevision
	err := db.QueryRowContext(ctx, `SELECT `+watchlistRevisionSQL+`,
COALESCE((SELECT revision FROM watchlist_revisions WHERE user_id=?),0),
COALESCE((SELECT item_count FROM watchlist_revisions WHERE user_id=?),0)`, id, id, id).
		Scan(&rev.Generation, &rev.Revision, &rev.Count)
	return rev, err
}

type WatchRevision struct {
	Persisted int64
	Pending   uint64
}

func ReadWatchRevision(ctx context.Context, db *sql.DB, id int64, pending uint64) (WatchRevision, error) {
	rev := WatchRevision{Pending: pending}
	err := db.QueryRowContext(ctx, `SELECT `+watchRevisionSQL, id).Scan(&rev.Persisted)
	return rev, err
}

// ViewerRevision holds all the viewer-level inputs to Home and row visits.
// Membership is shared by both keys. Committed playheads only refresh cards.
type ViewerRevision struct {
	Watch      WatchRevision
	Membership ViewerMembershipRevision
	Policy     int64
}

type ViewerMembershipRevision struct {
	Watch, Hidden, Playlists, Watchlist, Favorites, Exclusions, Rules int64
	PendingWatch                                                      uint64
}

func ReadViewerRevision(ctx context.Context, db *sql.DB, id int64, pending uint64) (ViewerRevision, error) {
	rev := ViewerRevision{Watch: WatchRevision{Pending: pending}}
	m := &rev.Membership
	m.PendingWatch = pending
	err := db.QueryRowContext(ctx, `SELECT
`+watchRevisionSQL+`,
COALESCE((SELECT membership FROM state_watch_listing WHERE user_id=?),0),
COALESCE((SELECT generation FROM state_continue_hidden_revision WHERE user_id=?),0),
COALESCE((SELECT generation FROM state_playlists_revision WHERE user_id=?),0),
`+watchlistRevisionSQL+`,
COALESCE((SELECT updated_at FROM favorites_mirror WHERE viewer_id=?),0),
COALESCE((SELECT revision FROM notinterested_revisions WHERE viewer_id=?),0),
COALESCE((SELECT revision FROM catalog_viewer_rules WHERE viewer_id=?),0),
COALESCE((SELECT generation FROM viewer_policy_epoch WHERE id=1),0)`, id, id, id, id, id, id, id, id).
		Scan(&rev.Watch.Persisted, &m.Watch, &m.Hidden, &m.Playlists, &m.Watchlist, &m.Favorites, &m.Exclusions, &m.Rules, &rev.Policy)
	return rev, err
}

func ReadHomeRevision(ctx context.Context, db *sql.DB, user *core.User) (HomeRevision, error) {
	if db == nil || user == nil {
		return HomeRevision{}, sql.ErrNoRows
	}
	rev, err := ReadViewerRevision(ctx, db, user.ID, 0)
	if err != nil {
		return HomeRevision{}, err
	}
	return rev.Home(), nil
}

func (r ViewerRevision) Home() HomeRevision {
	m := r.Membership
	b := make([]byte, 0, 112)
	for _, n := range []int64{m.Watch, m.Hidden, m.Playlists, m.Watchlist, m.Favorites, m.Exclusions, m.Rules} {
		b = strconv.AppendInt(b, n, 36)
		b = append(b, '.')
	}
	listing := string(strconv.AppendUint(b, m.PendingWatch, 36))
	return HomeRevision{Viewer: listing + "." + strconv.FormatInt(r.Watch.Persisted, 36), Listing: listing, Policy: r.Policy}
}
