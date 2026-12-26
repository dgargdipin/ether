package pluginitems

import (
	"context"
	"database/sql"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/store"
)

type facetNumberTally struct {
	lib                core.LibraryID
	level, kind, field string
}

func numericTally(lib core.LibraryID, level, field, fieldType, baseType string) facetNumberTally {
	t := facetNumberTally{lib: lib, level: level}
	if base, ok := libraryfilter.SplitDateDecadeFacet(field); ok && baseType == "date" {
		t.kind, t.field = "date-decade", base
		return t
	}
	switch field {
	case "year", "rating", "released":
		t.kind = field
		return t
	case "decade":
		if fieldType == "" {
			t.kind = "decade"
			return t
		}
	}
	switch fieldType {
	case "int", "float", "date", "duration":
		t.kind, t.field = fieldType, field
	}
	return t
}

const numericTallyScope = "library_id=? AND level=? AND kind=? AND field=?"

func (t facetNumberTally) args() []any {
	return []any{t.lib, t.level, t.kind, t.field}
}

func (t facetNumberTally) label(key int64) FacetBucket {
	id := strconv.FormatInt(key, 10)
	switch t.kind {
	case "float", "rating":
		id = numericFacetLabel(facetKeyFloat(key))
	case "decade", "date-decade":
		return FacetBucket{ID: id, Label: id + "s"}
	case "duration":
		b := libraryfilter.DurationBucketDefs[key]
		return FacetBucket{ID: b.ID, Label: b.Label}
	}
	return FacetBucket{ID: id, Label: id}
}

type facetNumberRow struct {
	key   int64
	count int
}

// Numeric labels have one or two digit words. A longer prefix implies any
// shorter prefix of the same word, so retain only independent prefixes.
func numericFacetSearchPrefixes(terms []string) []string {
	prefixes := make([]string, 0, len(terms))
	for _, term := range terms {
		if strings.Trim(term, "0123456789") != "" {
			return nil
		}
		implied := false
		for _, other := range terms {
			if len(other) > len(term) && strings.HasPrefix(other, term) {
				implied = true
				break
			}
		}
		if !implied {
			prefixes = append(prefixes, term)
		}
	}
	if len(prefixes) > 2 {
		return nil
	}
	slices.Sort(prefixes)
	return prefixes
}

// Select at most two disjoint word ranges. The upper bound follows all
// ASCII digits under both engines' bytewise collation.
func numericFacetWordRange(word, prefix string) (string, []any) {
	return word + "<>'' AND " + word + ">=? AND " + word + "<?", []any{prefix, prefix + ":"}
}

func (t facetNumberTally) search(ctx context.Context, db queryer, order string, terms []string, offset, limit int) ([]facetNumberRow, error) {
	prefixes := numericFacetSearchPrefixes(terms)
	if len(prefixes) == 0 {
		return nil, nil
	}
	const scoped = "SELECT bucket,cnt FROM plugin_facet_number_count WHERE " + numericTallyScope + " AND "
	first, firstArgs := numericFacetWordRange("search_a", prefixes[0])
	second, secondArgs := numericFacetWordRange("search_b", prefixes[0])
	args := append(t.args(), firstArgs...)
	var query string
	if len(prefixes) == 1 {
		query = scoped + first + " UNION ALL " + scoped + second + " AND NOT (" + first + ")"
		args = append(args, t.args()...)
		args = append(args, secondArgs...)
		args = append(args, firstArgs...)
	} else {
		otherFirst, otherFirstArgs := numericFacetWordRange("search_a", prefixes[1])
		otherSecond, otherSecondArgs := numericFacetWordRange("search_b", prefixes[1])
		query = scoped + first + " AND " + otherSecond + " UNION ALL " + scoped + second + " AND " + otherFirst
		args = append(args, otherSecondArgs...)
		args = append(args, t.args()...)
		args = append(args, secondArgs...)
		args = append(args, otherFirstArgs...)
	}
	return t.fetchPage(ctx, db, query+" ORDER BY "+order+" LIMIT ? OFFSET ?",
		append(args, limit, offset), nil, 0, limit)
}

