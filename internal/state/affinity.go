package state

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Search affinity reads watch state by title across viewers, which the
// (user_id, rating_key) primary key cannot serve. It is its own component:
// state/5 is deliberately left unused (see upgrade_test.go).
func init() {
	store.RegisterAfter("state_search", "state")
	store.Register("state_search", 1, `CREATE INDEX state_watch_key ON state_watch(rating_key)`)
}

// Familiar reports userID's history with each of keys (movies and shows):
// core.AffinityViewer when they watched, started or rated it,
// core.AffinityServer when only someone else on this server did (a PMS
// library holds what its household watches), absent otherwise. A show
// counts through any of its episodes. Every probe is an index seek that
// stops at its first row, so the cost is the number of keys, never the
// size of anyone's history.
func (s *State) Familiar(ctx context.Context, userID int64, keys []core.RatingKey) (map[core.RatingKey]int, error) {
	out := map[core.RatingKey]int{}
	if len(keys) == 0 {
		return out, nil
	}
	const touched = `(view_count>0 OR view_offset_ns>0 OR user_rating>0)`
	const affinitySQL = `
SELECT wanted.key, CASE WHEN wanted.series=0 THEN CASE
 WHEN EXISTS (SELECT 1 FROM state_watch WHERE user_id=? AND rating_key=wanted.key AND ` + touched + `) THEN 2
 WHEN EXISTS (SELECT 1 FROM state_watch WHERE rating_key=wanted.key AND ` + touched + `) THEN 1 ELSE 0 END
 ELSE CASE
 WHEN EXISTS (SELECT 1 FROM state_watch WHERE user_id=? AND rating_key>=wanted.lo AND rating_key<wanted.hi AND ` + touched + `
   UNION ALL SELECT 1 FROM catalog_allocated_child a JOIN state_watch w ON w.rating_key=a.key
   WHERE a.show_key=wanted.key AND a.kind=4 AND w.user_id=? AND ` + touched + `) THEN 2
 WHEN EXISTS (SELECT 1 FROM state_watch WHERE rating_key>=wanted.lo AND rating_key<wanted.hi AND ` + touched + `
   UNION ALL SELECT 1 FROM catalog_allocated_child a JOIN state_watch w ON w.rating_key=a.key
   WHERE a.show_key=wanted.key AND a.kind=4 AND ` + touched + `) THEN 1 ELSE 0 END END
FROM wanted`
	for chunk := range store.Chunks(keys, 100) {
		values := make([]string, 0, len(chunk))
		args := make([]any, 0, 4*len(chunk)+3)
		var packed [][4]int64
		for _, k := range chunk {
			show := 0
			var lo, hi core.RatingKey
			switch k.Kind() {
			case core.KindMovie:
			case core.KindShow:
				show = 1
				if !k.Allocated() {
					lo, hi = core.EpisodeKey(k.TMDB(), 0, 0), core.EpisodeKey(k.TMDB()+1, 0, 0)
				}
			default:
				continue
			}
			values = append(values, "(CAST(? AS BIGINT), CAST(? AS BIGINT), CAST(? AS BIGINT), CAST(? AS INTEGER))")
			args = append(args, int64(k), int64(lo), int64(hi), show)
			packed = append(packed, [4]int64{int64(k), int64(lo), int64(hi), int64(show)})
		}
		if len(values) == 0 {
			continue
		}
		// Keep the probes in one query plan. Repeating the entire CASE and
		// correlated subqueries per title made statement compilation dominate.
		query := "WITH wanted(key, lo, hi, series) AS (VALUES " + strings.Join(values, ",") + ")"
		// SQLite can read the bounded key window from one JSON parameter.
		// Keep one cached plan across window sizes instead of compiling a
		// different VALUES statement for every candidate count. JSON integer
		// values retain the full signed rating key precision. Materializing
		// extracts each field once rather than inside every correlated probe.
		if store.DialectOf(s.db) == store.SQLite {
			raw, err := json.Marshal(packed)
			if err != nil {
				return nil, err
			}
			query = `WITH wanted(key, lo, hi, series) AS MATERIALIZED (
                SELECT json_extract(value, '$[0]'), json_extract(value, '$[1]'),
                       json_extract(value, '$[2]'), json_extract(value, '$[3]')
                FROM json_each(?))`
			args = []any{string(raw)}
		}
		// Ordinary matches need no affinity entry. Compute the indexed
		// probes once and only send known titles back to the caller.
		query += ", ranked(key, affinity) AS MATERIALIZED (" + affinitySQL + ") SELECT key, affinity FROM ranked WHERE affinity > 0"
		args = append(args, userID, userID, userID)
		rows, err := s.db.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var k int64
			var level int
			if err := rows.Scan(&k, &level); err != nil {
				rows.Close()
				return nil, err
			}
			out[core.RatingKey(k)] = level
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
