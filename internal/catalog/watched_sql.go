package catalog

import (
	"context"
	"strconv"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// watchedShowKeysSQL returns a SELECT yielding a single column `key` of every
// show rating key that userID has fully watched as of nowTS.
//
// The candidate set is driven strictly from userID's own played rows in
// state_watch (indexed by (user_id, rating_key) / state_watch_played), never
// by scanning catalog_titles or walking episodes per show:
//   - A show with aired regular (season > 0) episodes stored in catalog_titles
//     is watched iff every such episode has view_count > 0 for userID and the
//     show has no unhydrated aired regular season (season > 0, child_count > 0,
//     released, with no stored episode rows).
//   - A show with no stored aired regular episodes falls back to its own
//     state_watch row (provided it has no unhydrated aired regular season),
//     preserving unhydrated show marks while keeping all untouched shows
//     unwatched.
//
// Specials (season = 0) and unaired episodes do not keep a show unwatched.
func (c *Catalog) watchedShowKeysSQL(userID int64) (string, []any) {
	const episodes = `SELECT DISTINCT 2000000000000000+(w.rating_key-4000000000000000)/10000000 AS key, 1 AS has_ep ` +
		`FROM state_watch w ` +
		`WHERE w.user_id=? AND w.view_count>0 ` +
		`AND w.rating_key>=4000000000000000 AND w.rating_key<5000000000000000 ` +
		`AND ((w.rating_key-4000000000000000)/10000)%1000>0 `
	const roots = `SELECT w.rating_key AS key, 0 AS has_ep ` +
		`FROM state_watch w ` +
		`WHERE w.user_id=? AND w.view_count>0 ` +
		`AND w.rating_key>=2000000000000000 AND w.rating_key<3000000000000000 `
	return c.watchedShowCandidatesSQL(userID, "", episodes, roots, "w.rating_key", nil)
}

// Watch rows for a listed series can be found by the packed episode key
// range. Drive from the requested keys so a small Latest row does not group
// every episode the viewer has ever played.
func (c *Catalog) watchedListedShowsSQL(userID int64, keys []any) (string, []any) {
	payload := make([]byte, 0, len(keys)*60+2)
	payload = append(payload, '[')
	for i, raw := range keys {
		show := core.RatingKey(raw.(int64))
		first, end := int64(0), int64(0)
		if id := show.TMDB(); !show.Allocated() && id >= 0 && id < 100_000_000 {
			first = int64(core.EpisodeKey(id, 0, 0))
			end = first + 10_000_000
		}
		if i > 0 {
			payload = append(payload, ',')
		}
		payload = strconv.AppendInt(append(payload, '['), int64(show), 10)
		payload = strconv.AppendInt(append(payload, ','), first, 10)
		payload = strconv.AppendInt(append(payload, ','), end, 10)
		payload = append(payload, ']')
	}
	payload = append(payload, ']')
	// One statement shape for every page size, including a short last batch.
	set := `SELECT json_extract(value,'$[0]'),json_extract(value,'$[1]'),json_extract(value,'$[2]') FROM json_each(?)`
	if store.DialectOf(c.db) == store.Postgres {
		set = `SELECT CAST(value->>0 AS BIGINT),CAST(value->>1 AS BIGINT),CAST(value->>2 AS BIGINT) FROM json_array_elements(CAST(? AS JSON))`
	}
	with := "WITH requested(key,first_ep,end_ep) AS (" + set + ") "
	const episodes = `SELECT r.key, 1 AS has_ep FROM requested r WHERE EXISTS (
		SELECT 1 FROM state_watch w
		WHERE w.user_id=? AND w.view_count>0 AND w.rating_key>=r.first_ep AND w.rating_key<r.end_ep
		AND ((w.rating_key-4000000000000000)/10000)%1000>0 LIMIT 1 OFFSET 0
	) `
	const roots = `SELECT r.key, 0 AS has_ep FROM requested r WHERE EXISTS (
		SELECT 1 FROM state_watch w WHERE w.user_id=? AND w.rating_key=r.key AND w.view_count>0 LIMIT 1 OFFSET 0
	) `
	return c.watchedShowCandidatesSQL(userID, with, episodes, roots, "r.key", []any{string(payload)})
}

func (c *Catalog) watchedShowCandidatesSQL(userID int64, with, episodes, roots, rootKey string, args []any) (string, []any) {
	nowTS := c.now().Unix()
	noAired := `AND NOT EXISTS (
		SELECT 1 FROM catalog_titles e
		WHERE e.show_key=` + rootKey + ` AND e.type='episode' AND e.season>0
		AND e.adult=0 AND e.release_known=1 AND e.released_ts<=?
	)`
	const conditions = `WHERE (cand.has_ep=0 OR EXISTS (` +
		`SELECT 1 FROM catalog_titles e ` +
		`WHERE e.show_key=cand.key AND e.type='episode' AND e.season>0 ` +
		`AND e.adult=0 AND e.release_known=1 AND e.released_ts<=?` +
		`)) ` +
		`AND NOT EXISTS (` +
		`SELECT 1 FROM catalog_titles e ` +
		`WHERE e.show_key=cand.key AND e.type='episode' AND e.season>0 ` +
		`AND e.adult=0 AND e.release_known=1 AND e.released_ts<=? ` +
		`AND NOT EXISTS (` +
		`SELECT 1 FROM state_watch w2 ` +
		`WHERE w2.user_id=? AND w2.rating_key=e.key AND w2.view_count>0` +
		`)` +
		`) ` +
		`AND NOT EXISTS (` +
		`SELECT 1 FROM catalog_titles sn ` +
		`WHERE sn.show_key=cand.key AND sn.type='season' AND sn.season>0 ` +
		`AND sn.adult=0 AND sn.child_count>0 AND sn.release_known=1 AND sn.released_ts<=? ` +
		`AND NOT EXISTS (` +
		`SELECT 1 FROM catalog_titles se ` +
		`WHERE se.show_key=cand.key AND se.season=sn.season AND `
	sqlFull := with + "SELECT cand.key FROM (" + episodes + " UNION " + roots + noAired + ") cand " + conditions + airedTypeColumn(c.db) + `='episode'))`
	return sqlFull, append(args, userID, userID, nowTS, nowTS, nowTS, userID, nowTS)
}

// watchedShowRowSQL is the predicate that the series alias is fully watched
// by userID, by the rules of watchedShowKeysSQL, probed for that one row.
// A page that excludes watched series walks its own order and asks this of
// each row it reaches, so it never gathers the viewer's whole history: the
// first probes look up the series' own episode key range and its own watch
// row, and most series fail them at once.
func (c *Catalog) watchedShowRowSQL(alias string, userID int64) (string, []any) {
	nowTS := c.now().Unix()
	key := alias + `.key`
	// Episode keys pack the series' TMDB id; a series outside that range
	// (an allocated key) has none, so its range is empty. CASE keeps the
	// multiplication away from keys it would overflow.
	packed := key + `>=2000000000000000 AND ` + key + `<2000000100000000`
	first := `CASE WHEN ` + packed + ` THEN 4000000000000000+(` + key + `-2000000000000000)*10000000 ELSE 5000000000000000 END`
	end := `CASE WHEN ` + packed + ` THEN 4000000000000000+(` + key + `-1999999999999999)*10000000 ELSE 5000000000000000 END`
	aired := `SELECT 1 FROM catalog_titles e WHERE e.show_key=` + key + ` AND e.type='episode' AND e.season>0
		AND e.adult=0 AND e.release_known=1 AND e.released_ts<=?`
	// OFFSET 0 keeps PostgreSQL from decorrelating the EXISTS probes into
	// hashed sets of aired episodes or watch rows from across the catalog.
	sqlText := `(` + key + `>=2000000000000000 AND ` + key + `<3000000000000000 AND ((EXISTS (
			SELECT 1 FROM state_watch w WHERE w.user_id=? AND w.view_count>0
			AND w.rating_key>=` + first + ` AND w.rating_key<` + end + `
			AND ((w.rating_key-4000000000000000)/10000)%1000>0
			LIMIT 1 OFFSET 0
		) AND EXISTS (` + aired + ` LIMIT 1 OFFSET 0)) OR (EXISTS (
			SELECT 1 FROM state_watch w WHERE w.user_id=? AND w.rating_key=` + key + ` AND w.view_count>0
			LIMIT 1 OFFSET 0
		) AND NOT EXISTS (` + aired + ` LIMIT 1 OFFSET 0)))
		AND NOT EXISTS (` + aired + ` AND NOT EXISTS (
			SELECT 1 FROM state_watch w2 WHERE w2.user_id=? AND w2.rating_key=e.key AND w2.view_count>0
			LIMIT 1 OFFSET 0
		) LIMIT 1 OFFSET 0)
		AND NOT EXISTS (
			SELECT 1 FROM catalog_titles sn WHERE sn.show_key=` + key + ` AND sn.type='season' AND sn.season>0
			AND sn.adult=0 AND sn.child_count>0 AND sn.release_known=1 AND sn.released_ts<=?
			AND NOT EXISTS (SELECT 1 FROM catalog_titles se WHERE se.show_key=` + key + ` AND se.season=sn.season AND ` + airedTypeColumn(c.db) + `='episode')))`
	return sqlText, []any{userID, nowTS, userID, nowTS, nowTS, userID, nowTS}
}

// watchedSeasonKeysSQL returns a SELECT yielding a single column `key` of every
// season rating key that userID has fully watched as of nowTS.
func (c *Catalog) watchedSeasonKeysSQL(userID int64) (string, []any) {
	nowTS := c.now().Unix()
	const sqlText = `SELECT cand.key FROM (` +
		`SELECT DISTINCT 3000000000000000+((w.rating_key-4000000000000000)/10000000)*10000+(((w.rating_key-4000000000000000)/10000)%1000) AS key, ` +
		`2000000000000000+(w.rating_key-4000000000000000)/10000000 AS show_key, ` +
		`((w.rating_key-4000000000000000)/10000)%1000 AS season_num, ` +
		`1 AS has_ep ` +
		`FROM state_watch w ` +
		`WHERE w.user_id=? AND w.view_count>0 ` +
		`AND w.rating_key>=4000000000000000 AND w.rating_key<5000000000000000 ` +
		`UNION ` +
		`SELECT w.rating_key AS key, ` +
		`2000000000000000+(w.rating_key-3000000000000000)/10000 AS show_key, ` +
		`(w.rating_key-3000000000000000)%10000 AS season_num, ` +
		`0 AS has_ep ` +
		`FROM state_watch w ` +
		`WHERE w.user_id=? AND w.view_count>0 ` +
		`AND w.rating_key>=3000000000000000 AND w.rating_key<4000000000000000 ` +
		`AND NOT EXISTS (` +
		`SELECT 1 FROM catalog_titles e ` +
		`WHERE e.show_key=2000000000000000+(w.rating_key-3000000000000000)/10000 ` +
		`AND e.season=(w.rating_key-3000000000000000)%10000 ` +
		`AND e.type='episode' AND e.adult=0 AND e.release_known=1 AND e.released_ts<=?` +
		`)` +
		`) cand ` +
		`WHERE (cand.has_ep=0 OR EXISTS (` +
		`SELECT 1 FROM catalog_titles e ` +
		`WHERE e.show_key=cand.show_key AND e.season=cand.season_num ` +
		`AND e.type='episode' AND e.adult=0 AND e.release_known=1 AND e.released_ts<=?` +
		`)) ` +
		`AND NOT EXISTS (` +
		`SELECT 1 FROM catalog_titles e ` +
		`WHERE e.show_key=cand.show_key AND e.season=cand.season_num ` +
		`AND e.type='episode' AND e.adult=0 AND e.release_known=1 AND e.released_ts<=? ` +
		`AND NOT EXISTS (` +
		`SELECT 1 FROM state_watch w2 ` +
		`WHERE w2.user_id=? AND w2.rating_key=e.key AND w2.view_count>0` +
		`)` +
		`)`
	return sqlText, []any{userID, userID, nowTS, nowTS, nowTS, userID}
}

// watchedKeysForTypeSQL returns a SELECT yielding a single column `key` of
// titles watched by userID for a root browse filter of type typ (movie, show,
// or "" for mixed movie+show).
func (c *Catalog) watchedKeysForTypeSQL(typ core.MediaType, userID int64) (string, []any) {
	switch typ {
	case core.TypeMovie:
		return `SELECT w.rating_key AS key FROM state_watch w WHERE w.user_id=? AND w.view_count>0`, []any{userID}
	case core.TypeShow:
		return c.watchedShowKeysSQL(userID)
	default:
		showSQL, showArgs := c.watchedShowKeysSQL(userID)
		q := `SELECT w.rating_key AS key FROM state_watch w WHERE w.user_id=? AND w.view_count>0 AND NOT (w.rating_key>=2000000000000000 AND w.rating_key<4000000000000000) UNION ` + showSQL
		return q, append([]any{userID}, showArgs...)
	}
}

// watchedPredicateSQL builds the SQL predicate testing whether alias is
// watched (want=true) or unwatched (want=false) by userID.
func (c *Catalog) watchedPredicateSQL(alias string, childKind core.KeyKind, rootType core.MediaType, userID int64, want bool) (string, []any) {
	if childKind == core.KindEpisode || (childKind == 0 && rootType == core.TypeMovie) {
		if want {
			return alias + `.key IN (SELECT w.rating_key FROM state_watch w WHERE w.user_id=? AND w.view_count>0)`, []any{userID}
		}
		return `NOT EXISTS (SELECT 1 FROM state_watch w WHERE w.user_id=? AND w.rating_key=` + alias + `.key AND w.view_count>0)`, []any{userID}
	}
	var subSQL string
	var subArgs []any
	if childKind == core.KindSeason {
		subSQL, subArgs = c.watchedSeasonKeysSQL(userID)
	} else {
		subSQL, subArgs = c.watchedKeysForTypeSQL(rootType, userID)
	}
	if want {
		return alias + `.key IN (` + subSQL + `)`, subArgs
	}
	switch {
	case childKind == core.KindSeason:
	case rootType == core.TypeShow:
		watched, watchedArgs := c.watchedShowRowSQL(alias, userID)
		return `NOT (` + watched + `)`, watchedArgs
	case rootType == "":
		watched, watchedArgs := c.watchedShowRowSQL(alias, userID)
		return `NOT (` + watched + ` OR (NOT (` + alias + `.key>=2000000000000000 AND ` + alias + `.key<4000000000000000) AND EXISTS (
			SELECT 1 FROM state_watch w WHERE w.user_id=? AND w.rating_key=` + alias + `.key AND w.view_count>0)))`, append(watchedArgs, userID)
	}
	if store.DialectOf(c.db) == store.Postgres {
		// NOT EXISTS lets PostgreSQL hash-anti-join a derived subquery whose
		// computed key column the planner cannot prove NOT NULL.
		return `NOT EXISTS (SELECT 1 FROM (` + subSQL + `) ws WHERE ws.key=` + alias + `.key)`, subArgs
	}
	return alias + `.key NOT IN (` + subSQL + `)`, subArgs
}

// WatchedTitles reports which keys in keys have been fully watched by userID,
// using the exact same rules as Browse, CountWatched, and tallyTotal: movies
// and episodes check their own state_watch row; shows and seasons evaluate
// their aired episode leaves.
func (c *Catalog) WatchedTitles(ctx context.Context, userID int64, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
	out := make(map[core.RatingKey]bool, len(keys))
	if c == nil || c.db == nil || userID <= 0 || len(keys) == 0 {
		return out, nil
	}
	var shows, seasons, leaves []any
	seen := make(map[core.RatingKey]bool, len(keys))
	for _, k := range keys {
		if k == 0 || seen[k] {
			continue
		}
		seen[k] = true
		switch k.Kind() {
		case core.KindShow:
			shows = append(shows, int64(k))
		case core.KindSeason:
			seasons = append(seasons, int64(k))
		default:
			leaves = append(leaves, int64(k))
		}
	}
	queryKeys := func(baseSQL string, baseArgs []any, filterKeys []any) error {
		if len(filterKeys) > 0 {
			ph, keys := c.hydrationKeys(filterKeys)
			baseSQL = `SELECT ws.key FROM (` + baseSQL + `) ws WHERE ws.key IN (` + ph + `)`
			baseArgs = append(baseArgs, keys...)
		}
		rows, err := store.QueryRead(ctx, c.metadataReader(ctx), baseSQL, baseArgs...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var key core.RatingKey
			if err := rows.Scan(&key); err != nil {
				return err
			}
			out[key] = true
		}
		return rows.Err()
	}
	if len(leaves) > 0 {
		if err := queryKeys(`SELECT w.rating_key AS key FROM state_watch w WHERE w.user_id=? AND w.view_count>0`, []any{userID}, leaves); err != nil {
			return nil, err
		}
	}
	for batch := range store.Chunks(shows, 200) {
		subSQL, subArgs := c.watchedListedShowsSQL(userID, batch)
		if err := queryKeys(subSQL, subArgs, nil); err != nil {
			return nil, err
		}
	}
	if len(seasons) > 0 {
		subSQL, subArgs := c.watchedSeasonKeysSQL(userID)
		if err := queryKeys(subSQL, subArgs, seasons); err != nil {
			return nil, err
		}
	}
	return out, nil
}