func (t facetNumberTally) page(ctx context.Context, db queryer, order string, terms []string, offset, limit int) ([]facetNumberRow, error) {
	exactNumeric := t.kind == "int" || t.kind == "float"
	if len(terms) > 0 && exactNumeric {
		return t.search(ctx, db, order, terms, offset, limit)
	}
	const scoped = "SELECT bucket,cnt FROM plugin_facet_number_count WHERE " + numericTallyScope
	query := scoped
	args := t.args()
	if offset > 0 && exactNumeric {
		byCount := order == "cnt DESC, bucket ASC"
		start, frequency, remainder, found, err := t.seekBlock(ctx, db, byCount, offset)
		if err != nil || !found {
			return nil, err
		}
		if byCount {
			first, err := t.fetchPage(ctx, db, scoped+" AND cnt=? AND bucket>=? ORDER BY bucket LIMIT ? OFFSET ?",
				append(t.args(), frequency, start, limit, remainder), nil, 0, limit)
			if err != nil || len(first) == limit {
				return first, err
			}
			rest, err := t.fetchPage(ctx, db, scoped+" AND cnt<? ORDER BY "+order+" LIMIT ?",
				append(t.args(), frequency, limit-len(first)), nil, 0, limit-len(first))
			return append(first, rest...), err
		}
		query += " AND bucket>=?"
		args = append(args, start)
		offset = remainder
	}
	query += " ORDER BY " + order
	if len(terms) == 0 {
		query += " LIMIT ? OFFSET ?"
		args = append(args, limit, offset)
		offset = 0
	}
	return t.fetchPage(ctx, db, query, args, terms, offset, limit)
}

func (t facetNumberTally) fetchPage(ctx context.Context, db queryer, query string, args []any, terms []string, offset, limit int) ([]facetNumberRow, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]facetNumberRow, 0, min(limit, 51))
	for rows.Next() {
		var row facetNumberRow
		if err := rows.Scan(&row.key, &row.count); err != nil {
			return nil, err
		}
		if len(terms) > 0 {
			label := t.label(row.key)
			if !foldedWordsMatch(label.Label, terms) && !foldedWordsMatch(label.ID, terms) {
				continue
			}
		}
		if offset > 0 {
			offset--
			continue
		}
		result = append(result, row)
		if len(result) == limit {
			break
		}
	}
	return result, rows.Err()
}

type tallyFacetBucket struct {
	FacetBucket
	lo, hi int64
	ref    string
}

func (t facetNumberTally) value(row facetNumberRow) tallyFacetBucket {
	b := t.label(row.key)
	b.Count = row.count
	return tallyFacetBucket{FacetBucket: b, lo: row.key, hi: row.key}
}

func (t facetNumberTally) summary(ctx context.Context, db queryer) ([]tallyFacetBucket, error) {
	return t.summaryWithRangeCounts(ctx, db, t.rangeCounts)
}

func (t facetNumberTally) summaryWithRangeCounts(ctx context.Context, db queryer, rangeCounts func(context.Context, queryer, []tallyFacetBucket) error) ([]tallyFacetBucket, error) {
	exactLimit, order := 51, "bucket ASC"
	switch t.kind {
	case "duration":
		exactLimit = len(libraryfilter.DurationBucketDefs)
	case "date", "released":
		exactLimit, order = 9000, "bucket DESC"
	case "decade", "date-decade":
		exactLimit, order = 900, "bucket DESC"
	}
	rows, err := t.page(ctx, db, order, nil, 0, exactLimit)
	if err != nil {
		return nil, err
	}
	if exactLimit != 51 || len(rows) < exactLimit {
		out := make([]tallyFacetBucket, 0, len(rows))
		for _, row := range rows {
			out = append(out, t.value(row))
		}
		if t.kind == "year" {
			slices.Reverse(out)
		}
		return out, nil
	}

	maximum, err := t.page(ctx, db, "bucket DESC", nil, 0, 1)
	if err != nil || len(maximum) == 0 {
		return nil, err
	}
	buckets := t.ranges(rows[0].key, maximum[0].key)
	if err := rangeCounts(ctx, db, buckets); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(buckets, func(b tallyFacetBucket) bool { return b.Count == 0 }), nil
}

