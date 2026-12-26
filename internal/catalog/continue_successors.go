package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// ContinueSuccessorRows uses the stored successor walk with one policy row
// per candidate. Only candidates whose availability depends on full metadata
// need it before selection. The caller hydrates selected partial rows.
func (c *Catalog) ContinueSuccessorRows(ctx context.Context, episodes []core.RatingKey, skipWatchedFor *int64, needsDetails func(core.Title) bool, partial map[core.RatingKey]bool) (map[core.RatingKey]*core.Title, error) {
	return c.nextStoredEpisodes(ctx, episodes, skipWatchedFor, func(ctx context.Context, keys []core.RatingKey) ([]core.Title, error) {
		args := make([]any, len(keys))
		for i, key := range keys {
			args[i] = int64(key)
		}
		items, err := c.readVisibilityRowFacts(ctx, args, core.VisibilityFacts, true, true)
		if err != nil {
			return nil, err
		}
		if err := c.ProjectEpisodeTitles(ctx, items); err != nil {
			return nil, err
		}
		var full []core.RatingKey
		out := items[:0]
		for _, item := range items {
			if needsDetails != nil && needsDetails(item) {
				full = append(full, item.Key)
				continue
			}
			partial[item.Key] = true
			out = append(out, item)
		}
		if len(full) == 0 {
			return out, nil
		}
		details, err := c.storedSuccessorDetails(ctx, full)
		return append(out, details...), err
	})
}

// CompleteContinueSuccessors fills in the metadata of the selected candidates
// in their existing order. Callers share the response title set with the
// selector so only keys it has not already hydrated need a stored batch read.
func (c *Catalog) CompleteContinueSuccessors(ctx context.Context, items []core.Title, partial map[core.RatingKey]bool) ([]core.Title, error) {
	var keys []core.RatingKey
	for _, item := range items {
		if partial[item.Key] {
			keys = append(keys, item.Key)
		}
	}
	if len(keys) == 0 {
		return items, nil
	}
	details, err := c.storedSuccessorDetails(ctx, keys)
	if err != nil {
		return nil, err
	}
	byKey := make(map[core.RatingKey]core.Title, len(details))
	for _, item := range details {
		if c.visibleTitle(&item) {
			byKey[item.Key] = item
		}
	}
	out := items[:0]
	for _, item := range items {
		if partial[item.Key] {
			full, ok := byKey[item.Key]
			if !ok {
				continue
			}
			item = full
		}
		out = append(out, item)
	}
	return out, nil
}

func (c *Catalog) storedSuccessorDetails(ctx context.Context, keys []core.RatingKey) ([]core.Title, error) {
	// The stored-order walk already selected these exact keys. Read only
	// misses from the current catalogue snapshot before applying the
	// viewer's episode order, as with other stored title reads.
	stored, err := c.readStoredBatch(ctx, keys)
	if err != nil {
		return nil, err
	}
	items := make([]core.Title, 0, len(stored))
	for _, key := range uniqueRatingKeys(keys) {
		if row, ok := stored[key]; ok {
			items = append(items, row.t)
		}
	}
	if err := c.ProjectEpisodeTitles(ctx, items); err != nil {
		return nil, err
	}
	return items, nil
}

// HomeEpisodeSourcePredicate applies the viewer's owned episode scope to the
// successor candidate t before the ordered lookup takes its first match.
func (c *Catalog) HomeEpisodeSourcePredicate(ctx context.Context) (string, []any) {
	scope, _ := core.LibraryVisibilityScope(ctx)
	if source := arrLibrarySource(scope); source != "" {
		return arrChildDownloaded("t", "?", core.TypeEpisode), []any{source}
	}
	if source := localLibrarySource(scope); source != "" {
		if id, ok := parseLocalLibrarySource(source); ok {
			return localChildMatched("t", core.TypeEpisode), []any{id}
		}
	}
	byShow := core.HomeOwnedEpisodeSources(ctx)
	if len(byShow) == 0 {
		return "", nil
	}
	payload, _ := json.Marshal(byShow)
	dialect := store.DialectOf(c.db)
	path := `'$."' || CAST(t.show_key AS TEXT) || '"'`
	unrestricted := "json_type(?, " + path + ") IS NULL"
	sources := "SELECT value FROM json_each(?, " + path + ")"
	if dialect == store.Postgres {
		showSources := "(CAST(? AS JSON)->CAST(t.show_key AS TEXT))"
		unrestricted = showSources + " IS NULL"
		sources = "SELECT value FROM json_array_elements_text(" + showSources + ")"
	}
	allowed, _ := core.CatalogViewerAllowedLibraries(ctx)
	library, bind := ownedAllowedLibraryScope(allowed)
	arrSource, _ := c.arrLibrarySQL()
	arr := c.arrDownloadMatchSQL(library + " AND " + arrSource + " IN (" + sources + ")")
	local := localLibraryMatchSQL(library + " AND ('local:' || CAST(l.id AS TEXT)) IN (" + sources + ")")
	args := append([]any{string(payload)}, bind...)
	args = append(args, string(payload))
	args = append(args, bind...)
	args = append(args, string(payload))
	return "(" + unrestricted + " OR EXISTS " + arr + " OR " + local + ")", args
}

