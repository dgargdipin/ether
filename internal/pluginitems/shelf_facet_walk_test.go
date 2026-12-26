package pluginitems

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/store"
)

// TestShelfFacetWalkMatchesExactPredicate proves the order walk of a facet
// shelf (shelfFacetWalksOrder): when the shelf index does not serve a page
// and the facet's value is common, the page walks the library's order index
// and checks the facet on each item by key. The page must be exactly the
// page the exact predicate returns.
//
// The fixture is built so that one value ("Common", four films in five)
// crosses the walk threshold and another ("Rare", one film in fifty) does
// not, at one size and at ten times that size. Release dates tie in threes,
// a few films are dated before 1970 and three in ten are undated, and films
// were added four at a time, so every order has ties and the release order
// has all three of its date ranges.
//
// The index does not serve a page while nobody has published the viewer's
// policy, while its first pass has not run, and while a write has left marks
// for online work. Each state is reached through the catalogue's own
// writers. A built index serves only some orders; the others are compared
// as well.
//
// Every page is compared with a list computed independently from the stored
// items, and, for a viewer with a rating cap, with the same page read with
// the threshold out of reach (the facet driver). A page that walks takes the
// same number of statements at both sizes.
func TestShelfFacetWalkMatchesExactPredicate(t *testing.T) {
	t.Cleanup(func() { shelfFacetWalkSeen = nil })

	base := shelfWalkBase
	statements := map[string]int64{}
	for _, size := range []int{base, 10 * base} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			w := newShelfWalk(t, size)
			w.checkStatements = func(key string, n int64) {
				t.Helper()
				if size == base {
					statements[key] = n
					return
				}
				if want, ok := statements[key]; !ok || n != want {
					t.Fatalf("%s: %d statements at %d films, %d at %d films", key, n, size, want, base)
				}
			}
			w.run()
		})
		if t.Failed() {
			return
		}
	}
}

const (
	// The smaller library; the test reads ten times this too.
	shelfWalkBase = 400

	shelfWalkCommon = "Common"
	shelfWalkRare   = "Rare"
	shelfWalkLate   = "Late" // mostly undated
)

func shelfWalkFilm(n int) shelfGuardFilm {
	f := shelfGuardFilm{rating: shelfGuardRatings[(n/25)%5], year: 1990 + n%30, score: float64(n%97) / 10}
	switch {
	case n < 300 && n%50 == 1:
		f.released = -int64(n+1) * shelfGuardDay // before 1970
	case n%10 >= 7:
		// No release date.
	default:
		f.released = shelfGuardStart + int64(n/3)*shelfGuardDay // ties of three
	}
	if n%5 != 0 {
		f.genres = append(f.genres, shelfWalkCommon)
	} else {
		f.genres = append(f.genres, "Drama")
	}
	if n%50 == 3 {
		f.genres = append(f.genres, shelfWalkRare)
	}
	// One film of each date range leads the release order, then the
	// undated ones: a first page of three reads all three ranges.
	if n == 1 || n == 2 || f.released == 0 {
		f.genres = append(f.genres, shelfWalkLate)
	}
	return f
}

// shelfWalkRow is what the order of a page reads of one stored item.
type shelfWalkRow struct {
	ref       string
	released  int64
	added     int64
	sortTitle string
	n         int
}

type shelfWalkSort struct {
	sort string
	col  string
	desc bool
}

var shelfWalkSorts = []shelfWalkSort{
	{"released", "released", true},
	{"released:asc", "released", false},
	{"added", "added_at", true},
	{"added:asc", "added_at", false},
	{"title", "sort_title", false},
	{"title:desc", "sort_title", true},
}

type shelfWalk struct {
	*shelfGuard
	size            int
	everyone        int64
	capped          int64
	watcher         int64
	watched         map[int]bool
	members         map[int]bool
	rows            map[string]shelfWalkRow
	checkStatements func(key string, n int64)
	walks           int
}