func (t facetNumberTally) ranges(minKey, maxKey int64) []tallyFacetBucket {
	floating := t.kind == "rating" || t.kind == "float"
	var ranges []FacetBucket
	if floating {
		ranges = floatFacetRanges(facetKeyFloat(minKey), facetKeyFloat(maxKey))
	} else {
		ranges = intFacetRanges(minKey, maxKey)
	}
	buckets := make([]tallyFacetBucket, len(ranges))
	for i, r := range ranges {
		var lo, hi int64
		if floating {
			parsed, _ := libraryfilter.ParseFloatRange(r.ID)
			lo = facetFloatKey(parsed.Lo)
			highValue := parsed.Hi
			if !parsed.HiInc {
				highValue = math.Nextafter(highValue, math.Inf(-1))
			}
			hi = facetFloatKey(highValue)
		} else {
			parsed, _ := libraryfilter.ParseIntRange(r.ID)
			lo, hi = parsed.Lo, parsed.Hi
		}
		lo, hi = max(lo, minKey), min(hi, maxKey)
		buckets[i] = tallyFacetBucket{FacetBucket: r, lo: lo, hi: hi}
	}
	return buckets
}

func (t facetNumberTally) rangeCounts(ctx context.Context, db queryer, buckets []tallyFacetBucket) error {
	var tuples []string
	var args []any
	for idx, b := range buckets {
		tuples = append(tuples, "(CAST(? AS INTEGER), CAST(? AS BIGINT), CAST(? AS BIGINT))")
		args = append(args, idx, b.lo, b.hi)
	}
	if len(tuples) == 0 {
		return nil
	}
	// At most two partial blocks need exact key scans. Whole blocks
	// contribute their stored item counts regardless of their cardinality.
	query := "WITH wanted(idx,lo,hi) AS (VALUES " + strings.Join(tuples, ",") + `), bounds AS MATERIALIZED (
	SELECT w.*,
		(SELECT MIN(b.start_key) FROM plugin_facet_number_block b
		 WHERE ` + numericTallyScope + ` AND b.frequency=0 AND b.start_key>w.lo AND b.start_key<=w.hi) AS first_whole,
		(SELECT MAX(b.start_key) FROM plugin_facet_number_block b
		 WHERE ` + numericTallyScope + ` AND b.frequency=0 AND b.start_key<=w.hi) AS tail
	FROM wanted w
)
SELECT idx,COALESCE((
	SELECT SUM(c.cnt) FROM plugin_facet_number_count c
	WHERE ` + numericTallyScope + ` AND c.bucket BETWEEN w.lo AND
		CASE WHEN w.first_whole IS NULL THEN w.hi ELSE w.first_whole-1 END
),0) + CASE WHEN w.first_whole IS NULL THEN 0 ELSE COALESCE((
	SELECT SUM(b.weight) FROM plugin_facet_number_block b
	WHERE ` + numericTallyScope + ` AND b.frequency=0 AND b.start_key>=w.first_whole AND b.start_key<w.tail
),0) + COALESCE((
	SELECT SUM(c.cnt) FROM plugin_facet_number_count c
	WHERE ` + numericTallyScope + ` AND c.bucket BETWEEN w.tail AND w.hi
),0) END FROM bounds w`
	for i := 0; i < 5; i++ {
		args = append(args, t.args()...)
	}
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var idx, count int
		if err := rows.Scan(&idx, &count); err != nil {
			return err
		}
		buckets[idx].Count = count
	}
	return rows.Err()
}

