package state

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const continueSeriesIndex = `CREATE INDEX state_history_continue_series ON state_history(user_id,completed,rating_key,viewed_at DESC,id DESC);`

var allocatedContinueSeriesWhere = fmt.Sprintf("completed=1 AND rating_key>%d AND rating_key<%d",
	core.AllocatedEpisodeBase, core.AllocatedEpisodeBase+core.AllocatedKeyMaxSeq)

func init() {
	store.Register("state", 11, continueSeriesIndex)
	store.Register("state", 16, `CREATE INDEX IF NOT EXISTS state_history_continue_allocated
		ON state_history(user_id,viewed_at DESC,id DESC) WHERE `+allocatedContinueSeriesWhere+`;`)
}

// Rank only this viewer's completed episodes using the covering viewer-first
// index. Limit before loading snapshots, then fetch each selected row by its
// primary key rather than scanning history a second time. Both databases use
// integer division for series identity and support these window/CTE clauses.
const continueSeriesQuery = `WITH ranked AS (
 SELECT id, viewed_at, ROW_NUMBER() OVER (
 PARTITION BY rating_key/10000000 ORDER BY viewed_at DESC,id DESC) AS position
 FROM state_history WHERE user_id=? AND completed=1 AND rating_key>=? AND rating_key<?
 ), selected AS (
 SELECT id FROM ranked WHERE position=1 ORDER BY viewed_at DESC,id DESC LIMIT ?
 ) SELECT h.id,h.user_id,h.rating_key,h.viewed_at,h.completed,h.view_type,h.device_id,h.snapshot
 FROM selected JOIN state_history h ON h.id=selected.id
 ORDER BY h.viewed_at DESC,h.id DESC`

// SQLite can group timestamps more cheaply than it can sort and number
// every episode. Find the oldest timestamp in the requested page first.
// Keep all series tied there, then use the same covering index to break
// ties by greatest id within each series at its latest timestamp. Packed
// episode keys occupy a complete 10,000,000-key range per series.
// If all views of a series share a timestamp (including a single view),
// the greatest id already wins. Avoid a lookup per show on tied imports.
const continueSeriesSQLite = store.SQLiteOnly + `WITH latest AS (
 SELECT rating_key/10000000 AS series, MAX(viewed_at) AS viewed_at,
        CASE WHEN MIN(viewed_at)=MAX(viewed_at) THEN MAX(id) END AS single_time_id
 FROM state_history WHERE user_id=? AND completed=1 AND rating_key>=? AND rating_key<?
 GROUP BY rating_key/10000000
), selected AS (
 SELECT COALESCE(single_time_id, (SELECT MAX(e.id) FROM state_history e INDEXED BY state_history_continue_series
         WHERE e.user_id=?1 AND e.completed=1
           AND e.rating_key>=latest.series*10000000 AND e.rating_key<(latest.series+1)*10000000
           AND e.viewed_at=latest.viewed_at)) AS id
 FROM latest
 WHERE viewed_at >= (SELECT MIN(viewed_at) FROM (
   SELECT viewed_at FROM latest ORDER BY viewed_at DESC LIMIT ?4
 ))
 ORDER BY viewed_at DESC,id DESC LIMIT ?4
) SELECT h.id,h.user_id,h.rating_key,h.viewed_at,h.completed,h.view_type,h.device_id,h.snapshot
 FROM selected JOIN state_history h ON h.id=selected.id
 ORDER BY h.viewed_at DESC,h.id DESC`

func (s *State) continueSeriesQuery() string {
	if store.DialectOf(s.db) == store.SQLite {
		return continueSeriesSQLite
	}
	return continueSeriesQuery
}