func newShelfWalk(t *testing.T, size int) *shelfWalk {
	g := newShelfGuard(t)
	w := &shelfWalk{shelfGuard: g, size: size, watched: map[int]bool{}, members: map[int]bool{}}
	shelfFacetWalkSeen = func() { w.walks++ }
	// Four films a batch, an hour apart: the added order ties in fours.
	for g.items < size {
		items := make([]core.KindItem, 0, 4)
		for n := g.items; n < min(g.items+4, size); n++ {
			items = append(items, g.item(n, shelfWalkFilm(n)))
		}
		g.upsert(items)
		g.items += len(items)
		g.clock.Add(3600)
	}
	w.everyone, w.capped, w.watcher = g.viewer(), g.viewer(), g.viewer()
	var seen []int
	for n := 0; n < size; n += 7 {
		seen = append(seen, n)
		w.watched[n] = true
	}
	g.watch(w.watcher, seen)
	var picks []core.CollectionItemPick
	for n := 0; n < size; n += 3 {
		w.members[n] = true
		picks = append(picks, core.CollectionItemPick{Ref: shelfGuardRef(n)})
	}
	tx, err := g.db.BeginTx(g.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := g.s.ReplaceCollectionPicksTx(g.ctx, tx, shelfGuardCollection, picks); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	w.load()
	return w
}

// load reads the order keys of every stored film.
func (w *shelfWalk) load() {
	w.t.Helper()
	rows, err := w.db.QueryContext(w.ctx, `SELECT item_ref,released,added_at,sort_title FROM plugin_items WHERE library_id=? AND level='film'`,
		shelfGuardLibrary)
	if err != nil {
		w.t.Fatal(err)
	}
	defer rows.Close()
	w.rows = map[string]shelfWalkRow{}
	for rows.Next() {
		var r shelfWalkRow
		if err := rows.Scan(&r.ref, &r.released, &r.added, &r.sortTitle); err != nil {
			w.t.Fatal(err)
		}
		if _, err := fmt.Sscanf(r.ref[strings.LastIndexByte(r.ref, ':')+1:], "f%d", &r.n); err != nil {
			w.t.Fatalf("item ref %q: %v", r.ref, err)
		}
		w.rows[r.ref] = r
	}
	if err := rows.Err(); err != nil {
		w.t.Fatal(err)
	}
	if len(w.rows) != w.size {
		w.t.Fatalf("%d stored films, want %d", len(w.rows), w.size)
	}
}

// expected is the exact predicate, computed from the stored items: the films
// that hold every value of all and pass keep, in the order of sort with
// item_ref breaking ties.
func (w *shelfWalk) expected(sort shelfWalkSort, keep func(n int) bool, all ...string) []shelfWalkRow {
	w.t.Helper()
	var out []shelfWalkRow
	for _, r := range w.rows {
		f := shelfWalkFilm(r.n)
		if !keep(r.n) || slices.ContainsFunc(all, func(v string) bool { return !slices.Contains(f.genres, v) }) {
			continue
		}
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b shelfWalkRow) int {
		var c int
		switch sort.col {
		case "released":
			c = core.CompareReleaseDates(a.released, b.released, sort.desc)
		case "added_at":
			c = cmp.Compare(a.added, b.added)
		case "sort_title":
			c = strings.Compare(a.sortTitle, b.sortTitle)
		}
		if sort.desc && sort.col != "released" {
			c = -c
		}
		return cmp.Or(c, strings.Compare(a.ref, b.ref))
	})
	return out
}

func (w *shelfWalk) cursorAfter(sort shelfWalkSort, r shelfWalkRow) string {
	v := browseSortValue{Str: r.sortTitle}
	switch sort.col {
	case "released":
		v.Int = r.released
	case "added_at":
		v.Int = r.added
	}
	return encodeBrowseCursor(newBrowseCursor(sort.col, sort.desc, r.ref, v))
}

func shelfWalkRefs(rows []shelfWalkRow) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.ref
	}
	return out
}

