package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	tallyOnlyBudget    = 2048
	jumpDeltaComponent = "catalog_jump_delta"
	jumpDeltaPending   = `"pending"`
	jumpDeltaRestored  = `"restored"`
)

// Keep every bucket for each jump type, including empty ones. Reading the
// SQLite summary costs the same whether one title or a batch changed. Keep
// the raw delta count as well as the net change so the same backlog still
// exhausts the jump budget, even when its changes cancel each other out.
const seedJumpDeltaBuckets = `
WITH RECURSIVE letters(code) AS (SELECT 65 UNION ALL SELECT code+1 FROM letters WHERE code<90),
buckets(value) AS (SELECT '#' UNION ALL SELECT char(code) FROM letters UNION ALL SELECT '~'),
types(type) AS (VALUES ('movie'),('show'),('` + tallyUnairedType + `'))
INSERT INTO catalog_jump_delta(type,value,pending,d)
 SELECT type,value,0,0 FROM types CROSS JOIN buckets;`

func addJumpDeltaBuckets(source string) string {
	return `INSERT INTO catalog_jump_delta(type,value,pending,d)
 SELECT type,value,COUNT(*),SUM(d) FROM ` + source + ` WHERE facet='first'
 AND type IN ('movie','show','` + tallyUnairedType + `') GROUP BY type,value
 ON CONFLICT(type,value) DO UPDATE SET pending=catalog_jump_delta.pending+excluded.pending,d=catalog_jump_delta.d+excluded.d;`
}

const jumpDeltaSchema = `
CREATE TABLE catalog_jump_delta (
 type TEXT NOT NULL, value TEXT NOT NULL, pending INTEGER NOT NULL, d INTEGER NOT NULL,
 PRIMARY KEY(type,value)
) WITHOUT ROWID;
` + seedJumpDeltaBuckets

const jumpDeltaMigrationKey = `component='` + jumpDeltaComponent + `' AND version=1`

func jumpDeltaTriggers(backfilling bool) string {
	// The cursor holds the inclusive interval that still needs to be counted.
	// Writes there will be reflected when the backfill reaches them. The
	// ID test also handles SQLite reusing an ID after its previous row is gone.
	guard := func(row string) string {
		if !backfilling {
			return ""
		}
		return ` AND NOT EXISTS(SELECT 1 FROM schema_migration_progress WHERE ` + jumpDeltaMigrationKey + `
 AND (cursor='` + jumpDeltaPending + `' OR ` + row + `.id BETWEEN json_extract(cursor,'$[0]') AND json_extract(cursor,'$[1]')))`
	}
	return `CREATE TRIGGER catalog_jump_delta_insert AFTER INSERT ON catalog_facet_tally_delta
 WHEN NEW.facet='first'` + guard("NEW") + ` BEGIN
 UPDATE catalog_jump_delta SET pending=pending+1,d=d+NEW.d WHERE type=NEW.type AND value=NEW.value;
END;
CREATE TRIGGER catalog_jump_delta_delete AFTER DELETE ON catalog_facet_tally_delta
 WHEN OLD.facet='first'` + guard("OLD") + ` BEGIN
 UPDATE catalog_jump_delta SET pending=pending-1,d=d-OLD.d WHERE type=OLD.type AND value=OLD.value;
END;`
}

