package pluginitems

import (
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/store"
)

// The read side of the shelf admission guardrails.
//
//   - TestShelfAdmissionMatchesExactPredicate: a page read from the index is
//     the page the exact predicate returns, for every shape a shelf asks for,
//     before and after the catalogue changes.
//   - TestShelfAdmissionCollectionReadPlan: a collection shelf walks its
//     ordered index range first and stops after a page.
//   - TestShelfAdmissionSelectiveFacetReadBound: a shelf with a facet filter
//     reads a number of rows bounded by the page, at one size and at ten times
//     that size.
//
// The fixture is in shelf_guardrail_test.go.

const (
	// A page reads the policy's state and cells, a few tallies and its page
	// statements, whatever the library holds.
	shelfGuardBrowseStatements = 24
	shelfGuardBrowseRows       = 2*(shelfGuardPage+1) + 32
)

type shelfGuardShape struct {
	name    string
	q       BrowseQuery
	indexed bool // the index serves this page
}

// shelfGuardIndexed reports whether a page statement read the shelf index.
func shelfGuardIndexed(stats *store.QueryStats) bool {
	return slices.ContainsFunc(stats.Statements(), func(statement store.StatementStat) bool {
		return strings.Contains(statement.SQL, "plugin_shelf_entry a") || strings.Contains(statement.SQL, "plugin_shelf_posting a")
	})
}

// shelfGuardIDs names what a page shows: a film, or one reel of a film that
// a collection view picked on its own.
func shelfGuardIDs(items []core.KindItem) []string {
	ids := make([]string, len(items))
	for i, item := range items {
		ids[i] = item.ID
		if at := strings.Index(item.Title, " reel "); at >= 0 {
			ids[i] += item.Title[at:]
		}
	}
	return ids
}

// facet adds a filter on one facet to a query.
func (g *shelfGuard) facet(q BrowseQuery, key string, values ...string) BrowseQuery {
	facets := maps.Clone(q.Facets)
	if facets == nil {
		facets = make(map[string][]string)
	}
	facets[key] = values
	q.Facets = facets
	return q
}

// read returns the ids on up to n pages of q, the number of pages that held
// items, and how many of those came from the index. A page read never
// writes, whichever way it is served.
func (g *shelfGuard) read(q BrowseQuery, n int) (ids []string, indexed, pages int) {
	g.t.Helper()
	for range n {
		ctx, stats := store.WithQueryStats(g.ctx)
		page, err := g.s.Browse(ctx, q)
		if err != nil {
			g.t.Fatal(err)
		}
		if stats.Writes() != 0 || stats.WriteTransactions() != 0 {
			g.t.Fatalf("a page read wrote: %d statements in %d transactions", stats.Writes(), stats.WriteTransactions())
		}
		if len(page.Items) > 0 {
			pages++
			if shelfGuardIndexed(stats) {
				indexed++
			}
		}
		ids = append(ids, shelfGuardIDs(page.Items)...)
		if page.NextCursor == "" {
			break
		}
		q.Cursor = page.NextCursor
	}
	return ids, indexed, pages
}

// requireSameAsExact reads every shape from the index and again with the
// exact predicate, and requires the same items in the same order. It returns
// what each shape showed.
func (g *shelfGuard) requireSameAsExact(shapes []shelfGuardShape, pages int) [][]string {
	g.t.Helper()
	g.requireBuilt()
	fromIndex := make([][]string, len(shapes))
	for i, shape := range shapes {
		ids, indexed, read := g.read(shape.q, pages)
		if shape.indexed && indexed != read || !shape.indexed && indexed != 0 {
			g.t.Fatalf("%s: %d of %d pages came from the index, want indexed=%t", shape.name, indexed, read, shape.indexed)
		}
		fromIndex[i] = ids
	}
	// A mark makes every reader of the library use the exact predicate.
	g.exec("INSERT INTO plugin_shelf_admission_dirty(library_id,item_ref) VALUES(?,?)", shelfGuardLibrary, "pk:none")
	for i, shape := range shapes {
		exact, indexed, _ := g.read(shape.q, pages)
		if indexed != 0 {
			g.t.Fatalf("%s: read from an index that has marks", shape.name)
		}
		if !slices.Equal(fromIndex[i], exact) {
			g.t.Fatalf("%s: the index and the exact predicate disagree\nindex: %v\nexact: %v", shape.name, fromIndex[i], exact)
		}
	}
	// Online work consumes the mark: it names no item, so nothing is written.
	g.s.submitShelfWork(shelfGuardLibrary)
	g.drain()
	g.requireBuilt()
	return fromIndex
}

