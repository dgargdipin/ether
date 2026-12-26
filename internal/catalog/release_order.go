package catalog

import (
	"cmp"
	"context"
	"database/sql"
	"math"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type browseSortRow struct {
	key    core.RatingKey
	values []any
}

func compareBrowseSortRows(a, b browseSortRow, specs []core.SortSpec) int {
	for i, spec := range specs {
		if i == 0 {
			if n := compareBrowseValue(a.values[i], b.values[i], spec); n != 0 {
				return n
			}
		} else if n := compareSQL(a.values[i], b.values[i]); n != 0 {
			if spec.Desc {
				return -n
			}
			return n
		}
	}
	if specs[0].Sort == core.SortReleased {
		return core.CompareReleaseKeys(a.key, b.key, specs[0].Desc)
	}
	return cmp.Compare(a.key, b.key)
}

func browseKeyOrder(alias string, q core.BrowseQuery) string {
	if q.Sort == core.SortKey {
		return ""
	}
	if q.Sort == core.SortReleased && !q.Desc {
		return ", " + alias + ".key DESC"
	}
	return ", " + alias + ".key ASC"
}

// ratingKeyPageHint keeps SQLite on the rowid order for the page read.
func (c *Catalog) ratingKeyPageHint() string {
	if store.DialectOf(c.db) == store.SQLite {
		return " NOT INDEXED"
	}
	return ""
}

// ratingKeyPageSQL visits only keys before OFFSET and hydrates the selected page.
func (c *Catalog) ratingKeyPageSQL(alias, from, where string, desc bool) string {
	dir := " ASC"
	if desc {
		dir = " DESC"
	}
	key := alias + ".key"
	if store.DialectOf(c.db) == store.Postgres {
		where += " AND CAST(" + key + " AS NUMERIC)>0"
	}
	return "SELECT " + prefixedCols("result") + " FROM (SELECT " + key + " AS page_key FROM " + from +
		" WHERE " + where + " ORDER BY " + key + dir + " LIMIT ? OFFSET ?) p" +
		" JOIN catalog_titles result ON result.key=p.page_key ORDER BY p.page_key" + dir
}

// releasePage reads only a bounded prefix from each media type. Mixed browse
// admits movies and shows, each with its own run of the existing type index.
func (c *Catalog) releasePage(ctx context.Context, q core.BrowseQuery, alias, where string, args, after []any, offset, limit int) ([]core.Title, error) {
	keys, err := c.releasePageKeys(ctx, q, alias, where, args, after, offset, limit)
	if err != nil {
		return nil, err
	}
	sqlGated := q.Filter.Type != core.TypeSeason || ownedLibrarySource(q.Filter)
	return c.titlesInKeyOrderMode(ctx, keys, sqlGated)
}

func (c *Catalog) releasePageKeys(ctx context.Context, q core.BrowseQuery, alias, where string, args, after []any, offset, limit int) ([]core.RatingKey, error) {
	f := q.Filter
	// A sparse share may never fill a page. Walking the release index to
	// exhaustion probes the same live policy for every unrelated movie.
	// Only take the name-index path when unknown dates cannot be admitted.
	if store.DialectOf(c.db) == store.Postgres && alias == "t" && f.Type == core.TypeMovie &&
		q.Desc && len(q.SecondarySorts) == 0 && len(after) == 0 && q.AfterKey == 0 &&
		len(f.IncludeCollectionNames) > 0 && !f.SearchVisibility && !ownedLibrarySource(f) &&
		len(f.CatalogueSources) == 0 && !f.LocalOnly && !f.LocalFileAdded &&
		(c.playbackPins.Load() == nil || len(c.pinSnapshot(ctx).keys) == 0) {
		cte, bind := c.postgresReleasedMovieKeys(f.IncludeCollectionNames)
		// Keep the original predicate, including the viewer's live restrictions.
		query := cte + `
			SELECT hit.key FROM recent_labelled candidate
			CROSS JOIN LATERAL (
				SELECT t.key, t.released_ts FROM catalog_titles t
				WHERE t.key=candidate.key AND ` + where + ` OFFSET 0
			) hit
			ORDER BY (hit.released_ts=0), hit.released_ts DESC, hit.key ASC LIMIT ? OFFSET ?`
		bind = append(bind, args...)
		rows, err := store.QueryRead(ctx, c.sqliteCatalogueReader(ctx), query, append(bind, limit, offset)...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var keys []core.RatingKey
		for rows.Next() {
			var key int64
			if err := rows.Scan(&key); err != nil {
				return nil, err
			}
			keys = append(keys, core.RatingKey(key))
		}
		return keys, rows.Err()
	}
	specs := append([]core.SortSpec{{Sort: core.SortReleased, Desc: q.Desc}}, q.SecondarySorts...)
	types := []core.MediaType{q.Filter.Type}
	if q.Filter.Type == "" {
		types = []core.MediaType{core.TypeMovie, core.TypeShow}
	}
	var all []browseSortRow
	for _, typ := range types {
		rows, err := c.releaseKeys(ctx, alias, where, args, typ, specs, after, q.AfterKey, min(offset, math.MaxInt-limit)+limit)
		if err != nil {
			return nil, err
		}
		all = append(all, rows...)
	}
	if offset >= len(all) {
		return nil, nil
	}
	if len(types) > 1 {
		slices.SortFunc(all, func(a, b browseSortRow) int { return compareBrowseSortRows(a, b, specs) })
	}
	end := offset + min(limit, len(all)-offset)
	keys := make([]core.RatingKey, 0, end-offset)
	for _, row := range all[offset:end] {
		keys = append(keys, row.key)
	}
	return keys, nil
}

type releaseRange struct {
	consoleSeekRange
	fixedDate bool
}

// releaseRanges returns disjoint spans in page order. Negative Unix times
// are valid dates, so a dated scan has a range on either side of zero.
func releaseRanges(columns []string, specs []core.SortSpec, after []any, keyColumn string, key core.RatingKey) []releaseRange {
	date := columns[0]
	segments := core.ReleaseDateRanges(specs[0].Desc)
	segment := func(op string) releaseRange {
		return releaseRange{consoleSeekRange: consoleSeekRange{predicate: " AND " + date + op}, fixedDate: op == "=0"}
	}
	if len(after) == 0 {
		return []releaseRange{segment(segments[0]), segment(segments[1]), segment(segments[2])}
	}

	// Lexicographic continuation starts with the narrowest equality
	// prefix (the key tie) and ends at the first different release date.
	seeks := browseSeekRanges(columns, specs, after, keyColumn, !specs[0].Desc, key)
	timestamp := after[0].(int64)
	var spans []releaseRange
	for i := len(seeks) - 1; i > 0; i-- {
		spans = append(spans, releaseRange{consoleSeekRange: seeks[i], fixedDate: true})
	}
	if timestamp == 0 {
		return spans
	}
	sign := ">0"
	if timestamp < 0 {
		sign = "<0"
	}
	if sign == segments[0] {
		// Only the range that crosses zero needs a second bound.
		seeks[0].predicate += " AND " + date + sign
	}
	spans = append(spans, releaseRange{consoleSeekRange: seeks[0]})
	if sign == segments[0] {
		spans = append(spans, segment(segments[1]))
	}
	return append(spans, segment("=0"))
}

func (c *Catalog) releaseKeys(ctx context.Context, alias, where string, args []any, typ core.MediaType, specs []core.SortSpec, after []any, key core.RatingKey, limit int) ([]browseSortRow, error) {
	columns := make([]string, len(specs))
	for i, spec := range specs {
		columns[i] = browseSortColumn(alias, typ, spec.Sort)
	}
	keyColumn := alias + ".key"
	dateOrder := columns[0] + " ASC"
	if specs[0].Desc {
		dateOrder = columns[0] + " DESC"
	}
	ties := browseSecondaryOrder(alias, typ, specs[1:]) + browseKeyOrder(alias, core.BrowseQuery{Sort: core.SortReleased, Desc: specs[0].Desc})
	from := "catalog_titles " + alias + c.indexedBy("catalog_plex_shelf_order")
	query := c.db.QueryContext
	if store.DialectOf(c.db) == store.Postgres && len(specs) == 1 {
		// A bitmap scan and sort can exhaust a date segment before LIMIT.
		// Prefer an ordered scan for scalar release pages. Scope the planner
		// setting to this read so other queries can still choose a sort.
		tx, err := c.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, "SET LOCAL enable_sort = off"); err != nil {
			return nil, err
		}
		query = tx.QueryContext
	}
	var result []browseSortRow
	for _, span := range releaseRanges(columns, specs, after, keyColumn, key) {
		order := dateOrder + ties
		if span.fixedDate {
			// The date equality lets either direction order directly by key.
			order = strings.TrimPrefix(ties, ", ")
		}
		a := append(append([]any{}, args...), string(typ))
		a = append(a, span.args...)
		a = append(a, limit-len(result))
		rows, err := query(ctx, "SELECT "+keyColumn+","+strings.Join(columns, ",")+" FROM "+from+
			" WHERE "+where+" AND "+alias+".type=?"+span.predicate+" ORDER BY "+order+" LIMIT ?", a...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			r := browseSortRow{values: make([]any, len(specs))}
			dest := []any{&r.key}
			for i := range r.values {
				dest = append(dest, &r.values[i])
			}
			if err := rows.Scan(dest...); err != nil {
				rows.Close()
				return nil, err
			}
			result = append(result, r)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		if len(result) == limit {
			break
		}
	}
	return result, nil
}