func (t facetNumberTally) newestRefs(ctx context.Context, db queryer, buckets []tallyFacetBucket) ([]core.ItemRef, error) {
	refs := make([]core.ItemRef, len(buckets))
	var tuples []string
	var args []any
	for i, bucket := range buckets {
		if bucket.ref != "" {
			refs[i] = core.ItemRef(bucket.ref)
			continue
		}
		tuples = append(tuples, "(CAST(? AS INTEGER), CAST(? AS BIGINT), CAST(? AS BIGINT))")
		args = append(args, i, bucket.lo, bucket.hi)
	}
	if len(tuples) == 0 {
		return refs, nil
	}
	const scoped = "SELECT item_ref FROM plugin_facet_number_member WHERE kind<>'release-second' AND " + numericTallyScope
	const newest = " ORDER BY released DESC,added_at DESC,year DESC,item_ref LIMIT 1"
	query := "WITH wanted(idx,lo,hi) AS (VALUES " + strings.Join(tuples, ",") + `)
SELECT w.idx,CASE WHEN w.lo=w.hi THEN (` + scoped + ` AND bucket=w.lo` + newest + `)
	ELSE (` + scoped + ` AND bucket BETWEEN w.lo AND w.hi` + newest + `) END FROM wanted w`
	args = append(args, t.args()...)
	rows, err := db.QueryContext(ctx, query, append(args, t.args()...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var i int
		var ref sql.NullString
		if err := rows.Scan(&i, &ref); err != nil {
			return nil, err
		}
		if !ref.Valid {
			return nil, sql.ErrNoRows
		}
		refs[i] = core.ItemRef(ref.String)
	}
	return refs, rows.Err()
}

func (s *Service) numericTallyBuckets(ctx context.Context, tally facetNumberTally, policy *libraryfilter.Filter) ([]FacetBucket, error) {
	visibility, visArgs, err := s.numericFacetVisibility(ctx, tally.lib, policy)
	if err != nil {
		return nil, err
	}
	reader := s.catalogueReader(ctx)
	var buckets []tallyFacetBucket
	if policy.Passive() {
		buckets, err = tally.summary(ctx, reader)
	} else {
		buckets, _, err = numericViewerBuckets(ctx, reader, store.DialectOf(s.db), tally, visibility, visArgs, true)
	}
	if err != nil {
		return nil, err
	}
	result := make([]FacetBucket, 0, len(buckets))
	for _, b := range buckets {
		result = append(result, b.FacetBucket)
	}
	return result, nil
}

func (s *Service) numericTallyCollections(ctx context.Context, tally facetNumberTally, policy *libraryfilter.Filter, byName bool, terms []string, offset, limit int) (FacetCollectionsPage, error) {
	visibility, visArgs, err := s.numericFacetVisibility(ctx, tally.lib, policy)
	if err != nil {
		return FacetCollectionsPage{}, err
	}
	reader := s.catalogueReader(ctx)
	var buckets []tallyFacetBucket
	incomplete := false
	switch {
	case !policy.Passive(), tally.kind == "year", tally.kind == "rating", tally.kind == "duration":
		exactPage := tally.kind == "int" || tally.kind == "float"
		if policy.Passive() {
			buckets, err = tally.summary(ctx, reader)
		} else {
			buckets, incomplete, err = numericViewerBuckets(ctx, reader, store.DialectOf(s.db), tally, visibility, visArgs, !exactPage)
		}
		if err != nil {
			return FacetCollectionsPage{}, err
		}
		buckets = slices.DeleteFunc(buckets, func(b tallyFacetBucket) bool {
			return !foldedWordsMatch(b.Label, terms) && !foldedWordsMatch(b.ID, terms)
		})
		slices.SortStableFunc(buckets, func(a, b tallyFacetBucket) int {
			if !byName && a.Count != b.Count {
				if a.Count > b.Count {
					return -1
				}
				return 1
			}
			if exactPage {
				if a.lo < b.lo {
					return -1
				}
				if a.lo > b.lo {
					return 1
				}
				return 0
			}
			if facetNameLess(a.Label, b.Label) {
				return -1
			}
			if facetNameLess(b.Label, a.Label) {
				return 1
			}
			return 0
		})
		start := min(offset, len(buckets))
		buckets = buckets[start : start+min(limit+1, len(buckets)-start)]
	default:
		order := "bucket ASC"
		if !byName {
			order = "cnt DESC, bucket ASC"
		}
		rows, err := tally.page(ctx, reader, order, terms, offset, limit+1)
		if err != nil {
			return FacetCollectionsPage{}, err
		}
		for _, row := range rows {
			buckets = append(buckets, tally.value(row))
		}
	}

	more := len(buckets) > limit
	buckets = buckets[:min(len(buckets), limit)]
	refs, err := tally.newestRefs(ctx, reader, buckets)
	if err != nil {
		return FacetCollectionsPage{}, err
	}
	items, err := queryItemsByRef(ctx, reader, refs)
	if err != nil {
		return FacetCollectionsPage{}, err
	}
	byRef := make(map[core.ItemRef]core.KindItem, len(items))
	for _, item := range items {
		byRef[item.Ref] = item
	}
	out := FacetCollectionsPage{Items: make([]FacetCollection, len(buckets)), More: more, Incomplete: incomplete}
	for i, b := range buckets {
		out.Items[i] = FacetCollection{ID: b.ID, Label: b.Label, Count: b.Count, CountLowerBound: b.CountLowerBound}
		if item, ok := byRef[refs[i]]; ok {
			out.Items[i].NewestItem = &item
		}
	}
	return out, nil
}

func (s *Service) numericFacetVisibility(ctx context.Context, lib core.LibraryID, policy *libraryfilter.Filter) (string, []any, error) {
	if policy.Passive() {
		return "", nil, nil
	}
	return s.policySQLForViewer(ctx, lib, policy, false, core.CatalogViewerID(ctx))
}

// numericViewerBuckets applies viewer rules after a fixed-size indexed probe.
// The newest candidate order provides the most recent visible representative
// for each discovered bucket. Counts from a truncated probe are lower bounds.
func numericViewerBuckets(ctx context.Context, db queryer, dialect store.Dialect, tally facetNumberTally, visibility string, visArgs []any, summary bool) ([]tallyFacetBucket, bool, error) {
	const maxCandidates = 5000
	join := "FROM candidates c CROSS JOIN plugin_items i WHERE i.item_ref=c.item_ref"
	if dialect == store.Postgres {
		join = "FROM candidates c CROSS JOIN LATERAL (SELECT * FROM plugin_items WHERE item_ref=c.item_ref LIMIT 1) i"
	}
	query := `WITH candidates AS MATERIALIZED (
SELECT item_ref,bucket,released,added_at,year FROM plugin_facet_number_member
WHERE kind<>'release-second' AND ` + numericTallyScope + `
ORDER BY released DESC,added_at DESC,year DESC,item_ref LIMIT ?
)
SELECT c.item_ref,c.bucket,CASE WHEN (` + visibility + `) THEN 1 ELSE 0 END
` + join + `
ORDER BY c.released DESC,c.added_at DESC,c.year DESC,c.item_ref`
	args := append(tally.args(), maxCandidates+1)
	rows, err := db.QueryContext(ctx, query, append(args, visArgs...)...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	type candidate struct {
		ref string
		key int64
	}
	visible := make([]candidate, 0, maxCandidates)
	values := make(map[int64]*tallyFacetBucket)
	examined := 0
	incomplete := false
	for rows.Next() {
		examined++
		if examined > maxCandidates {
			incomplete = true
			break
		}
		var c candidate
		var shown int
		if err := rows.Scan(&c.ref, &c.key, &shown); err != nil {
			return nil, false, err
		}
		if shown == 0 {
			continue
		}
		visible = append(visible, c)
		b := values[c.key]
		if b == nil {
			value := tally.value(facetNumberRow{key: c.key})
			value.ref = c.ref
			b = &value
			values[c.key] = b
		}
		b.Count++
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	buckets := make([]tallyFacetBucket, 0, len(values))
	for _, b := range values {
		b.CountLowerBound = incomplete
		buckets = append(buckets, *b)
	}
	slices.SortFunc(buckets, func(a, b tallyFacetBucket) int {
		switch {
		case a.lo < b.lo:
			return -1
		case a.lo > b.lo:
			return 1
		default:
			return 0
		}
	})
	rangesEnabled := tally.kind == "int" || tally.kind == "float" || tally.kind == "rating" || tally.kind == "year"
	if summary && len(buckets) > 50 && rangesEnabled {
		ranges := tally.ranges(buckets[0].lo, buckets[len(buckets)-1].hi)
		for _, c := range visible {
			for i := range ranges {
				b := &ranges[i]
				if c.key >= b.lo && c.key <= b.hi {
					if b.Count == 0 {
						b.ref = c.ref
					}
					b.Count++
					b.CountLowerBound = incomplete
					break
				}
			}
		}
		buckets = slices.DeleteFunc(ranges, func(b tallyFacetBucket) bool { return b.Count == 0 })
	} else if summary {
		switch tally.kind {
		case "year", "date", "released", "decade", "date-decade":
			slices.Reverse(buckets)
		}
	}
	return buckets, incomplete, nil
}