type shelfGuardStatement struct {
	query string
	args  []any
}

// statements builds the page statements Browse runs for q, in order, without
// running them, and the plan they come from.
func (g *shelfGuard) statements(q BrowseQuery) (browseQueryPlan, []shelfGuardStatement) {
	g.t.Helper()
	col, kind, desc, defaultDesc := parseBrowseSort(q)
	level := strings.TrimSpace(q.Level)
	tally, err := g.s.browseTallyProbe(g.ctx, q, "", level)
	if err != nil {
		g.t.Fatal(err)
	}
	if tally.totalExact && tally.total == 0 || tally.knownEmpty {
		return browseQueryPlan{empty: true}, nil
	}
	plan, err := g.s.buildBrowsePlan(g.ctx, q, "", level, col, kind, desc, defaultDesc, q.Limit, tally)
	if err != nil {
		g.t.Fatal(err)
	}
	if plan.empty {
		return plan, nil
	}
	var cursor browseCursor
	if q.Cursor != "" {
		if cursor, err = decodeBrowseCursor(q.Cursor); err != nil {
			g.t.Fatal(err)
		}
	}
	var spans []browseRange
	switch {
	case col == "released":
		spans = releaseBrowseRanges(plan, cursor, desc)
	case q.OrderedLibrary && q.CollectionID == 0 && (col == "added_at" || col == "sort_title"):
		spans = libraryBrowseRanges(plan, col, kind, cursor, desc)
	default:
		where, args := plan.baseWhere, slices.Clone(plan.baseArgs)
		if q.Cursor != "" {
			keyset, bind := q.browseKeyset(col, kind, desc, cursor)
			where, args = where+keyset, append(args, bind...)
		}
		spans = []browseRange{{where, args}}
	}
	out := make([]shelfGuardStatement, len(spans))
	for i, span := range spans {
		out[i].query, out[i].args = plan.pageSQLAndArgs(g.d == store.Postgres, prefixedItemCols("i."), span.where, span.args,
			browseOrderBy(col, desc), q.Limit+1)
	}
	if g.d == store.SQLite {
		// The statement the guard examines is the statement Browse runs.
		ctx, stats := store.WithQueryStats(g.ctx)
		if _, err := g.s.Browse(ctx, q); err != nil {
			g.t.Fatal(err)
		}
		if !slices.ContainsFunc(stats.Statements(), func(ran store.StatementStat) bool { return ran.SQL == out[0].query }) {
			g.t.Fatalf("Browse did not run the page statement the guard built:\n%s", out[0].query)
		}
	}
	return plan, out
}