func migrateJumpDeltaChunk(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
	if cursor == "" {
		// Only install the schema and fixed buckets before listening.
		_, err := tx.ExecContext(ctx, jumpDeltaSchema+jumpDeltaTriggers(true))
		return jumpDeltaPending, false, err
	}
	finish := func() (string, bool, error) {
		_, err := tx.ExecContext(ctx, `DROP TRIGGER catalog_jump_delta_insert;
 DROP TRIGGER catalog_jump_delta_delete;`+jumpDeltaTriggers(false))
		return "", true, err
	}
	if cursor == jumpDeltaRestored {
		return finish()
	}
	var remaining [2]int64
	if cursor == jumpDeltaPending {
		// Freeze the upper ID so appends cannot keep the backfill running.
		var last sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT MAX(id) FROM catalog_facet_tally_delta`).Scan(&last); err != nil {
			return "", false, err
		}
		if !last.Valid {
			return finish()
		}
		remaining = [2]int64{math.MinInt64, last.Int64}
	} else if err := json.Unmarshal([]byte(cursor), &remaining); err != nil {
		return "", false, err
	}
	var last sql.NullInt64
	// Page by the primary key before filtering by facet, bounding reads even
	// if these IDs contain very few first-letter deltas.
	if err := tx.QueryRowContext(ctx, `SELECT MAX(id) FROM (
 SELECT id FROM catalog_facet_tally_delta WHERE id BETWEEN ? AND ? ORDER BY id LIMIT ?)`,
		remaining[0], remaining[1], store.ChunkRows(ctx, 512)).Scan(&last); err != nil {
		return "", false, err
	}
	if !last.Valid {
		return finish()
	}
	if _, err := tx.ExecContext(ctx, addJumpDeltaBuckets(`(
 SELECT type,facet,value,d FROM catalog_facet_tally_delta NOT INDEXED WHERE id BETWEEN ? AND ?)`),
		remaining[0], last.Int64); err != nil {
		return "", false, err
	}
	if last.Int64 == remaining[1] {
		return finish()
	}
	return fmt.Sprintf("[%d,%d]", last.Int64+1, remaining[1]), false, nil
}

func init() {
	const component = jumpDeltaComponent
	store.RegisterAfterVersion(component, 1, "catalog", 50)
	store.Register(component, 1, jumpDeltaSchema+jumpDeltaTriggers(true))
	store.RegisterSQLiteChunks(component, 1, migrateJumpDeltaChunk)
	// Keep PostgreSQL's background fold and bounded delta read. The
	// SQLite summary relies on serialized writers to update shared buckets.
	store.RegisterDialect(component, 1, store.Postgres, "")
	store.RegisterLocalTable(component)
	store.RegisterRestore(component, func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			if store.RestoreDialect(ctx) != store.SQLite {
				return nil
			}
			var exists bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name=?)`, component).Scan(&exists); err != nil || !exists {
				return err
			}
			// Restore rebuilds from the final raw deltas. If it ran during
			// the backfill, its next turn only needs to switch the triggers.
			_, err := tx.ExecContext(ctx, `DELETE FROM catalog_jump_delta;`+seedJumpDeltaBuckets+
				addJumpDeltaBuckets("catalog_facet_tally_delta")+`
 UPDATE schema_migration_progress SET cursor='`+jumpDeltaRestored+`' WHERE `+jumpDeltaMigrationKey)
			return err
		}, nil
	}, component)
}

func (c *Catalog) jumpShape(f core.Filter) (tallyShape, bool) {
	shape, ok := c.tallyShape(f)
	return shape, ok && shape.genre == "" && shape.country == "" && shape.studioNames == "" && !shape.years && shape.yearSet == nil && !shape.ranked &&
		len(f.ExcludeKeys)+len(f.AvailabilityKeepKeys) <= tallyOnlyBudget
}