// The durable index groups catalog and snapshot ancestry. Older allocated
// entries can still need the configured resolver. Fill the page after merging
// those aliases, using the recency index for both the first and later batches.
func (s *State) continueHistoryLeaders(ctx context.Context, uid int64, limit int) ([]seriesCandidate, error) {
	const query = `WITH selected AS (
 SELECT source_id,series,stamp FROM state_continue_history_leaders
 WHERE user_id=? ORDER BY stamp DESC,source_id DESC LIMIT ? OFFSET ?
)
SELECT h.id,h.user_id,h.rating_key,h.viewed_at,h.completed,h.view_type,h.device_id,h.snapshot,selected.series
FROM selected JOIN state_history h ON h.id=selected.source_id ORDER BY selected.stamp DESC,selected.source_id DESC`
	out := make([]seriesCandidate, 0, limit)
	seen := make(map[core.RatingKey]bool, limit)
	for offset := 0; len(out) < limit; {
		size := limit - len(out)
		batch, err := s.readSeriesCandidates(ctx, query, []any{uid, size, offset})
		if err != nil {
			return nil, err
		}
		var unknown []core.RatingKey
		for _, candidate := range batch {
			if candidate.show == 0 && candidate.Key.Allocated() {
				unknown = append(unknown, candidate.Key)
			}
		}
		parents, err := s.resolveAncestry(ctx, unknown)
		if err != nil {
			return nil, err
		}
		for _, candidate := range batch {
			if candidate.show == 0 {
				candidate.show = parents[candidate.Key].ShowKey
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
		if len(batch) < size {
			break
		}
		offset += len(batch)
	}
	return out, nil
}

// ContinueSeriesHistory returns the latest completed episode per series,
// newest first, without an age cutoff. Reduce before limiting so repeated
// episodes and movies cannot evict another series from the candidate list.
func (s *State) ContinueSeriesHistory(ctx context.Context, uid int64, limit int) ([]core.HistoryEntry, error) {
	if uid <= 0 {
		return nil, nil
	}
	// Capture the pending writes before reading history: an entry that
	// drains during this read is already represented by the durable state.
	var pending map[core.RatingKey]pendingWrite
	if s.pending != nil {
		pending = s.pending.snapshot(uid, s.pending.userKeys(uid))
	}
	limit = min(max(limit, 1), 200)
	candidates, err := s.continueHistoryLeaders(ctx, uid, limit)
	if err != nil {
		return nil, err
	}
	out := make([]core.HistoryEntry, 0, len(candidates))
	for _, candidate := range candidates {
		out = append(out, candidate.HistoryEntry)
	}

	var keys []core.RatingKey
	for key, write := range pending {
		if key.Kind() == core.KindEpisode && (write.kind == "scrobble" || (write.kind == "progress" && write.progress.state != "progress")) {
			keys = append(keys, key)
		}
	}
	var statuses map[core.RatingKey]core.WatchStatus
	if len(keys) > 0 {
		statuses, err = s.GetMany(ctx, uid, keys)
		if err != nil {
			return nil, err
		}
	}
	for _, key := range keys {
		write := pending[key]
		ws := statuses[key]
		progress := write.progress
		completes := write.kind == "scrobble" || progress.completes()
		if !completes && !strings.HasPrefix(progress.state, "explicit-") && ws.Duration > 0 {
			// Timelines can omit duration and reuse the last reported value.
			completes = float64(progress.offset) >= WatchedThreshold*float64(ws.Duration)
		}
		if completes && ws.ViewCount > 0 && ws.ViewOffset == 0 && ws.LastViewedAt.Equal(progress.at) {
			out = append(out, core.HistoryEntry{UserID: uid, Key: key, ViewedAt: progress.at, Completed: true})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].ViewedAt.Equal(out[j].ViewedAt) {
			return out[i].ViewedAt.After(out[j].ViewedAt)
		}
		if out[i].ID == 0 && out[j].ID == 0 {
			return pending[out[i].Key].seq > pending[out[j].Key].seq
		}
		if out[i].ID == 0 || out[j].ID == 0 {
			return out[i].ID == 0
		}
		return out[i].ID > out[j].ID
	})
	parents := make(map[core.RatingKey]core.RatingKey, len(candidates))
	for _, candidate := range candidates {
		parents[candidate.Key] = candidate.show
	}
	for chunk := range store.Chunks(keys, 64) {
		ancestry, err := s.resolveAncestry(ctx, chunk)
		if err != nil {
			return nil, err
		}
		for key, parent := range ancestry {
			if parent.ShowKey != 0 {
				parents[key] = parent.ShowKey
			}
		}
	}
	seen := make(map[core.RatingKey]bool, len(out))
	distinct := out[:0]
	for _, entry := range out {
		show := parents[entry.Key]
		if show == 0 {
			show = entry.Key.Parent().Parent()
		}
		if show == 0 && entry.Snapshot != nil {
			show = entry.Snapshot.ShowKey
		}
		if show == 0 {
			// Unlabeled allocated entries are resolved in the bounded title
			// batch by the caller. Keep each distinct identity for that read.
			show = entry.Key
		}
		if seen[show] {
			continue
		}
		seen[show] = true
		distinct = append(distinct, entry)
		if len(distinct) == limit {
			break
		}
	}
	return distinct, nil
}