// explain returns the plan of a page statement.
//
// On PostgreSQL the statement runs with sequential scans, sorts and the
// set-at-a-time joins priced out, and the plan carries the rows each node
// read. That shows whether the ordered index walk exists and what it costs.
// Which plan the planner prefers for a small table is its own choice, and
// not what this guards.
func (g *shelfGuard) explain(statement shelfGuardStatement) string {
	g.t.Helper()
	if g.d != store.Postgres {
		return explainSQLitePlan(g.t, g.ctx, g.db, statement.query, statement.args...)
	}
	if !g.analyzed {
		for _, table := range []string{"plugin_shelf_entry", "plugin_shelf_posting", "plugin_shelf_cell", "plugin_items", "plugin_collection_items"} {
			g.exec("ANALYZE " + table)
		}
		g.analyzed = true
	}
	tx, err := g.db.BeginTx(g.ctx, nil)
	if err != nil {
		g.t.Fatal(err)
	}
	defer tx.Rollback()
	for _, setting := range []string{"enable_seqscan", "enable_bitmapscan", "enable_sort", "enable_incremental_sort", "enable_hashjoin", "enable_mergejoin"} {
		if _, err := tx.ExecContext(g.ctx, "SET LOCAL "+setting+" = off"); err != nil {
			g.t.Fatal(err)
		}
	}
	rows, err := tx.QueryContext(g.ctx, "EXPLAIN (ANALYZE, COSTS OFF, TIMING OFF) "+statement.query, statement.args...)
	if err != nil {
		g.t.Fatal(err)
	}
	var lines []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			rows.Close()
			g.t.Fatal(err)
		}
		lines = append(lines, line)
	}
	if err := closeRows(rows); err != nil {
		g.t.Fatal(err)
	}
	return strings.Join(lines, "\n")
}

var shelfGuardIndexScan = regexp.MustCompile(`using (plugin_shelf_\w+) on plugin_shelf_\w+ a\b.*?rows=([0-9.]+) loops=([0-9]+)`)

// shelfGuardIndexRows reads a PostgreSQL plan: the shelf indexes it walks
// and the rows those walks returned.
func shelfGuardIndexRows(plan string) (indexes []string, rows float64) {
	for _, scan := range shelfGuardIndexScan.FindAllStringSubmatch(plan, -1) {
		each, _ := strconv.ParseFloat(scan[2], 64)
		loops, _ := strconv.ParseFloat(scan[3], 64)
		indexes = append(indexes, scan[1])
		rows += each * loops
	}
	return indexes, rows
}

// requireWalk fails unless a page statement reads the shelf index the way a
// page must: each arm seeks its own range of index, in the order of the page,
// and the items are looked up from the rows it yields. bound is the most rows
// the walks may read.
func (g *shelfGuard) requireWalk(name string, statement shelfGuardStatement, index, seek string, arms, bound int, collection bool) {
	g.t.Helper()
	plan := g.explain(statement)
	if g.d == store.Postgres {
		indexes, rows := shelfGuardIndexRows(plan)
		if !slices.Contains(indexes, index) || strings.Contains(plan, "Seq Scan on plugin_shelf_") || rows > float64(bound) ||
			arms == 1 && strings.Contains(plan, "Sort") {
			g.t.Fatalf("%s: want %d ordered walks of %s reading at most %d rows, got %.0f rows from %v:\n%s",
				name, arms, index, bound, rows, indexes, plan)
		}
		return
	}
	walk := regexp.MustCompile(`SEARCH a USING (COVERING )?INDEX ` + index + ` \(` + regexp.QuoteMeta(seek))
	lookups := []*regexp.Regexp{walk}
	if collection {
		lookups = append(lookups, regexp.MustCompile(`SEARCH r USING (COVERING )?INDEX sqlite_autoindex_plugin_collection_items_1 \(collection_id=\? AND item_ref=\?\)`))
	}
	lookups = append(lookups, regexp.MustCompile(`SEARCH i USING (COVERING )?INDEX sqlite_autoindex_plugin_items_1 \(item_ref=\?\)`))
	if walks := len(walk.FindAllString(plan, -1)); walks != arms {
		g.t.Fatalf("%s: %d seeks of %s (%s...), want %d:\n%s\n%s", name, walks, index, seek, arms, plan, statement.query)
	}
	if scan := regexp.MustCompile(`\bSCAN (a|r)\b`).FindString(plan); scan != "" {
		g.t.Fatalf("%s: %q: an arm scans instead of seeking:\n%s\n%s", name, scan, plan, statement.query)
	}
	if arms > 1 {
		// The arms are merged: a sort of at most a page from each.
		return
	}
	// One arm is the whole statement: the index walk is outermost, the
	// lookups follow it, and nothing is sorted.
	at := -1
	for _, lookup := range lookups {
		next := lookup.FindStringIndex(plan)
		if next == nil || next[0] < at {
			g.t.Fatalf("%s: want the index walk first and a key lookup for each row it yields (%s):\n%s\n%s", name, lookup, plan, statement.query)
		}
		at = next[0]
	}
	if strings.Contains(plan, "TEMP B-TREE") || regexp.MustCompile(`\bSCAN i\b`).MatchString(plan) {
		g.t.Fatalf("%s: the walk does not keep the order of the page:\n%s\n%s", name, plan, statement.query)
	}
}