func shelfWalkItemRefs(t *testing.T, items []core.KindItem) []string {
	t.Helper()
	out := make([]string, len(items))
	for i, item := range items {
		if out[i] = string(item.Ref); out[i] == "" {
			t.Fatalf("item %q has no ref", item.ID)
		}
	}
	return out
}

func (w *shelfWalk) query(viewer int64, sort string, values ...string) BrowseQuery {
	policy := libraryfilter.PluginTitlePolicy{}
	if viewer == w.capped {
		policy.RatingCap = "PG-13"
	}
	return w.facet(w.shelfGuard.query(viewer, policy, sort), "genre", values...)
}

// browse reads one page and reports the statements it ran and whether its
// plan walked the order index.
func (w *shelfWalk) browse(q BrowseQuery) (BrowsePage, int64, bool) {
	w.t.Helper()
	ctx, stats := store.WithQueryStats(w.ctx)
	before := w.walks
	page, err := w.s.Browse(ctx, q)
	if err != nil {
		w.t.Fatal(err)
	}
	if stats.Writes() != 0 {
		w.t.Fatalf("a page read wrote %d statements", stats.Writes())
	}
	return page, stats.Queries(), w.walks > before
}

// served reports whether the shelf index serves q.
func (w *shelfWalk) served(q BrowseQuery) bool {
	plan, _ := w.statements(q)
	return plan.shelfAdmission.served
}

// readAll reads every page of q in turn.
func (w *shelfWalk) readAll(name string, q BrowseQuery, wantWalk bool) []string {
	w.t.Helper()
	var got []string
	for pages := 0; ; pages++ {
		if pages > w.size {
			w.t.Fatalf("%s: the pages do not end", name)
		}
		page, _, walked := w.browse(q)
		if walked != wantWalk {
			w.t.Fatalf("%s, page %d: walked=%t, want %t", name, pages+1, walked, wantWalk)
		}
		got = append(got, shelfWalkItemRefs(w.t, page.Items)...)
		if page.NextCursor == "" {
			return got
		}
		q.Cursor = page.NextCursor
	}
}

func requireSameRefs(t *testing.T, name string, got, want []string) {
	t.Helper()
	if slices.Equal(got, want) {
		return
	}
	for i := range min(len(got), len(want)) {
		if got[i] != want[i] {
			t.Fatalf("%s: %d items, want %d; first difference at %d: got %s, want %s", name, len(got), len(want), i, got[i], want[i])
		}
	}
	t.Fatalf("%s: %d items, want %d", name, len(got), len(want))
}

func (w *shelfWalk) run() {
	t := w.t

	// Nobody has published the viewer's policy.
	w.compare("unpublished", false)

	// The policy is published and the index is not built: its first pass has
	// not run.
	w.publish(w.everyone, libraryfilter.PluginTitlePolicy{})
	w.publish(w.capped, libraryfilter.PluginTitlePolicy{RatingCap: "PG-13"})
	if epoch, built, _, _ := w.progress(); built >= epoch {
		t.Fatalf("not ready: built %d of epoch %d", built, epoch)
	}
	w.compare("not ready", false)

	// The index is built. It serves the newest releases of a genre; the
	// other orders of a genre are still read from the library.
	w.pass()
	w.drain()
	w.requireBuilt()
	if !w.served(w.query(w.everyone, "released", shelfWalkCommon)) {
		t.Fatal("ready: the index does not serve the newest releases of a genre")
	}
	w.compare("ready", true)

	// A write that changes more titles than a writer brings up to date
	// itself leaves marks for online work, and until they are done every
	// reader uses the exact predicate. The owner labels every film at once,
	// in one transaction, the way the catalogue's label editor does. A
	// writer evaluates each title for every policy, so with many viewers'
	// policies it carries fewer titles.
	for _, policy := range shelfGuardPolicies(25) {
		w.publish(w.viewer(), policy)
	}
	w.pass()
	w.drain()
	w.requireBuilt()
	if !w.served(w.query(w.everyone, "released", shelfWalkCommon)) {
		t.Fatal("25 policies: the index does not serve the newest releases of a genre")
	}
	films := make([]int, w.size)
	for n := range films {
		films[n] = n
	}
	w.label(films, true)
	if marks := w.shelfGuard.rows().marks; marks == 0 {
		t.Fatal("write marks: labelling every film left no mark")
	}
	w.compare("write marks", false)
}

