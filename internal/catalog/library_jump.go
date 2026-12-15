package catalog

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const tallyOnlyBudget = 2048

func (c *Catalog) jumpShape(f core.Filter) (tallyShape, bool) {
	shape, ok := c.tallyShape(f)
	return shape, ok && shape.genre == "" && shape.country == "" && shape.studioNames == "" && !shape.years && shape.yearSet == nil && !shape.ranked &&
		len(f.ExcludeKeys)+len(f.AvailabilityKeepKeys) <= tallyOnlyBudget
}

func (c *Catalog) jumpCorrectionInputs(shape tallyShape, f core.Filter) (string, []any, bool) {
	var sources []string
	var args []any
	add := func(query string, params ...any) {
		sources = append(sources, "SELECT key FROM ("+query+" LIMIT ?) jump_input")
		args = append(args, params...)
		args = append(args, tallyOnlyBudget+1)
	}
	cutoff := c.now().Add(-time.Hour).Unix()
	for _, typ := range shape.types {
		gate, hidden := f.MovieGateCutoff, f.HiddenMovieSeq
		if typ == string(core.TypeShow) {
			gate, hidden = f.ShowGateCutoff, f.HiddenShowSeq
		}
		from := cutoff
		if f.GatePolicy != "" && gate != 0 {
			from = min(from, gate)
		}
		add(`SELECT key FROM catalog_titles`+c.indexedBy("catalog_plex_shelf_order")+` WHERE type=? AND released_ts>? ORDER BY released_ts DESC,key`, typ, from)
		if hidden != 0 {
			add(`SELECT rating_key AS key FROM availability_hidden`+c.indexedBy("availability_hidden_toseq")+` WHERE kind=? AND to_seq>? ORDER BY to_seq,rating_key`, typ, hidden)
		}
		if f.ManualLibraryID != 0 {
			add(`SELECT key FROM catalog_titles`+c.indexedBy("catalog_manual_titles_by_type")+` WHERE type=? AND manual_type<>'' ORDER BY key`, typ)
		}
	}
	keys := append(append([]core.RatingKey{}, f.ExcludeKeys...), f.AvailabilityKeepKeys...)
	if c.playbackPins.Load() != nil {
		pins := c.pinSnapshot()
		if len(keys)+len(pins.keys)+len(pins.shows) > tallyOnlyBudget {
			return "", nil, false
		}
		for _, key := range pins.keys {
			keys = append(keys, core.RatingKey(key))
		}
		for _, key := range pins.shows {
			keys = append(keys, core.RatingKey(key))
		}
	}
	if len(keys) > 0 {
		match, bind := c.keyMembership("key", false, keys)
		add(`SELECT key FROM catalog_titles WHERE `+match, bind...)
	}
	return `jump_inputs AS MATERIALIZED (` + strings.Join(sources, " UNION ALL ") + `),
 jump_ready AS MATERIALIZED (SELECT COUNT(*)<=? AS ready FROM jump_inputs),
 jump_recheck AS MATERIALIZED (SELECT DISTINCT key FROM jump_inputs WHERE (SELECT ready FROM jump_ready))`, append(args, tallyOnlyBudget), true
}

func (c *Catalog) jumpTitleLookup(input, where string) string {
	if store.DialectOf(c.db) == store.Postgres {
		return input + ` CROSS JOIN LATERAL (SELECT * FROM catalog_titles WHERE key=r.key LIMIT 1) t WHERE ` + where
	}
	return input + ` CROSS JOIN catalog_titles t WHERE t.key=r.key AND ` + where
}

func (c *Catalog) jumpTallyCTEs(shape tallyShape, where string, whereArgs []any) (string, []any) {
	dims, dimArgs, member, memberArgs := shape.facetDims("first", "")
	if shape.first != nil {
		dims += ` AND value IN (` + placeholders(len(shape.first)) + `)`
		dimArgs = append(dimArgs, shape.first...)
		names, nameArgs := shape.names.sql("t.sort_title")
		member += ` AND ` + names
		memberArgs = append(memberArgs, nameArgs...)
	}
	var deltas []string
	var args []any
	for _, typ := range shape.types {
		deltas = append(deltas, `SELECT value,d FROM (
 SELECT value,d FROM catalog_facet_tally_delta`+c.indexedBy("catalog_facet_tally_delta_dims")+`
 WHERE type=? AND facet='first' ORDER BY value,rating_rank LIMIT ?) jump_type_delta`)
		args = append(args, typ, tallyOnlyBudget+1)
	}
	bucket := jumpBucketSQL("t.")
	query := `jump_delta AS MATERIALIZED (
 ` + strings.Join(deltas, ` UNION ALL `) + `
 ), jump_exact AS MATERIALIZED (
 SELECT ready AND (SELECT COUNT(*) FROM jump_delta)<=? AS exact FROM jump_ready
 ), jump_counts AS (
 SELECT value,CAST(SUM(n) AS BIGINT) AS n FROM (
 SELECT value,n FROM catalog_facet_tally WHERE ` + dims + ` AND (SELECT exact FROM jump_exact)
 UNION ALL SELECT value,d FROM jump_delta WHERE (SELECT exact FROM jump_exact)`
	args = append(args, tallyOnlyBudget)
	args = append(args, dimArgs...)
	if shape.first != nil {
		query += ` AND value IN (` + placeholders(len(shape.first)) + `)`
		args = append(args, shape.first...)
	}
	query += `
 UNION ALL SELECT ` + bucket + `, (CASE WHEN ` + where + ` THEN 1 ELSE 0 END) - (CASE WHEN ` + member + ` THEN 1 ELSE 0 END)
 FROM ` + c.jumpTitleLookup("jump_recheck r", "(SELECT exact FROM jump_exact)") + `
 ) s GROUP BY value HAVING SUM(n)>0
 )`
	args = append(args, whereArgs...)
	return query, append(args, memberArgs...)
}