// admitted lists the items, or the members of a collection view, that a
// plan's complete predicate keeps.
func (g *shelfGuard) admitted(plan browseQueryPlan) map[string]bool {
	g.t.Helper()
	where, args := plan.fullWhereAndArgs()
	query := "SELECT i.item_ref FROM plugin_items i WHERE " + where
	if plan.collectionID > 0 {
		// A collection view's predicate reads the member row as well.
		scope, bind := collectionPredicate(plan.collectionID, plan.libraryID)
		query = "SELECT r.item_ref FROM " + collectionIndexSource(g.d == store.Postgres, "") + " WHERE " + scope + " AND " + plan.baseWhere
		args = append(bind, plan.baseArgs...)
	}
	rows, err := g.db.QueryContext(g.ctx, query, args...)
	if err != nil {
		g.t.Fatal(err)
	}
	kept := make(map[string]bool)
	for rows.Next() {
		var ref string
		if err := rows.Scan(&ref); err != nil {
			rows.Close()
			g.t.Fatal(err)
		}
		kept[ref] = true
	}
	if err := closeRows(rows); err != nil {
		g.t.Fatal(err)
	}
	return kept
}

// walked replays a posting read. In each range of release dates (dated,
// dated before 1970, undated) an arm reads its run in the run's order and
// stops at the row that completes a page of rows the viewer's predicate
// keeps. It returns the most rows any one range takes over all arms, the
// rows the runs hold, and the rows kept.
func (g *shelfGuard) walked(read shelfAdmissionRead, admitted map[string]bool) (most, size, matches int) {
	g.t.Helper()
	var ranges [3]int
	for _, cell := range read.cells {
		for _, seek := range read.seeks {
			rows, err := g.db.QueryContext(g.ctx, `SELECT item_ref,released FROM plugin_shelf_posting
				WHERE library_id=? AND cell=? AND list=? AND value=? AND ord=0 ORDER BY released DESC,item_ref`,
				shelfGuardLibrary, cell.id, seek.list, seek.value)
			if err != nil {
				g.t.Fatal(err)
			}
			var kept [3]int
			for rows.Next() {
				var ref string
				var released int64
				if err := rows.Scan(&ref, &released); err != nil {
					rows.Close()
					g.t.Fatal(err)
				}
				size++
				if admitted[ref] {
					matches++
				}
				r := 0
				switch {
				case released < 0:
					r = 1
				case released == 0:
					r = 2
				}
				if kept[r] > shelfGuardPage {
					continue // the arm has its page and reads no further
				}
				ranges[r]++
				if admitted[ref] {
					kept[r]++
				}
			}
			if err := closeRows(rows); err != nil {
				g.t.Fatal(err)
			}
		}
	}
	return slices.Max(ranges[:]), size, matches
}