// compare checks every order and page of the facet shelves in one state of
// the index. ready says the index is complete, so it may serve some pages.
func (w *shelfWalk) compare(state string, ready bool) {
	t := w.t
	t.Helper()
	every := func(int) bool { return true }
	for _, sort := range shelfWalkSorts {
		for _, value := range []string{shelfWalkCommon, shelfWalkRare} {
			name := fmt.Sprintf("%s: %s, %s", state, value, sort.sort)
			q := w.query(w.everyone, sort.sort, value)
			served := w.served(q)
			if served && !ready {
				t.Fatalf("%s: served by the index", name)
			}
			// A page the index serves reads its own entries; the walk
			// decision does not choose its rows.
			wantWalk := value == shelfWalkCommon
			want := w.expected(sort, every, value)
			if wantWalk && len(want) < 3*shelfGuardPage || len(want) == 0 {
				t.Fatalf("%s: %d films compare too few pages", name, len(want))
			}

			// Every page in turn.
			if served {
				got := w.readAllUnchecked(q)
				requireSameRefs(t, name, got, shelfWalkRefs(want))
			} else {
				requireSameRefs(t, name, w.readAll(name, q, wantWalk), shelfWalkRefs(want))
			}

			// The first, a middle and the last page, and a page past the
			// end, each from the cursor a client sends.
			pages := (len(want) + shelfGuardPage - 1) / shelfGuardPage
			positions := []struct {
				label string
				at    int // index of the first item of the page
			}{
				{"first page", 0},
				{"middle page", (pages / 2) * shelfGuardPage},
				{"last page", (pages - 1) * shelfGuardPage},
				{"past the end", len(want)},
			}
			for _, pos := range positions {
				pq := q
				if pos.at > 0 {
					pq.Cursor = w.cursorAfter(sort, want[pos.at-1])
				}
				page, n, walked := w.browse(pq)
				label := name + ", " + pos.label
				if !served && walked != wantWalk {
					t.Fatalf("%s: walked=%t, want %t", label, walked, wantWalk)
				}
				end := min(pos.at+shelfGuardPage, len(want))
				requireSameRefs(t, label, shelfWalkItemRefs(t, page.Items), shelfWalkRefs(want[pos.at:end]))
				if (page.NextCursor != "") != (end < len(want)) {
					t.Fatalf("%s: next cursor %q, want one=%t", label, page.NextCursor, end < len(want))
				}
				if wantWalk && !served {
					w.checkStatements(label, n)
				}
			}
		}

		// A viewer with a rating cap, against the facet driver.
		if w.size == shelfWalkBase {
			name := fmt.Sprintf("%s: rating cap, %s, %s", state, shelfWalkCommon, sort.sort)
			q := w.query(w.capped, sort.sort, shelfWalkCommon)
			served := w.served(q)
			var walked []string
			if served {
				walked = w.readAllUnchecked(q)
			} else {
				walked = w.readAll(name, q, true)
			}
			exact := readOnFacetDriver(func() []string { return w.readAll(name+" (facet driver)", q, false) })
			if len(exact) == 0 {
				t.Fatalf("%s: shows nothing", name)
			}
			requireSameRefs(t, name, walked, exact)
		}
	}
	w.compareBatch(state)
	w.compareExcluded(state)
}

// readOnFacetDriver runs read with the order walk out of reach, so every page
// reads the items with the value and sorts them: the exact predicate.
func readOnFacetDriver[T any](read func() T) T {
	prev := shelfFacetWalkProbeCost
	shelfFacetWalkProbeCost = math.MaxInt32
	defer func() { shelfFacetWalkProbeCost = prev }()
	return read()
}