func (c *Catalog) jumpCorrectionInputs(ctx context.Context, shape tallyShape, f core.Filter) (string, []any, bool) {
	var sources []string
	var args []any
	add := func(query string, params ...any) {
		sources = append(sources, "SELECT key FROM ("+query+" LIMIT ?) jump_input")
		args = append(args, params...)
		args = append(args, tallyOnlyBudget+1)
	}
	cutoff := c.now().Add(-time.Hour).Unix()
	if shape.staged {
		// The release cut (tally_pending.go): the pending rows due by now
		// and the settled titles released within the hour.
		arms, armArgs := c.pendingArms(shape.types, c.config().ShowUpcomingMovies)
		for _, arm := range arms {
			n := strings.Count(arm, "?")
			add(arm, armArgs[:n]...)
			armArgs = armArgs[n:]
		}
	}
	for _, typ := range shape.types {
		gate, hidden := f.MovieGateCutoff, f.HiddenMovieSeq
		if typ == string(core.TypeShow) {
			gate, hidden = f.ShowGateCutoff, f.HiddenShowSeq
		}
		from := cutoff
		if f.GatePolicy != "" && gate != 0 {
			from = min(from, gate)
		}
		if shape.staged {
			if from < cutoff {
				// The gate's evidence window up to the hour pendingArms reads.
				add(`SELECT key FROM catalog_titles`+c.indexedBy("catalog_plex_shelf_order")+` WHERE type=? AND released_ts>? AND released_ts<=? ORDER BY released_ts DESC,key`, typ, from, cutoff)
			}
		} else {
			add(`SELECT key FROM catalog_titles`+c.indexedBy("catalog_plex_shelf_order")+` WHERE type=? AND released_ts>? ORDER BY released_ts DESC,key`, typ, from)
		}
		if hidden != 0 {
			add(`SELECT rating_key AS key FROM availability_hidden`+c.indexedBy("availability_hidden_toseq")+` WHERE kind=? AND to_seq>? ORDER BY to_seq,rating_key`, typ, hidden)
		}
		if f.ManualLibraryID != 0 {
			add(`SELECT key FROM catalog_titles`+c.indexedBy("catalog_manual_titles_by_type")+` WHERE type=? AND manual_type<>'' ORDER BY key`, typ)
		}
	}
	if shape.airedShows {
		// The "has aired" gate's series (tallyUnsettled): before every
		// unaired series is marked, more than the budget on any library
		// with announced series, and the listing counts directly.
		arms, armArgs := c.airedArms(shape, f)
		for _, arm := range arms {
			n := strings.Count(arm, "?")
			add(arm, armArgs[:n]...)
			armArgs = armArgs[n:]
		}
	}
	keys := append(append([]core.RatingKey{}, f.ExcludeKeys...), f.AvailabilityKeepKeys...)
	if c.playbackPins.Load() != nil {
		pins := c.pinSnapshot(ctx)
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
	types := shape.types
	if shape.unaired {
		types = append(slices.Clone(types), tallyUnairedType)
	}
	sqlite := store.DialectOf(c.db) == store.SQLite
	var summaryReady, rawPending string
	deltaCount := `COUNT(*)`
	deltaSource := "catalog_facet_tally_delta"
	rawLimit := "?"
	if sqlite {
		// One read snapshot chooses the source. The raw branch's LIMIT 0
		// keeps its row work out of reads once the summary is ready.
		summaryReady = `jump_summary_ready AS MATERIALIZED (
 SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE ` + jumpDeltaMigrationKey + `) AS ready
 ), `
		rawLimit = `CASE WHEN (SELECT ready FROM jump_summary_ready) THEN 0 ELSE ? END`
		rawPending = `,1 AS pending`
		deltaCount = `COALESCE(SUM(pending),0)`
		deltaSource += c.indexedBy("catalog_facet_tally_delta_dims")
	}
	for _, typ := range types {
		d := "d"
		if typ == tallyUnairedType {
			d = "-d"
		}
		if sqlite {
			deltas = append(deltas, `SELECT value,`+d+` AS d,pending FROM catalog_jump_delta
 WHERE type=? AND (SELECT ready FROM jump_summary_ready)`)
			args = append(args, typ)
		}
		deltas = append(deltas, `SELECT value,`+d+` AS d`+rawPending+` FROM (
 SELECT value,d FROM `+deltaSource+`
 WHERE type=? AND facet='first' ORDER BY value,rating_rank LIMIT `+rawLimit+`) jump_type_delta`)
		args = append(args, typ, tallyOnlyBudget+1)
	}
	bucket := jumpBucketSQL("t.")
	query := summaryReady + `jump_delta AS MATERIALIZED (
 ` + strings.Join(deltas, ` UNION ALL `) + `
 ), jump_exact AS MATERIALIZED (
 SELECT ready AND (SELECT ` + deltaCount + ` FROM jump_delta)<=? AS exact FROM jump_ready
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
	if shape.unaired {
		udims, uargs := shape.unairedDims(dims, dimArgs)
		query += `
 UNION ALL SELECT value,-n FROM catalog_facet_tally WHERE ` + udims + ` AND (SELECT exact FROM jump_exact)`
		args = append(args, uargs...)
	}
	query += `
 UNION ALL SELECT ` + bucket + `, (CASE WHEN ` + where + ` THEN 1 ELSE 0 END) - (CASE WHEN ` + member + ` THEN 1 ELSE 0 END)` + shape.unairedTerm(member) + `
 FROM ` + c.jumpTitleLookup("jump_recheck r", "(SELECT exact FROM jump_exact)") + `
 ) s GROUP BY value HAVING SUM(n)>0
 )`
	args = append(args, whereArgs...)
	return query, append(append(args, memberArgs...), shape.unairedArgs(memberArgs)...)
}

func (c *Catalog) jumpTally(ctx context.Context, f core.Filter) ([]core.FacetValue, bool, error) {
	shape, ok := c.jumpShape(f)
	if !ok || shape.first != nil {
		return []core.FacetValue{}, false, nil
	}
	inputs, args, ok := c.jumpCorrectionInputs(ctx, shape, f)
	if !ok {
		return []core.FacetValue{}, false, nil
	}
	where, whereArgs, err := c.browseWhere(ctx, f)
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
	inputs, args, ok := c.jumpCorrectionInputs(ctx, shape, q.Filter)
	if !ok {
		return core.Page{}, core.ErrNotAvailable
	}
	where, whereArgs, err := c.browseWhere(ctx, q.Filter)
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