func (c *Catalog) selectStoredSuccessors(ctx context.Context, windows [][]any, uid *int64, allowResume bool, load func(context.Context, []core.RatingKey) ([]core.Title, error)) (map[core.RatingKey]*core.Title, error) {
	now := c.now()
	out := make(map[core.RatingKey]*core.Title, len(windows))
	hydrate := func(candidates map[core.RatingKey][]core.RatingKey) error {
		var wanted []core.RatingKey
		for _, window := range candidates {
			wanted = append(wanted, window...)
		}
		if len(wanted) == 0 {
			return nil
		}
		rows, err := load(ctx, uniqueRatingKeys(wanted))
		if err != nil {
			return err
		}
		got := make(map[core.RatingKey]core.Title, len(rows))
		for _, t := range rows {
			got[t.Key] = t
		}
		for from, window := range candidates {
			for _, key := range window {
				if t, ok := got[key]; ok && c.visibleTitle(&t) {
					out[from] = &t
					break
				}
			}
		}
		return nil
	}
	first, err := c.storedSuccessorWindows(ctx, windows, uid, allowResume, now, true)
	if err != nil {
		return nil, err
	}
	if err := hydrate(first); err != nil {
		return nil, err
	}
	// Projection can change the date or visibility of an SQL candidate.
	// Keep the original eight-position fallback for just those anchors.
	var retry [][]any
	for _, window := range windows {
		anchor := window[0].(core.RatingKey)
		if len(first[anchor]) != 0 && out[anchor] == nil {
			retry = append(retry, window)
		}
	}
	if len(retry) == 0 {
		return out, nil
	}
	rest, err := c.storedSuccessorWindows(ctx, retry, uid, allowResume, now, false)
	if err != nil {
		return nil, err
	}
	if err := hydrate(rest); err != nil {
		return nil, err
	}
	return out, nil
}