func (w *shelfWalk) readAllUnchecked(q BrowseQuery) []string {
	w.t.Helper()
	var got []string
	for range w.size + 1 {
		page, _, _ := w.browse(q)
		got = append(got, shelfWalkItemRefs(w.t, page.Items)...)
		if page.NextCursor == "" {
			return got
		}
		q.Cursor = page.NextCursor
	}
	w.t.Fatal("the pages do not end")
	return nil
}

// compareBatch reads the first pages of a Home row of facet shelves in one
// statement. The release order reads its date ranges as arms of that
// statement: the newest releases of Late take one film of each range.
func (w *shelfWalk) compareBatch(state string) {
	t := w.t
	t.Helper()
	every := func(int) bool { return true }
	type shelf struct {
		sort  shelfWalkSort
		value string
		limit int
		walk  bool
	}
	shelves := []shelf{
		{shelfWalkSorts[0], shelfWalkCommon, shelfGuardPage, true},
		{shelfWalkSorts[1], shelfWalkCommon, shelfGuardPage, true},
		{shelfWalkSorts[0], shelfWalkLate, 3, true},
		{shelfWalkSorts[1], shelfWalkLate, 3, true},
		{shelfWalkSorts[2], shelfWalkCommon, shelfGuardPage, true},
		{shelfWalkSorts[4], shelfWalkCommon, shelfGuardPage, true},
		{shelfWalkSorts[0], shelfWalkRare, shelfGuardPage, false},
	}
	queries := make([]BrowseQuery, len(shelves))
	walks := 0
	for i, s := range shelves {
		queries[i] = w.query(w.everyone, s.sort.sort, s.value)
		queries[i].Limit = s.limit
		if s.walk && !w.served(queries[i]) {
			walks++
		}
	}
	// The newest releases of Late hold one film of each date range.
	late := w.expected(shelfWalkSorts[0], every, shelfWalkLate)[:3]
	if late[0].released <= 0 || late[1].released >= 0 || late[2].released != 0 {
		t.Fatalf("%s: the first three of Late are dated %d, %d, %d; want one of each range", state, late[0].released, late[1].released, late[2].released)
	}
	ctx, stats := store.WithQueryStats(w.ctx)
	before := w.walks
	pages, err := w.s.BrowseBatch(ctx, queries)
	if err != nil {
		t.Fatal(err)
	}
	if walked := w.walks - before; walked < walks {
		t.Fatalf("%s: %d shelves of a batch walked the order index, want at least %d", state, walked, walks)
	}
	for i, s := range shelves {
		name := fmt.Sprintf("%s: a batch, %s, %s", state, s.value, s.sort.sort)
		want := w.expected(s.sort, every, s.value)
		end := min(s.limit, len(want))
		requireSameRefs(t, name, shelfWalkItemRefs(t, pages[i].Items), shelfWalkRefs(want[:end]))
		if (pages[i].NextCursor != "") != (end < len(want)) {
			t.Fatalf("%s: next cursor %q, want one=%t", name, pages[i].NextCursor, end < len(want))
		}
	}
	w.checkStatements(state+": a batch", stats.Queries())
}