// shapes lists the pages a library shelf asks for and whether the index
// serves each.
func (g *shelfGuard) shapes(label string, viewer int64, policy libraryfilter.PluginTitlePolicy) []shelfGuardShape {
	q := func(sort string) BrowseQuery { return g.query(viewer, policy, sort) }
	without := q("released")
	without.ExcludeFacets = map[string][]string{"genre": {"Comedy"}}
	shapes := []shelfGuardShape{
		{"newest releases", q("released"), true},
		{"recently added", q("added"), true},
		{"best rated", q("rating"), true},
		{"a genre", g.facet(q("released"), "genre", "Drama"), true},
		{"a rare genre", g.facet(q("released"), "genre", "Rare"), true},
		{"either of two genres", g.facet(q("released"), "genre", "Drama", "Comedy"), true},
		{"a length", g.facet(q("released"), "length", "100..149"), true},
		{"a length across two buckets", g.facet(q("released"), "length", "125..174"), true},
		{"the longest", g.facet(q("released"), "length", "300..349"), true},
		{"without a genre", without, true},
		{"a release year", g.facet(q("released"), "released", "2001"), true},
		// No index range holds these in order. The exact predicate serves
		// them, as it did before there was an index.
		{"a genre, recently added", g.facet(q("added"), "genre", "Drama"), false},
		{"oldest releases", q("released:asc"), false},
		{"a genre and a length", g.facet(g.facet(q("released"), "genre", "Drama"), "length", "100..149"), false},
	}
	for i := range shapes {
		shapes[i].name = label + ": " + shapes[i].name
	}
	return shapes
}

// mutate changes what the index keys on for some films, stores a hundred
// more and deletes twenty, all through the catalogue's own writers.
func (g *shelfGuard) mutate() {
	g.t.Helper()
	var changed []core.KindItem
	for n := 0; n < g.items; n += 7 {
		f := shelfGuardFilmOf(n)
		f.genres = []string{shelfGuardGenres[(n/7+1)%5]}
		if n%4 == 0 {
			f.genres = append(f.genres, "Rare")
		}
		f.rating = shelfGuardRatings[(n/7+2)%5]
		if f.length > 0 {
			f.length = 0
		} else {
			f.length = 175
		}
		switch {
		case n%3 == 0:
			f.released = 0
		case f.released == 0:
			f.released = shelfGuardStart + 30*shelfGuardDay
		default:
			f.released += 40 * shelfGuardDay
		}
		f.year += 3
		f.score++
		changed = append(changed, g.item(n, f))
	}
	g.upsert(changed)
	var gone []string
	for n := 5; n < g.items; n += 30 {
		gone = append(gone, shelfGuardID(n))
	}
	g.add(100)
	if err := g.s.DeleteItems(g.ctx, shelfGuardPlugin, shelfGuardKind, gone); err != nil {
		g.t.Fatal(err)
	}
}

