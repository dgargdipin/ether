package state

import (
	"context"
	"encoding/json"
	"sort"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const continueCandidateWindow = 64

var allocatedHistoryCandidates = `WITH ranked AS (
 SELECT h.id, h.viewed_at, a.show_key, ROW_NUMBER() OVER (
  PARTITION BY COALESCE(NULLIF(a.show_key,0),h.rating_key) ORDER BY h.viewed_at DESC,h.id DESC
 ) AS position
 FROM state_history h LEFT JOIN catalog_allocated_child a ON a.key=h.rating_key
 WHERE h.user_id=? AND h.` + allocatedContinueSeriesWhere + `
), selected AS (
 SELECT id,show_key FROM ranked WHERE position=1 ORDER BY viewed_at DESC,id DESC LIMIT ? OFFSET ?
)
SELECT h.id,h.user_id,h.rating_key,h.viewed_at,h.completed,h.view_type,h.device_id,h.snapshot,COALESCE(selected.show_key,0)
FROM selected JOIN state_history h ON h.id=selected.id ORDER BY h.viewed_at DESC,h.id DESC`

type seriesCandidate struct {
	core.HistoryEntry
	show core.RatingKey
}

func (s *State) readSeriesCandidates(ctx context.Context, query string, args []any, limit int) ([]seriesCandidate, error) {
	var out []seriesCandidate
	seen := make(map[core.RatingKey]bool)
	for offset := 0; len(out) < limit; {
		window := min(continueCandidateWindow, limit-len(out))
		rows, err := s.db.QueryContext(ctx, query, append(args, window, offset)...)
		if err != nil {
			return nil, err
		}
		var batch []seriesCandidate
		var unknown []core.RatingKey
		for rows.Next() {
			var show core.RatingKey
			h, err := scanHistory(rows, &show)
			if err != nil {
				rows.Close()
				return nil, err
			}
			if show == 0 {
				unknown = append(unknown, h.Key)
			}
			batch = append(batch, seriesCandidate{h, show})
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		parents, err := s.resolveAncestry(ctx, unknown)
		if err != nil {
			return nil, err
		}
		for _, candidate := range batch {
			if candidate.show == 0 {
				candidate.show = parents[candidate.Key].ShowKey
			}
			if candidate.show == 0 && candidate.Snapshot != nil {
				candidate.show = candidate.Snapshot.ShowKey
			}
			identity := candidate.show
			if identity == 0 {
				identity = candidate.Key
			}
			if !seen[identity] {
				seen[identity] = true
				out = append(out, candidate)
			}
		}
		if len(batch) < window {
			break
		}
		offset += len(batch)
	}
	return out, nil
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
	show := store.CatalogShowKeySQL("w.rating_key", "NULLIF(a.show_key,0)")
	query := `WITH episodes AS (
 SELECT w.rating_key, w.last_viewed_at, COALESCE(` + show + `,0) AS show_key
 FROM state_watch w LEFT JOIN catalog_allocated_child a ON a.key=w.rating_key
 WHERE w.user_id=? AND w.view_count>0 AND ((w.rating_key>=? AND w.rating_key<?)
  OR (w.rating_key>? AND w.rating_key<?))`
	start := int64(core.EpisodeKey(0, 0, 0))
	args := []any{uid, start, start + 1000000000000000, core.AllocatedEpisodeBase, core.AllocatedEpisodeBase + core.AllocatedKeyMaxSeq}
	if len(keys) > 0 {
		values := "SELECT value FROM json_each(?)"
		if store.DialectOf(s.db) == store.Postgres {
			values = "SELECT CAST(value AS BIGINT) FROM json_array_elements_text(CAST(? AS JSON))"
		}
		encoded, _ := json.Marshal(keys)
		query += " AND w.rating_key NOT IN (" + values + ")"
		args = append(args, string(encoded))
	}
	query += `
), ranked AS (
 SELECT *,ROW_NUMBER() OVER (
  PARTITION BY COALESCE(NULLIF(show_key,0),rating_key) ORDER BY last_viewed_at DESC,rating_key DESC
 ) AS position FROM episodes
)
SELECT 0,CAST(? AS BIGINT),rating_key,last_viewed_at,1,0,0,'',show_key FROM ranked WHERE position=1
ORDER BY last_viewed_at DESC,rating_key DESC LIMIT ? OFFSET ?`
	candidates, err := s.readSeriesCandidates(ctx, query, append(args, uid), limit)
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