// compareExcluded checks the pages the walk leaves to the facet driver: a
// count, an offset, a collection, the hidden view, a viewer filter and a
// second positive filter. None walks, and each shows the exact predicate.
func (w *shelfWalk) compareExcluded(state string) {
	t := w.t
	t.Helper()
	newest := shelfWalkSorts[0]
	every := func(int) bool { return true }
	rules, err := libraryfilter.CompilePolicy([]core.LibraryExclusion{{
		MediaType: "movie", Action: "show", Match: "all",
		Rules: []core.CollectionRule{{Field: "viewer", Op: "is", Value: json.RawMessage(`{"history":true}`)}},
	}}, "hide")
	if err != nil {
		t.Fatal(err)
	}
	if !rules.HasPositiveViewerFilter() {
		t.Fatal("the watched-only policy is not a positive viewer filter")
	}

	type excluded struct {
		name string
		q    BrowseQuery
		want []shelfWalkRow
	}
	common := w.query(w.everyone, newest.sort, shelfWalkCommon)
	all := w.expected(newest, every, shelfWalkCommon)

	total := common
	total.NoTotal = false

	offset := common
	offset.Offset = 2 * shelfGuardPage

	rank := w.rank(w.everyone, libraryfilter.PluginTitlePolicy{})
	collection := BrowseQuery{
		LibraryID: shelfGuardLibrary, CollectionID: shelfGuardCollection, ViewerID: w.everyone, AnyLevel: true,
		Sort: newest.sort, Limit: shelfGuardPage, NoTotal: true, ShelfPolicy: &rank,
		Facets: map[string][]string{"genre": {shelfWalkCommon}},
	}

	watchedRank := w.rank(w.watcher, libraryfilter.PluginTitlePolicy{})
	viewer := w.shelfGuard.query(w.watcher, libraryfilter.PluginTitlePolicy{}, newest.sort)
	viewer.ShelfPolicy = &watchedRank
	viewer.Facets = map[string][]string{"genre": {shelfWalkCommon}}
	viewer.Policy = rules

	hidden := viewer
	hidden.Hidden = true

	two := common
	two.AllFacets = map[string][]string{"genre": {shelfWalkLate}}

	cases := []excluded{
		{"a count", total, all},
		{"an offset", offset, all[2*shelfGuardPage:]},
		{"a collection", collection, w.expected(newest, func(n int) bool { return w.members[n] }, shelfWalkCommon)},
		{"a viewer filter", viewer, w.expected(newest, func(n int) bool { return w.watched[n] }, shelfWalkCommon)},
		{"the hidden view", hidden, w.expected(newest, func(n int) bool { return !w.watched[n] }, shelfWalkCommon)},
		{"two positive filters", two, w.expected(newest, every, shelfWalkCommon, shelfWalkLate)},
	}
	for _, c := range cases {
		name := state + ": " + c.name
		if len(c.want) <= shelfGuardPage {
			t.Fatalf("%s: %d films compare less than a page", name, len(c.want))
		}
		page, _, walked := w.browse(c.q)
		if walked {
			t.Fatalf("%s: walked the order index", name)
		}
		requireSameRefs(t, name, shelfWalkItemRefs(t, page.Items), shelfWalkRefs(c.want[:shelfGuardPage]))
		if c.q.NoTotal {
			// The following pages too, where there are cursors.
			if c.q.Offset == 0 {
				requireSameRefs(t, name+", every page", w.readAll(name, c.q, false), shelfWalkRefs(c.want))
			}
		} else if page.Total != len(c.want) {
			t.Fatalf("%s: total %d, want %d", name, page.Total, len(c.want))
		}
	}
}