// A page read from the index is the page the exact predicate returns. The
// index only chooses which rows to look at: the viewer's predicate is still
// applied to each of them.
func TestShelfAdmissionMatchesExactPredicate(t *testing.T) {
	g := newShelfGuard(t)
	g.add(600)
	digital := libraryfilter.PluginTitlePolicy{
		DigitalOnly: true, ReleaseCutoff: shelfGuardStart + 200*shelfGuardDay, Now: shelfGuardStart + 300*shelfGuardDay,
	}
	upcoming := digital
	upcoming.AllowUpcoming = true
	viewers := []struct {
		name   string
		policy libraryfilter.PluginTitlePolicy
		id     int64
	}{
		{name: "every title"},
		{name: "rating cap", policy: libraryfilter.PluginTitlePolicy{RatingCap: "PG-13"}},
		{name: "blocked genre", policy: libraryfilter.PluginTitlePolicy{BlockedGenres: []string{"Horror"}}},
		{name: "digital releases", policy: digital},
		{name: "digital releases and upcoming", policy: upcoming},
	}
	var shapes []shelfGuardShape
	for i := range viewers {
		viewers[i].id = g.viewer()
		g.publish(viewers[i].id, viewers[i].policy)
		shapes = append(shapes, g.shapes(viewers[i].name, viewers[i].id, viewers[i].policy)...)
	}
	g.pass()
	g.drain()
	g.requireBuilt()
	g.requireCurrent()
	// The release window moves with the clock, so it is not part of a
	// policy: both digital viewers read the same one.
	if rows := g.rows(); rows.policies != 4 || rows.viewers != 5 {
		t.Fatalf("5 viewers: %d policies, want 4", rows.policies)
	}

	compare := func(stage string) {
		t.Helper()
		shown := g.requireSameAsExact(shapes, 3)
		per := len(shapes) / len(viewers)
		for i, ids := range shown[:per] {
			if len(ids) == 0 {
				t.Fatalf("%s: %s shows nothing, so it compares nothing", stage, shapes[i].name)
			}
		}
		// A Home request reads its shelves in one statement. Each shelf is
		// the first page of the same read.
		for v := range viewers {
			queries := make([]BrowseQuery, per)
			for i := range queries {
				queries[i] = shapes[v*per+i].q
			}
			ctx, stats := store.WithQueryStats(g.ctx)
			stats.TrackAllStatements()
			pages, err := g.s.BrowseBatch(ctx, queries)
			if err != nil {
				t.Fatalf("%s: %s shelf batch: %v", stage, viewers[v].name, err)
			}
			if stats.Writes() != 0 || stats.WriteTransactions() != 0 {
				t.Fatalf("%s: a batch of shelves wrote: %d statements in %d transactions", stage, stats.Writes(), stats.WriteTransactions())
			}
			if ceiling := int64(shelfGuardBrowseStatements + 2*per); stats.Queries() > ceiling {
				t.Fatalf("%s: a batch of %d shelves ran %d statements, want at most %d", stage, per, stats.Queries(), ceiling)
			}
			if g.d == store.SQLite {
				var selections int64
				for _, statement := range stats.Statements() {
					if strings.Contains(statement.SQL, " AS shelf_idx,") {
						selections += statement.Count
					}
				}
				if selections != 1 || !shelfGuardIndexed(stats) {
					t.Fatalf("%s: %s shelf batch read %d page statements, indexed=%t; want one indexed batch",
						stage, viewers[v].name, selections, shelfGuardIndexed(stats))
				}
			}
			if len(pages) != per {
				t.Fatalf("%s: %s shelf batch returned %d pages, want %d", stage, viewers[v].name, len(pages), per)
			}
			for i, page := range pages {
				want := shown[v*per+i]
				more := len(want) > shelfGuardPage
				if (page.NextCursor != "") != more {
					t.Fatalf("%s: %s in a batch has cursor %q, want cursor present=%t", stage, shapes[v*per+i].name, page.NextCursor, more)
				}
				if len(want) > shelfGuardPage {
					want = want[:shelfGuardPage]
				}
				if got := shelfGuardIDs(page.Items); !slices.Equal(got, want) {
					t.Fatalf("%s: %s in a batch\n got: %v\nwant: %v", stage, shapes[v*per+i].name, got, want)
				}
			}
		}
	}
	compare("first build")

	g.mutate()
	g.requireBuilt()
	g.requireCurrent()
	compare("after changes")
}

