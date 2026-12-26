package state

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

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
	cache := core.SearchMemoFrom(ctx)
	if len(keys) == 0 || cache == nil {
		return s.readFamiliar(ctx, userID, keys)
	}
	type affinityMemo struct {
		mu    sync.Mutex
		byKey map[core.RatingKey]int
	}
	id := fmt.Sprintf("state:search-affinity:%p:%d", s, userID)
	memo := cache.LoadOrStore(id, &affinityMemo{byKey: make(map[core.RatingKey]int)}).(*affinityMemo)
	memo.mu.Lock()
	defer memo.mu.Unlock()
	var missing []core.RatingKey
	seen := make(map[core.RatingKey]bool, len(keys))
	for _, key := range keys {
		if _, known := memo.byKey[key]; !known && !seen[key] {
			missing = append(missing, key)
		}
		seen[key] = true
	}
	if len(missing) > 0 {
		found, err := s.readFamiliar(ctx, userID, missing)
		if err != nil {
			return nil, err
		}
		for _, key := range missing {
			memo.byKey[key] = found[key]
		}
	}
	out := make(map[core.RatingKey]int)
	for key := range seen {
		if level := memo.byKey[key]; level != 0 {
			out[key] = level
		}
	}
	return out, nil
}

func (s *State) readFamiliar(ctx context.Context, userID int64, keys []core.RatingKey) (map[core.RatingKey]int, error) {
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
	packed := make([][4]int64, 0, len(keys))
	for _, key := range keys {
		var series int64
		var lo, hi core.RatingKey
		switch key.Kind() {
		case core.KindMovie:
		case core.KindShow:
			series = 1
			if !key.Allocated() {
				lo, hi = core.EpisodeKey(key.TMDB(), 0, 0), core.EpisodeKey(key.TMDB()+1, 0, 0)
			}
		default:
			continue
		}
		packed = append(packed, [4]int64{int64(key), int64(lo), int64(hi), series})
	}
	if len(packed) == 0 {
		return out, nil
	}
	raw, err := json.Marshal(packed)
	if err != nil {
		return nil, err
	}
	// Bind the entire ranking window in one statement. Keep rating keys
	// as integers on both dialects, including allocated child keys.
	source := `SELECT json_extract(value, '$[0]'), json_extract(value, '$[1]'),
			json_extract(value, '$[2]'), json_extract(value, '$[3]') FROM json_each(?)`
	if store.DialectOf(s.db) == store.Postgres {
		source = `SELECT CAST(value->>0 AS BIGINT), CAST(value->>1 AS BIGINT),
			CAST(value->>2 AS BIGINT), CAST(value->>3 AS INTEGER)
			FROM json_array_elements(CAST(? AS JSON))`
	}
	query := "WITH wanted(key, lo, hi, series) AS MATERIALIZED (" + source + ")" +
		", ranked(key, affinity) AS MATERIALIZED (" + affinitySQL + ") SELECT key, affinity FROM ranked WHERE affinity > 0"
	rows, err := s.db.QueryContext(ctx, query, string(raw), userID, userID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		var level int
		if err := rows.Scan(&key, &level); err != nil {
			return nil, err
		}
		out[key] = level
	}
	return out, rows.Err()
}