// The canonical window applies air-date admission after taking eight, while
// provider orders apply it before. Stop at the first eligible row on the
// initial read, while preserving that difference in window semantics.
func (c *Catalog) storedSuccessorWindows(ctx context.Context, windows [][]any, uid *int64, allowResume bool, now time.Time, firstOnly bool) (map[core.RatingKey][]core.RatingKey, error) {
	source := `SELECT json_extract(value,'$[0]'),json_extract(value,'$[1]'),json_extract(value,'$[2]'),
		json_extract(value,'$[3]'),json_extract(value,'$[4]'),json_extract(value,'$[5]'),json_extract(value,'$[6]') FROM json_each(?)`
	array := "json_group_array"
	regularAirDate := "strftime('%Y-%m-%d', t.released_ts, 'unixepoch')"
	resolvedMode := ""
	anchorTitle := "catalog_titles t ON t.key=r.regular_key"
	if store.DialectOf(c.db) == store.Postgres {
		source = `SELECT CAST(value->>0 AS BIGINT),CAST(value->>1 AS BIGINT),CAST(value->>2 AS INTEGER),
			CAST(value->>3 AS INTEGER),value->>4,value->>5,value->>6 FROM json_array_elements(CAST(? AS JSON))`
		array = "json_agg"
		regularAirDate = "to_char(to_timestamp(t.released_ts) AT TIME ZONE 'UTC', 'YYYY-MM-DD')"
		// Resolve the optional regular key once per requested anchor, then
		// fetch that one row. A plain join can hash the entire title table.
		resolvedMode = " MATERIALIZED"
		anchorTitle = `LATERAL (
			SELECT season,episode,release_known,released_ts
			FROM catalog_titles WHERE key=r.regular_key OFFSET 0
		) t ON TRUE`
	}
	encoded, _ := json.Marshal(windows)
	args := []any{string(encoded), now.Unix(), now.UTC().Format(time.DateOnly)}
	watched := ""
	if uid != nil {
		finished := continueFinishedSQL("w")
		if allowResume {
			finished += fmt.Sprintf(" AND NOT (w.view_offset_ns>0 AND (w.duration_ns<=0 OR w.view_offset_ns<%g*w.duration_ns))", core.WatchedThreshold)
		}
		watched = ` AND NOT EXISTS(SELECT 1 FROM state_watch w WHERE w.user_id=clock.uid
			AND w.rating_key=t.key AND ` + finished + ` LIMIT 1 OFFSET 0)`
		args = append(args, *uid)
	}
	if allowResume {
		if source, bind := c.HomeEpisodeSourcePredicate(ctx); source != "" {
			watched += " AND (" + source + ")"
			args = append(args, bind...)
			args = append(args, bind...)
		}
	}
	user := "0"
	if uid != nil {
		user = "CAST(? AS BIGINT)"
	}
	canonicalLimit, providerLimit := "", " LIMIT 8"
	if firstOnly {
		canonicalLimit = " ORDER BY season,episode LIMIT 1"
		providerLimit = " LIMIT 1"
	}
	query := `WITH requested(anchor_key,show_key,season,episode,provider,order_kind,air_date) AS (` + source + `),
	clock(now_ts,today,uid) AS (SELECT CAST(? AS BIGINT),CAST(? AS TEXT),` + user + `),
	resolved AS` + resolvedMode + ` (
		SELECT r.*, CASE WHEN r.season=0 AND clock.uid>0 THEN (
			SELECT regular.key FROM state_continue_watch_candidates w
			JOIN catalog_titles regular ON regular.key=w.rating_key
			WHERE w.user_id=clock.uid AND w.series=r.show_key AND regular.season>0 AND regular.episode>0
			  AND (r.provider<>'' OR ` + c.canonicalEpisodeMembership("regular", "regular.show_key") + `)
			ORDER BY w.stamp DESC,w.source_id DESC LIMIT 1) END AS regular_key
		FROM requested r CROSS JOIN clock
	), anchors AS (
		SELECT r.anchor_key,r.show_key,COALESCE(t.season,r.season) AS season,COALESCE(t.episode,r.episode) AS episode,
			r.provider,r.order_kind,CASE WHEN t.release_known=1 THEN ` + regularAirDate + ` ELSE r.air_date END AS air_date,
			COALESCE(r.regular_key,r.anchor_key) AS effective_key
		FROM resolved r LEFT JOIN ` + anchorTitle + `
	)
	SELECT a.anchor_key, COALESCE(CASE WHEN a.provider='' THEN (
		SELECT CAST(` + array + `(key ORDER BY season,episode) AS TEXT) FROM (
		  SELECT key,season,episode FROM (
			SELECT t.key,t.season,t.episode,t.adult,t.release_known,t.released_ts
			FROM catalog_titles t` + c.indexedBy("catalog_titles_show") + `
			WHERE t.type='episode' AND t.show_key=a.show_key AND t.season>0 AND t.episode>0
			  AND (t.season,t.episode)>(CASE WHEN a.season>0 THEN a.season ELSE 0 END, CASE WHEN a.season>0 THEN a.episode ELSE 0 END)
			  AND ` + c.canonicalEpisodeMembership("t", "a.show_key") + `
			  ` + watched + `
			ORDER BY t.season,t.episode LIMIT 8
		  ) candidates WHERE adult=0 AND release_known=1 AND released_ts<=clock.now_ts` + canonicalLimit + `
		) admitted
	) ELSE (
		WITH previous AS MATERIALIZED (
			SELECT p.season,p.episode FROM catalog_order_episodes p
			WHERE p.show_key=a.show_key AND p.provider=a.provider AND p.order_kind=a.order_kind
			  AND p.episode_key=a.effective_key
		)
		SELECT CAST(` + array + `(key ORDER BY season,episode) AS TEXT) FROM (
			SELECT t.key,e.season,e.episode
			FROM catalog_order_episodes e CROSS JOIN catalog_titles t
			LEFT JOIN catalog_title_overrides d ON d.key=e.episode_key AND d.field='releaseDate'
			WHERE t.key=e.episode_key AND e.show_key=a.show_key AND e.provider=a.provider AND e.order_kind=a.order_kind
			  AND e.season>0 AND e.episode>0 AND t.season>0 AND t.episode>0 AND t.adult=0
			  AND ((e.provider<>'manual' AND d.key IS NULL AND e.air_date<>'' AND e.air_date<=clock.today)
			    OR ((e.provider='manual' OR d.key IS NOT NULL) AND t.release_known=1 AND t.released_ts<=clock.now_ts))
			  AND (e.season,e.episode)>(COALESCE((SELECT season FROM previous),0),COALESCE((SELECT episode FROM previous),0))
			  AND (a.season=0 OR EXISTS (SELECT 1 FROM previous) OR e.air_date>a.air_date)
			  ` + watched + `
			ORDER BY e.season,e.episode` + providerLimit + `
		) candidates
	) END, '[]') FROM anchors a CROSS JOIN clock`
	// Until the Continue projection is filled after an upgrade, read its
	// rows from the history (WithContinueTables).
	if c.continueTables != nil {
		var err error
		if query, err = c.continueTables(ctx, c.db, query); err != nil {
			return nil, err
		}
	}
	rows, err := c.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[core.RatingKey][]core.RatingKey, len(windows))
	for rows.Next() {
		var from core.RatingKey
		var raw []byte
		if err := rows.Scan(&from, &raw); err != nil {
			return nil, err
		}
		var candidates []core.RatingKey
		if err := json.Unmarshal(raw, &candidates); err != nil {
			return nil, err
		}
		out[from] = candidates
	}
	return out, rows.Err()
}