// A collection shelf reads its members in order from the entry index: the
// ordered range of each cell is walked first and stops after a page, and the
// member and its item are looked up by key for the rows the walk yields. The
// walk never starts from the items or sorts the collection.
func TestShelfAdmissionCollectionReadPlan(t *testing.T) {
	g := newShelfGuard(t)
	const items = 600
	g.picks = shelfGuardMaxPicks
	g.add(items)
	members := g.collect(func(n int) bool { return n%3 == 0 })

	viewers := []struct {
		name   string
		policy libraryfilter.PluginTitlePolicy
		arms   int
		id     int64
	}{
		// One cell holds what the capped viewer may see. The other viewer is
		// in that cell and in the cell of everything else.
		{name: "rating cap", policy: libraryfilter.PluginTitlePolicy{RatingCap: "PG-13"}, arms: 1},
		{name: "every title", arms: 2},
	}
	for i := range viewers {
		viewers[i].id = g.viewer()
		g.publish(viewers[i].id, viewers[i].policy)
		g.publishView(viewers[i].id, viewers[i].policy)
	}
	g.pass()
	g.drain()
	g.requireBuilt()
	g.requireCurrent()

	// A member has an entry of its own, in a cell of the view, whether it is
	// a film or one reel of a film.
	films := make([]int, items)
	for n := range films {
		films[n] = n
	}
	g.requireRows(films, members)
	if rows := g.rows(); rows.policies != 4 || rows.cells != 4 {
		t.Fatalf("%+v, want 4 cells of 4 policies", rows)
	}
	if most := g.count(`SELECT COALESCE(MAX(n),0) FROM (SELECT COUNT(*) AS n FROM plugin_shelf_entry
		WHERE library_id=? GROUP BY source_ref) per_item`, shelfGuardLibrary); most != 1+shelfGuardMaxPicks {
		t.Fatalf("an item has %d entries, want %d: its own, its membership and one for each of its reels", most, 1+shelfGuardMaxPicks)
	}

	orders := []struct{ sort, index string }{
		{"added", "plugin_shelf_entry_scope_added"},
		{"added:asc", "plugin_shelf_entry_scope_added"},
		{"rating", "plugin_shelf_entry_scope_rating"},
		{"rating:asc", "plugin_shelf_entry_scope_rating"},
		{"released", "plugin_shelf_entry_released"},
	}
	var shapes []shelfGuardShape
	for _, viewer := range viewers {
		for _, order := range orders {
			name := viewer.name + ", " + order.sort
			first := g.viewQuery(viewer.id, viewer.policy, order.sort)
			shapes = append(shapes, shelfGuardShape{name, first, true})
			page, err := g.s.Browse(g.ctx, first)
			if err != nil || len(page.Items) != shelfGuardPage || page.NextCursor == "" {
				t.Fatalf("%s: first page has %d items, err=%v", name, len(page.Items), err)
			}
			next := first
			next.Cursor = page.NextCursor
			for at, q := range []BrowseQuery{first, next} {
				plan, statements := g.statements(q)
				read := plan.shelfAdmission
				if !read.served || read.index != order.index || len(read.cells) != viewer.arms || len(statements) == 0 {
					t.Fatalf("%s, page %d: served=%t from %q over %d cells in %d statements; want %s over %d cells",
						name, at+1, read.served, read.index, len(read.cells), len(statements), order.index, viewer.arms)
				}
				for _, statement := range statements {
					g.requireWalk(name, statement, order.index, "library_id=? AND cell=?", viewer.arms,
						2*viewer.arms*(shelfGuardPage+1), true)
				}
			}
		}
	}
	shown := g.requireSameAsExact(shapes, 20)
	// Every member is on the view's pages, the reels among them.
	if every := shown[len(orders)]; len(every) != len(members) || !slices.ContainsFunc(every, func(id string) bool { return strings.Contains(id, " reel ") }) {
		t.Fatalf("%s shows %d members, want all %d with their reels", shapes[len(orders)].name, len(every), len(members))
	}
}