func (c *Catalog) jumpTally(ctx context.Context, f core.Filter) ([]core.FacetValue, bool, error) {
	shape, ok := c.jumpShape(f)
	if !ok || shape.first != nil {
		return []core.FacetValue{}, false, nil
	}
	inputs, args, ok := c.jumpCorrectionInputs(shape, f)
	if !ok {
		return []core.FacetValue{}, false, nil
	}
	where, whereArgs, err := c.browseWhere(f)
	if err != nil {
		return nil, false, err
	}
	tally, tallyArgs := c.jumpTallyCTEs(shape, where, whereArgs)
	rows, err := c.db.QueryContext(ctx, `WITH `+inputs+`, `+tally+`
 SELECT exact, value, n FROM jump_exact LEFT JOIN jump_counts ON TRUE ORDER BY value`, append(args, tallyArgs...)...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	out := []core.FacetValue{}
	var exact bool
	for rows.Next() {
		var key sql.NullString
		var count sql.NullInt64
		if err := rows.Scan(&exact, &key, &count); err != nil {
			return nil, false, err
		}
		if key.Valid {
			out = append(out, core.FacetValue{Key: key.String, Count: int(count.Int64)})
		}
	}
	return out, exact, rows.Err()
}

func (c *Catalog) browseJumpPage(ctx context.Context, q core.BrowseQuery) (core.Page, error) {
	shape, ok := c.jumpShape(q.Filter)
	if !ok || q.Sort != core.SortTitle || q.Desc || q.SortLastViewed || q.AfterKey != 0 || len(q.SecondarySorts) != 0 || q.Offset < 0 || q.Offset > 10000 || q.Limit < 1 || q.Limit > 100 {
		return core.Page{}, core.ErrNotAvailable
	}
	inputs, args, ok := c.jumpCorrectionInputs(shape, q.Filter)
	if !ok {
		return core.Page{}, core.ErrNotAvailable
	}
	where, whereArgs, err := c.browseWhere(q.Filter)
	if err != nil {
		return core.Page{}, err
	}
	tally, tallyArgs := c.jumpTallyCTEs(shape, where, whereArgs)
	args = append(args, tallyArgs...)
	window := q.Offset + q.Limit + tallyOnlyBudget
	bound, boundArgs := shape.names.sql("t.sort_title")
	if bound != "" {
		bound = " AND " + bound
	}
	var streams []string
	for _, typ := range shape.types {
		streams = append(streams, `SELECT key,sort_title FROM (
 SELECT t.key,t.sort_title FROM catalog_titles t`+c.indexedBy("catalog_titles_type_browse_sort")+`
 WHERE t.type=? AND t.browsable=1 AND t.adult=0`+bound+` ORDER BY t.sort_title,t.key LIMIT ?) jump_type`)
		args = append(args, typ)
		args = append(args, boundArgs...)
		args = append(args, window)
	}
	streams = append(streams, `SELECT t.key,t.sort_title FROM `+c.jumpTitleLookup("jump_recheck r",
		`t.browsable<>1 AND t.adult=0`+bound+` AND t.type IN (`+placeholders(len(shape.types))+`)`))
	args = append(args, boundArgs...)
	for _, typ := range shape.types {
		args = append(args, typ)
	}
	query := `WITH ` + inputs + `, ` + tally + `, jump_window AS MATERIALIZED (
 SELECT key,sort_title FROM (` + strings.Join(streams, ` UNION ALL `) + `) candidates ORDER BY sort_title,key LIMIT ?
 ), jump_page AS (
 SELECT r.key,r.sort_title FROM ` + c.jumpTitleLookup("jump_window r", `(SELECT ready FROM jump_ready) AND (`+where+`)`) + `
 ORDER BY r.sort_title,r.key LIMIT ? OFFSET ?
 ) SELECT ready, exact, (SELECT CAST(COALESCE(SUM(n),0) AS BIGINT) FROM jump_counts),
 (SELECT COUNT(*)<? FROM jump_window), key FROM jump_ready CROSS JOIN jump_exact
 LEFT JOIN jump_page ON TRUE ORDER BY sort_title,key`
	args = append(args, window)
	args = append(args, whereArgs...)
	args = append(args, q.Limit, q.Offset, window)
	rows, err := c.db.QueryContext(ctx, query, args...)
	if err != nil {
		return core.Page{}, err
	}
	defer rows.Close()
	var ready, exact, exhausted bool
	var total int
	var keys []core.RatingKey
	for rows.Next() {
		var key sql.NullInt64
		if err := rows.Scan(&ready, &exact, &total, &exhausted, &key); err != nil {
			return core.Page{}, err
		}
		if key.Valid {
			keys = append(keys, core.RatingKey(key.Int64))
		}
	}
	if err := rows.Err(); err != nil {
		return core.Page{}, err
	}
	if err := rows.Close(); err != nil {
		return core.Page{}, err
	}
	if !ready || exact && len(keys) != min(q.Limit, max(total-q.Offset, 0)) || !exact && !exhausted && len(keys) != q.Limit {
		return core.Page{}, core.ErrNotAvailable
	}
	items, err := c.titlesInKeyOrder(ctx, keys)
	if err != nil {
		return core.Page{}, err
	}
	return core.Page{Items: items, Total: total, TotalExact: exact}, nil
}
