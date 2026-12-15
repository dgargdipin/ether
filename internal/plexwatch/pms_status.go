package plexwatch

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

var heldKeyKind = store.RatingKeyKindSQL("h.rating_key")

const heldShowKey = "COALESCE(a.show_key,h.show_key)"
const heldWithAncestry = "plexwatch_pms_held h LEFT JOIN catalog_allocated_child a ON a.key=h.rating_key"

// airedShowCatalog reads a show's aired episode list from the local catalogue
// mirror with indexed queries only, never the network.
type airedShowCatalog interface {
	AiredShowEpisodes(ctx context.Context, shows []core.RatingKey) (map[core.RatingKey][]core.RatingKey, error)
}

// stepAsideStatus reports one server's step-aside state using indexed counts
// over plexwatch_pms_held and the per-server sync columns, never a scan of the
// catalogue and never a network call.
//
// State is derived from the sync columns the step-aside pass already writes:
//   - failed   — the last pass left a problem recorded for this server.
//   - matching — the last pass matched some titles and a short catch-up run is
//     already scheduled (a large library still converging).
//   - complete — a pass has completed and nothing is outstanding.
//   - never    — no pass has run yet.
func (s *Servers) stepAsideStatus(ctx context.Context, serverID int64) (PMSStepAsideStatus, error) {
	var st PMSStepAsideStatus
	var syncedAt int64
	var failures, capped int
	var problem string
	if err := s.db.QueryRowContext(ctx, `SELECT held_synced_at,held_capped,held_failures,problem
		FROM plexwatch_pms WHERE id=?`, serverID).
		Scan(&syncedAt, &capped, &failures, &problem); err != nil {
		return st, err
	}
	st.LastSynced = syncedAt
	st.LastScan = syncedAt
	st.Problem = problem
	st.State = stepAsideStateFrom(syncedAt, capped != 0, failures, problem)

	// Indexed counts by rating-key kind: movies, episodes, and the distinct
	// shows the server holds episodes of.
	var movies, episodes, shows int64
	if err := s.db.QueryRowContext(ctx, `SELECT
		COALESCE(SUM(CASE WHEN `+heldKeyKind+`=1 THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN `+heldKeyKind+`=4 THEN 1 ELSE 0 END),0),
		COUNT(DISTINCT CASE WHEN `+heldKeyKind+`=4 THEN `+heldShowKey+` END)
		FROM `+heldWithAncestry+` WHERE h.server_id=?`, serverID).
		Scan(&movies, &episodes, &shows); err != nil {
		return st, err
	}
	st.Movies = int(movies)
	st.Episodes = int(episodes)

	// Count unmatched titles recorded for this server, the same indexed count
	// the per-account rows use.
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM plexwatch_pms_unmatched WHERE server_id=?`, serverID).Scan(&st.Unmatched)

	// Split held shows into fully held (every aired regular episode is on the
	// server) and partial, bounded to the shows this server holds.
	if shows > 0 {
		full, partial, err := s.classifyHeldShows(ctx, serverID)
		if err != nil {
			return st, err
		}
		st.ShowsFull = full
		st.ShowsPartial = partial
	}
	return st, nil
}

// stepAsideStateFrom reports the last scan outcome.
func stepAsideStateFrom(syncedAt int64, capped bool, failures int, problem string) string {
	switch {
	case problem != "" || failures > 0:
		return StepAsideStateFailed
	case capped:
		return StepAsideStateMatching
	case syncedAt == 0:
		return StepAsideStateNever
	default:
		return StepAsideStateComplete
	}
}

// classifyHeldShows counts fully held shows (every aired regular episode on the
// server) versus partial ones, using only the shows the server holds episodes
// of. The aired list comes from the indexed catalogue mirror, never the network.
func (s *Servers) classifyHeldShows(ctx context.Context, serverID int64) (full, partial int, err error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT `+heldShowKey+` FROM `+heldWithAncestry+`
		WHERE h.server_id=? AND `+heldKeyKind+`=4 AND `+heldShowKey+`<>0`, serverID)
	if err != nil {
		return 0, 0, err
	}
	var shows []core.RatingKey
	for rows.Next() {
		var sk int64
		if err := rows.Scan(&sk); err != nil {
			rows.Close()
			return 0, 0, err
		}
		shows = append(shows, core.RatingKey(sk))
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}
	aired, err := s.regularAiredEpisodes(ctx, shows)
	if err != nil {
		return 0, 0, err
	}
	heldByShow, err := s.heldEpisodesByShow(ctx, serverID)
	if err != nil {
		return 0, 0, err
	}
	for _, sk := range shows {
		total := len(aired[sk])
		if total == 0 {
			// No local aired episode list yet: cannot judge, count as partial.
			partial++
			continue
		}
		held := heldByShow[sk]
		regHeld := 0
		for _, ep := range aired[sk] {
			if _, ok := held[ep.key]; ok {
				regHeld++
			}
		}
		if regHeld >= total {
			full++
		} else {
			partial++
		}
	}
	return full, partial, nil
}

// heldEpisodesByShow returns the set of held episode keys per show for a server.
func (s *Servers) heldEpisodesByShow(ctx context.Context, serverID int64) (map[core.RatingKey]map[core.RatingKey]struct{}, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT h.rating_key,`+heldShowKey+` FROM `+heldWithAncestry+`
		WHERE h.server_id=? AND `+heldKeyKind+`=4`, serverID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[core.RatingKey]map[core.RatingKey]struct{}{}
	for rows.Next() {
		var key, sk core.RatingKey
		if err := rows.Scan(&key, &sk); err != nil {
			return nil, err
		}
		set := out[sk]
		if set == nil {
			set = map[core.RatingKey]struct{}{}
			out[sk] = set
		}
		set[key] = struct{}{}
	}
	return out, rows.Err()
}