// A shelf with a facet filter reads the facet's posting run, in the order of
// the page, and stops after a page: the rows it reads are bounded by the page
// and not by the number of items with that value. The undated part of a
// shelf is a range of the same run. This holds at one size and at ten times
// that size.
func TestShelfAdmissionSelectiveFacetReadBound(t *testing.T) {
	for _, items := range []int{250, 2500} {
		t.Run(strconv.Itoa(items), func(t *testing.T) {
			g := newShelfGuard(t)
			g.add(items)
			viewers := []struct {
				name   string
				policy libraryfilter.PluginTitlePolicy
				cells  int
				id     int64
			}{
				{name: "every title", cells: 2},
				{name: "rating cap", policy: libraryfilter.PluginTitlePolicy{RatingCap: "PG-13"}, cells: 1},
			}
			for i := range viewers {
				viewers[i].id = g.viewer()
				g.publish(viewers[i].id, viewers[i].policy)
			}
			g.pass()
			g.drain()
			g.requireBuilt()
			g.requireLists("n:length:int:step:50", "v:genre")

			filters := []struct {
				key, value string
				seeks      int
				// A range that covers part of a bucket reads the bucket and
				// keeps that part.
				slack int
			}{
				{"genre", "Rare", 1, 1},
				{"genre", "Cult", 1, 1},
				{"genre", "Documentary", 1, 1},
				{"length", "300..349", 1, 1},
				{"length", "100..149", 1, 1},
				{"length", "125..174", 2, 4},
			}
			var shapes []shelfGuardShape
			for _, viewer := range viewers {
				var batch []BrowseQuery
				var want [][]string
				for _, filter := range filters {
					name := viewer.name + ", " + filter.key + "=" + filter.value
					q := g.facet(g.query(viewer.id, viewer.policy, "released"), filter.key, filter.value)
					shapes = append(shapes, shelfGuardShape{name, q, true})
					plan, statements := g.statements(q)
					read := plan.shelfAdmission
					// Dated, dated before 1970, undated: three ranges of each run.
					if !read.served || len(read.seeks) != filter.seeks || len(read.cells) != viewer.cells || len(statements) != 3 {
						t.Fatalf("%s: served=%t with %d seeks over %d cells in %d statements; want %d seeks over %d cells in 3",
							name, read.served, len(read.seeks), len(read.cells), len(statements), filter.seeks, viewer.cells)
					}
					arms := len(read.cells) * len(read.seeks)
					bound := filter.slack * arms * (shelfGuardPage + 1)
					walked, size, matches := g.walked(read, g.admitted(plan))
					if walked > bound {
						t.Fatalf("%s: a range of release dates reads %d rows for a page of %d, want at most %d (the runs hold %d)",
							name, walked, shelfGuardPage, bound, size)
					}
					if matches == 0 {
						t.Fatalf("%s matches nothing, so it bounds nothing", name)
					}
					for _, statement := range statements {
						g.requireWalk(name, statement, shelfPostingIndex(0), "library_id=? AND cell=? AND list=? AND value=?", arms, bound, false)
					}

					ctx, stats := store.WithQueryStats(g.ctx)
					page, err := g.s.Browse(ctx, q)
					if err != nil {
						t.Fatal(err)
					}
					if !shelfGuardIndexed(stats) || stats.Writes() != 0 || stats.WriteTransactions() != 0 {
						t.Fatalf("%s: indexed=%t with %d writes", name, shelfGuardIndexed(stats), stats.Writes())
					}
					if stats.Queries() > shelfGuardBrowseStatements || stats.Rows() > shelfGuardBrowseRows {
						t.Fatalf("%s: %d statements and %d rows, want at most %d and %d",
							name, stats.Queries(), stats.Rows(), shelfGuardBrowseStatements, shelfGuardBrowseRows)
					}
					if len(page.Items) != min(matches, shelfGuardPage) {
						t.Fatalf("%s: a page of %d items for %d matches", name, len(page.Items), matches)
					}
					batch, want = append(batch, q), append(want, shelfGuardIDs(page.Items))
					t.Logf("%s: %d matches in runs of %d rows; a range reads at most %d rows (bound %d); the page took %d statements and %d rows",
						name, matches, size, walked, bound, stats.Queries(), stats.Rows())
				}

				// The same shelves in one Home request.
				ctx, stats := store.WithQueryStats(g.ctx)
				pages, err := g.s.BrowseBatch(ctx, batch)
				if err != nil {
					t.Fatal(err)
				}
				if !shelfGuardIndexed(stats) || stats.Writes() != 0 || stats.WriteTransactions() != 0 {
					t.Fatalf("%s: a batch of shelves: indexed=%t with %d writes", viewer.name, shelfGuardIndexed(stats), stats.Writes())
				}
				if ceiling := int64(shelfGuardBrowseStatements + 2*len(batch)); stats.Queries() > ceiling {
					t.Fatalf("%s: a batch of %d shelves ran %d statements, want at most %d", viewer.name, len(batch), stats.Queries(), ceiling)
				}
				for i, page := range pages {
					if got := shelfGuardIDs(page.Items); !slices.Equal(got, want[i]) {
						t.Fatalf("%s in a batch\n got: %v\nwant: %v", shapes[len(shapes)-len(batch)+i].name, got, want[i])
					}
				}
				t.Logf("%s: a batch of %d shelves took %d statements and %d rows", viewer.name, len(batch), stats.Queries(), stats.Rows())
			}
			g.requireSameAsExact(shapes, 3)
		})
	}
}
