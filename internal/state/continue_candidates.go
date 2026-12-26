package state

import (
	"context"
	"encoding/json"
	"sort"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type seriesCandidate struct {
	core.HistoryEntry
	show core.RatingKey
}

func (s *State) readSeriesCandidates(ctx context.Context, query string, args []any) ([]seriesCandidate, error) {
	query, err := ContinueTables(ctx, s.db, query)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []seriesCandidate
	for rows.Next() {
		var show core.RatingKey
		h, err := scanHistory(rows, &show)
		if err != nil {
			return nil, err
		}
		if show.Kind() != core.KindShow {
			show = 0
		}
		out = append(out, seriesCandidate{h, show})
	}
	return out, rows.Err()
}

// ContinueEpisodeAnchors returns the most recent watched episode per show.
// Episode state also covers manual marks that intentionally omit TV history.
func (s *State) ContinueEpisodeAnchors(ctx context.Context, uid int64, limit int) ([]core.HistoryEntry, error) {
	if uid <= 0 {
		return nil, nil
	}
	limit = min(max(limit, 1), 200)
	var pending map[core.RatingKey]pendingWrite
	var keys []core.RatingKey
	if s.pending != nil {
		pending = s.pending.snapshot(uid, s.pending.userKeys(uid))
		for key := range pending {
			if key.Kind() == core.KindEpisode {
				keys = append(keys, key)
			}
		}
	}
	source := "SELECT user_id,source_id AS rating_key,stamp,series FROM state_continue_watch_leaders WHERE user_id=?"
	args := []any{uid}
	if len(keys) > 0 {
		values := "SELECT value FROM json_each(?)"
		if store.DialectOf(s.db) == store.Postgres {
			values = "SELECT CAST(value AS BIGINT) FROM json_array_elements_text(CAST(? AS JSON))"
		}
		encoded, _ := json.Marshal(keys)
		source = `WITH pending(key) AS (` + values + `), changed AS (
 SELECT l.user_id,l.series FROM pending p
 JOIN state_continue_watch_candidates c ON c.user_id=? AND c.source_id=p.key
 JOIN state_continue_watch_leaders l ON l.user_id=c.user_id AND l.series=c.series AND l.source_id=p.key
), replacements AS (
 SELECT g.user_id,(SELECT c.source_id FROM state_continue_watch_candidates c
 WHERE c.user_id=g.user_id AND c.series=g.series AND c.source_id NOT IN (SELECT key FROM pending)
 ORDER BY c.stamp DESC,c.source_id DESC LIMIT 1) AS source_id FROM changed g
), durable AS (
 SELECT user_id,rating_key,stamp,series FROM state_continue_watch_leaders
 WHERE user_id=? AND source_id NOT IN (SELECT key FROM pending)
 ORDER BY stamp DESC,source_id DESC LIMIT ?
)
SELECT user_id,rating_key,stamp,series FROM durable
UNION ALL
SELECT c.user_id,c.rating_key,c.stamp,c.series FROM replacements r
 JOIN state_continue_watch_candidates c ON c.user_id=r.user_id AND c.source_id=r.source_id`
		args = []any{string(encoded), uid, uid, limit}
	}
	query := `SELECT 0,user_id,rating_key,stamp,1,0,0,'',series FROM (` + source + `) anchors
 ORDER BY stamp DESC,rating_key DESC LIMIT ?`
	candidates, err := s.readSeriesCandidates(ctx, query, append(args, limit))
	if err != nil {
		return nil, err
	}
	if len(keys) > 0 {
		statuses, err := s.getMany(ctx, uid, keys, pending)
		if err != nil {
			return nil, err
		}
		parents, err := s.resolveAncestry(ctx, keys)
		if err != nil {
			return nil, err
		}
		for _, key := range keys {
			ws := statuses[key]
			if ws.ViewCount > 0 {
				show := parents[key].ShowKey
				if show == 0 {
					show = key.Parent().Parent()
				}
				candidates = append(candidates, seriesCandidate{
					core.HistoryEntry{UserID: uid, Key: key, ViewedAt: ws.LastViewedAt, Completed: true}, show,
				})
			}
		}
		sort.Slice(candidates, func(i, j int) bool {
			a, b := candidates[i], candidates[j]
			if !a.ViewedAt.Equal(b.ViewedAt) {
				return a.ViewedAt.After(b.ViewedAt)
			}
			return a.Key > b.Key
		})
	}
	out := make([]core.HistoryEntry, 0, limit)
	seen := make(map[core.RatingKey]bool, limit)
	for _, candidate := range candidates {
		identity := candidate.show
		if identity == 0 {
			identity = candidate.Key
		}
		if seen[identity] {
			continue
		}
		seen[identity] = true
		if candidate.show != 0 {
			candidate.Snapshot = &core.Title{ShowKey: candidate.show}
		}
		out = append(out, candidate.HistoryEntry)
		if len(out) == limit {
			break
		}
	}
	return out, nil
}