// TestShelfFacetWalkSweepMusicShelves reads the genre shelves of the route
// sweep's music library (installPerfMatrixVelaCatalogue in internal/app):
// one level, a single-valued genre, every track released the same day, and
// the newest releases of each genre, 20 to a shelf, read as one batch. One
// track in ten is Drama and the rest Classical, at 100 tracks and at 1,000.
//
// Before anyone publishes a policy, the shelves read the library. Classical
// at 1,000 tracks must walk the release order and read about a page rather
// than all 900 tracks; the rest keep the facet driver, where it reads less.
//
// Once the policy is published and the index built, the index serves every
// shelf. Its pages never take the walk, so the batch is the same statements
// at both sizes, which is what the route sweep compares.
//
// Every page is the page of the exact predicate, and the page the facet
// driver reads.
func TestShelfFacetWalkSweepMusicShelves(t *testing.T) {
	t.Cleanup(func() { shelfFacetWalkSeen = nil })
	values := []string{"Classical", "Drama"} // the largest genre leads the row
	statements := map[string]int{}
	for _, size := range []int{100, 1000} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			genre := func(n int) string {
				if n < size/10 {
					return "Drama"
				}
				return "Classical"
			}
			decl := shelfGuardDecl()
			decl.Fields = []plugins.KindField{{Key: "genre", Type: "string", Label: "Genre", Indexed: true}}
			decl.Browse.Facets = []string{"genre"}
			g := openShelfGuard(t, nil, decl)
			walks := 0
			shelfFacetWalkSeen = func() { walks++ }
			for start := 0; start < size; start += 100 {
				items := make([]core.KindItem, 0, 100)
				for n := start; n < min(start+100, size); n++ {
					items = append(items, core.KindItem{
						ID: shelfGuardID(n), Level: "film", Title: fmt.Sprintf("Track %04d", n), Playable: true,
						Released: shelfGuardStart, Fields: map[string]json.RawMessage{"genre": rawJSON(t, genre(n))},
					})
				}
				g.upsert(items)
			}
			viewer := g.viewer()
			queries := make([]BrowseQuery, len(values))
			for i, value := range values {
				queries[i] = g.facet(g.query(viewer, libraryfilter.PluginTitlePolicy{}, "released"), "genre", value)
			}
			served := func() int {
				n := 0
				for _, q := range queries {
					if plan, _ := g.statements(q); plan.shelfAdmission.served {
						n++
					}
				}
				return n
			}
			read := func(state string) []string {
				t.Helper()
				walks = 0
				ctx, stats := store.WithQueryStats(g.ctx)
				stats.TrackAllStatements()
				pages, err := g.s.BrowseBatch(ctx, queries)
				if err != nil {
					t.Fatal(err)
				}
				driver := readOnFacetDriver(func() []BrowsePage {
					pages, err := g.s.BrowseBatch(g.ctx, queries)
					if err != nil {
						t.Fatal(err)
					}
					return pages
				})
				for i, value := range values {
					// One release date: the page is the first refs in order.
					var want []string
					for n := range size {
						if genre(n) == value {
							want = append(want, string(shelfGuardRef(n)))
						}
					}
					slices.Sort(want)
					more := len(want) > shelfGuardPage
					want = want[:min(len(want), shelfGuardPage)]
					name := fmt.Sprintf("%s, %d tracks, %s", state, size, value)
					requireSameRefs(t, name, shelfWalkItemRefs(t, pages[i].Items), want)
					requireSameRefs(t, name+" (facet driver)", shelfWalkItemRefs(t, driver[i].Items), want)
					if (pages[i].NextCursor != "") != more {
						t.Fatalf("%s: next cursor %q, want one=%t", name, pages[i].NextCursor, more)
					}
				}
				var got []string
				for _, st := range stats.Statements() {
					sql, _ := store.FingerprintStatement(st.SQL, g.d)
					got = append(got, fmt.Sprintf("%d x %s", st.Count, sql))
				}
				slices.Sort(got)
				return got
			}

			// Nobody has published a policy.
			if n := served(); n != 0 {
				t.Fatalf("unpublished: the shelf index serves %d shelves", n)
			}
			read("unpublished")
			wantWalks := 0
			if size == 1000 {
				wantWalks = 1 // Classical
			}
			if walks != wantWalks {
				t.Fatalf("unpublished: %d shelves walked the release order, want %d", walks, wantWalks)
			}

			// The policy is published and the index built.
			g.publish(viewer, libraryfilter.PluginTitlePolicy{})
			g.pass()
			g.drain()
			g.requireBuilt()
			if n := served(); n != len(queries) {
				t.Fatalf("published: the shelf index serves %d of %d shelves", n, len(queries))
			}
			got := read("published")
			if walks != 0 {
				t.Fatalf("published: %d shelves the index serves walked the release order", walks)
			}
			for _, st := range got {
				if size == 100 {
					statements[st]++
				} else if statements[st] == 0 {
					t.Fatalf("published: a statement at 1000 tracks that 100 tracks do not run: %s", st)
				}
			}
			if size == 1000 && len(got) != len(statements) {
				t.Fatalf("published: %d statements at 1000 tracks, %d at 100", len(got), len(statements))
			}
		})
		if t.Failed() {
			return
		}
	}
}
