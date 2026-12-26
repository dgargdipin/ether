package pluginitems

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/store"
)

// The shelf admission guardrails.
//
// These tests bound what the shelf index costs, in rows, bytes and
// statements, and never in time:
//
//   - TestShelfAdmissionRowsPerItemBound: the rows an item has and the rows a
//     change writes do not grow with viewers or policies. A collection view
//     adds rows for its members only.
//   - TestShelfAdmissionBackfillChunkBound: one online step reads and writes
//     at most one chunk, a pass resumes where it stopped, and a writer never
//     carries more than a few chunks of its own.
//   - TestShelfAdmissionMarkBacklogBound: a backlog of marked items costs no
//     transaction more than a bounded piece, and no item a second visit.
//   - TestShelfAdmissionGrowthBound: the index's size on disk is bounded by
//     its rows.
//   - TestShelfAdmissionUpgradeRetiresOldTablesOnline and
//     TestShelfAdmissionMigrationDoesNoLibraryWork: an upgrade does no work
//     that follows the size of a library before the server listens.
//
// The read side is in shelf_read_guard_test.go, and the pages that are not a
// plain library shelf are in shelf_view_guard_test.go.

const (
	shelfGuardPlugin  = "test.shelf"
	shelfGuardKind    = "film"
	shelfGuardLibrary = core.LibraryID(71)
	shelfGuardStart   = int64(946684800) // 2000-01-01
	shelfGuardDay     = int64(86400)
	shelfGuardPage    = 20

	// A film of the fixture has at most four genres and one length, so at
	// most this many postings.
	shelfGuardMaxValues = 5

	// The fixture's collection view picks a film as itself and as each of its
	// reels: at most this many members a film.
	shelfGuardMaxPicks = 3

	// Publishing a viewer's policy reads the plan's inputs and writes a few
	// small rows.
	shelfGuardPublishStatements = 32
)

var (
	shelfGuardGenres  = []string{"Drama", "Comedy", "Horror", "Action", "Documentary"}
	shelfGuardRatings = []string{"G", "PG", "PG-13", "R", ""}
)

func shelfGuardDecl() plugins.MediaKindMeta {
	return plugins.MediaKindMeta{
		Key: shelfGuardKind, Label: "Films",
		Library: plugins.KindLibraryDecl{Name: "Films"},
		Levels:  []plugins.KindLevel{{Key: "film", Label: "Film", Playable: true}},
		Fields: []plugins.KindField{
			{Key: "length", Type: "int", Label: "Length", Indexed: true},
			{Key: "genre", Type: "strings", Label: "Genre", Indexed: true},
			{Key: "contentRating", Type: "string", Label: "Rating"},
		},
		// No shelves of its own: the library gets shelves from its first
		// facet, a number, and from its next text facet.
		Browse: plugins.KindBrowseDecl{
			Sorts:  []string{"title", "added", "released", "year", "rating"},
			Facets: []string{"length", "genre"},
		},
		Sync: plugins.KindSyncDecl{Mode: plugins.KindSyncPull},
	}
}

// A film of the fixture is a function of its number alone, so every test
// knows what the index must hold without reading it back.
type shelfGuardFilm struct {
	genres   []string
	rating   string
	length   int64 // 0: none
	released int64
	year     int
	score    float64
	reels    int // parts a collection view can pick on their own
}

func shelfGuardFilmOf(n int) shelfGuardFilm {
	f := shelfGuardFilm{genres: []string{shelfGuardGenres[n%5]}}
	if second := shelfGuardGenres[(n/5)%5]; n%2 == 0 && second != f.genres[0] {
		f.genres = append(f.genres, second)
	}
	if n%97 == 5 {
		f.genres = append(f.genres, "Cult") // about one film in a hundred
	}
	if n < 400 && (n%100 == 7 || n%100 == 9) {
		f.genres = append(f.genres, "Rare") // eight films, whatever the size
	}
	f.rating = shelfGuardRatings[(n/25)%5]
	switch {
	case n < 1500 && (n%500 == 3 || n%500 == 9):
		f.length = 300 // a bucket of its own
	case n%5 == 0 || n%5 == 4:
		f.length = int64(60 + (n*7)%121)
	}
	switch {
	case n%10 == 9:
		// No release date.
	case n >= 200 && n < 400 && n%100 == 7:
		f.released = -int64(n) * shelfGuardDay // before 1970
	default:
		f.released = shelfGuardStart + int64((n*7919)%450)*shelfGuardDay
	}
	f.year = 1990 + (n*13)%30
	f.score = float64((n*37)%100) / 10
	if n%12 == 0 {
		f.reels = shelfGuardMaxPicks - 1
	}
	return f
}

// shelfGuardReel is the title of one reel of a film.
func shelfGuardReel(n, reel int) string { return fmt.Sprintf("Film %06d reel %d", n, reel+1) }

func shelfGuardValues(n int) int {
	f := shelfGuardFilmOf(n)
	values := len(f.genres)
	if f.length > 0 {
		values++
	}
	return values
}

// shelfGuardExpected counts the rows of films [0,n) when every one of them
// is admitted: an entry each, and a posting per genre and per length.
func shelfGuardExpected(n int) (entries, postings int64) {
	for i := range n {
		entries++
		postings += int64(shelfGuardValues(i))
	}
	return entries, postings
}

func shelfGuardID(n int) string { return fmt.Sprintf("f%06d", n) }

func shelfGuardRef(n int) core.ItemRef {
	return core.NewItemRef(shelfGuardPlugin, shelfGuardKind, shelfGuardID(n))
}

// shelfGuardPolicies returns count distinct viewer policies. The first
// restricts nothing. The others block genres, cap the content rating, or
// both.
func shelfGuardPolicies(count int) []libraryfilter.PluginTitlePolicy {
	blocked := [][]string{nil, {"Horror"}, {"Comedy"}, {"Action"}, {"Horror", "Comedy"}}
	var out []libraryfilter.PluginTitlePolicy
	for _, limit := range []string{"", "R", "PG-13", "PG", "G"} {
		for _, genres := range blocked {
			out = append(out, libraryfilter.PluginTitlePolicy{RatingCap: limit, BlockedGenres: genres})
		}
	}
	return out[:count]
}

// shelfGuardStatements is the most statements one batch may take: a fixed
// number, one for each policy and declared list, and the multi-row inserts
// of its entries. No term follows the size of the library.
func shelfGuardStatements(policies, dictionary, entries int) int {
	const fixed, rowsPerInsert = 14, 64
	return fixed + policies + dictionary/rowsPerInsert + entries/rowsPerInsert + entries*shelfGuardMaxValues/rowsPerInsert
}

type shelfGuard struct {
	t     *testing.T
	ctx   context.Context
	s     *Service
	db    *sql.DB
	d     store.Dialect
	decl  plugins.MediaKindMeta
	clock atomic.Int64
	batch int
	items int
	users int64
	// The most members of collection views one film is: itself, and each of
	// its reels a view picks. Each is one more entry, with postings of its own.
	picks int
	// PostgreSQL has statistics for the tables a plan guard explains.
	analyzed bool
}

func newShelfGuard(t *testing.T) *shelfGuard {
	t.Helper()
	return openShelfGuard(t, nil, shelfGuardDecl())
}

// openShelfGuard installs a kind of the fixture on db, or on a fresh test
// database when db is nil.
func openShelfGuard(t *testing.T, db *sql.DB, decl plugins.MediaKindMeta) *shelfGuard {
	t.Helper()
	g := &shelfGuard{t: t, ctx: context.Background(), decl: decl, batch: 100}
	// Later than every release date of the fixture.
	g.clock.Store(shelfGuardStart + 500*shelfGuardDay)
	opts := Options{DisableWriteChunkBudget: true, Now: func() time.Time { return time.Unix(g.clock.Load(), 0) }}
	if db == nil {
		g.s, g.db = openTestService(t, opts)
	} else {
		s, err := New(g.ctx, db, opts)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		g.s, g.db = s, db
	}
	g.d = store.DialectOf(g.db)
	if _, err := g.s.UpsertKind(g.ctx, shelfGuardPlugin, shelfGuardLibrary, g.decl, false); err != nil {
		t.Fatal(err)
	}
	return g
}

func (g *shelfGuard) exec(query string, args ...any) {
	g.t.Helper()
	if _, err := g.db.ExecContext(g.ctx, query, args...); err != nil {
		g.t.Fatalf("%s: %v", query, err)
	}
}

func (g *shelfGuard) count(query string, args ...any) int64 {
	g.t.Helper()
	var n int64
	if err := g.db.QueryRowContext(g.ctx, query, args...).Scan(&n); err != nil {
		g.t.Fatalf("%s: %v", query, err)
	}
	return n
}

func (g *shelfGuard) item(n int, f shelfGuardFilm) core.KindItem {
	g.t.Helper()
	fields := map[string]json.RawMessage{"genre": rawJSON(g.t, f.genres)}
	if f.rating != "" {
		fields["contentRating"] = rawJSON(g.t, f.rating)
	}
	if f.length > 0 {
		fields["length"] = rawJSON(g.t, f.length)
	}
	item := core.KindItem{
		ID: shelfGuardID(n), Level: "film", Title: fmt.Sprintf("Film %06d", n), Playable: true,
		Released: f.released, Year: f.year, Rating: f.score, Fields: fields,
	}
	if f.reels > 0 {
		reels := make([]string, f.reels)
		for reel := range reels {
			reels[reel] = shelfGuardReel(n, reel)
		}
		item.Hints = rawJSON(g.t, map[string][]string{"parts": reels})
	}
	return item
}

func (g *shelfGuard) upsert(items []core.KindItem) {
	g.t.Helper()
	if _, err := g.s.UpsertItems(g.ctx, shelfGuardPlugin, shelfGuardKind, items); err != nil {
		g.t.Fatal(err)
	}
}

// add stores the next count films, a batch at a time. Each batch is an hour
// newer than the one before, so the added order has long runs of equal
// values.
func (g *shelfGuard) add(count int) {
	g.t.Helper()
	for count > 0 {
		n := min(count, g.batch)
		items := make([]core.KindItem, n)
		for i := range items {
			items[i] = g.item(g.items+i, shelfGuardFilmOf(g.items+i))
		}
		g.upsert(items)
		g.items += n
		count -= n
		g.clock.Add(3600)
	}
}

func (g *shelfGuard) viewer() int64 {
	g.t.Helper()
	g.users++
	id := 9000 + g.users
	g.exec("INSERT INTO auth_users(id,plex_id,created_at,updated_at) VALUES(?,?,0,0)", id, id)
	return id
}

func (g *shelfGuard) rank(viewer int64, policy libraryfilter.PluginTitlePolicy) TitleRankPolicy {
	return TitleRankPolicy{
		Viewer: policy, ViewerID: viewer, Decl: g.decl,
		LevelTypes: map[core.MediaType][]string{core.TypeMovie: {"film"}},
	}
}

// publish records the policy viewer reads the library through, the way the
// host does when it resolves the viewer's access, and returns the number of
// statements that took.
func (g *shelfGuard) publish(viewer int64, policy libraryfilter.PluginTitlePolicy) int64 {
	g.t.Helper()
	ctx, stats := store.WithQueryStats(g.ctx)
	if err := g.s.PublishShelfAdmission(ctx, viewer, shelfGuardLibrary, shelfGuardLibrary, g.rank(viewer, policy)); err != nil {
		g.t.Fatal(err)
	}
	return stats.Queries()
}

// query is the request a library shelf makes for a page.
func (g *shelfGuard) query(viewer int64, policy libraryfilter.PluginTitlePolicy, sort string) BrowseQuery {
	rank := g.rank(viewer, policy)
	return BrowseQuery{
		LibraryID: shelfGuardLibrary, ViewerID: viewer, Level: "film", Sort: sort,
		Limit: shelfGuardPage, NoTotal: true, OrderedLibrary: true,
		MaxContentRating: policy.RatingCap, ShelfPolicy: &rank,
	}
}

func (g *shelfGuard) drain() {
	g.t.Helper()
	if err := store.DrainOnlineWork(g.ctx, g.db); err != nil {
		g.t.Fatal(err)
	}
}

type shelfGuardRows struct {
	entries, postings, cells, dictionary, policies, viewers, marks int64
}

func (g *shelfGuard) rows() shelfGuardRows {
	g.t.Helper()
	lib := shelfGuardLibrary
	return shelfGuardRows{
		entries:    g.count("SELECT COUNT(*) FROM plugin_shelf_entry WHERE library_id=?", lib),
		postings:   g.count("SELECT COUNT(*) FROM plugin_shelf_posting WHERE library_id=?", lib),
		cells:      g.count("SELECT COUNT(DISTINCT cell_id) FROM plugin_shelf_cell WHERE library_id=?", lib),
		dictionary: g.count("SELECT COUNT(*) FROM plugin_shelf_cell WHERE library_id=?", lib),
		policies:   g.count("SELECT COUNT(*) FROM plugin_shelf_policy WHERE library_id=?", lib),
		viewers:    g.count("SELECT COUNT(*) FROM plugin_shelf_viewer WHERE library_id=?", lib),
		marks:      g.count("SELECT COUNT(*) FROM plugin_shelf_admission_dirty WHERE library_id=?", lib),
	}
}

func (g *shelfGuard) progress() (epoch, built, pass, passSeq int64) {
	g.t.Helper()
	if err := g.db.QueryRowContext(g.ctx, "SELECT epoch,built,pass,pass_seq FROM plugin_shelf_library WHERE library_id=?",
		shelfGuardLibrary).Scan(&epoch, &built, &pass, &passSeq); err != nil {
		g.t.Fatal(err)
	}
	return epoch, built, pass, passSeq
}

// requireBuilt fails unless the index is complete: no pass is due and no
// item is marked. Readers use the index only then.
func (g *shelfGuard) requireBuilt() {
	g.t.Helper()
	epoch, built, _, _ := g.progress()
	if marks := g.rows().marks; built != epoch || marks != 0 {
		g.t.Fatalf("the index is not complete: built %d of epoch %d, %d marks", built, epoch, marks)
	}
}

// requireCurrent fails unless every row agrees with what it was derived
// from: an entry carries the order keys of its item or collection member, a
// posting carries its entry's cell and date, and nothing outlives its item.
func (g *shelfGuard) requireCurrent() {
	g.t.Helper()
	lib := shelfGuardLibrary
	for name, query := range map[string]string{
		"entries that disagree with their item": `SELECT COUNT(*) FROM plugin_shelf_entry e
			LEFT JOIN plugin_items i ON i.item_ref=e.source_ref
			WHERE e.library_id=? AND (i.item_ref IS NULL OR e.collection_id=0 AND
				(e.released<>i.released OR e.added_at<>i.added_at OR e.rating<>i.rating))`,
		"entries that disagree with their collection member": `SELECT COUNT(*) FROM plugin_shelf_entry e
			LEFT JOIN plugin_collection_items r ON r.collection_id=e.collection_id AND r.item_ref=e.item_ref AND r.live=1
			WHERE e.library_id=? AND e.collection_id>0 AND (r.item_ref IS NULL OR r.source_ref<>e.source_ref OR
				e.released<>r.released OR e.added_at<>r.added_at OR e.rating<>r.rating)`,
		"postings without an entry in their cell": `SELECT COUNT(*) FROM plugin_shelf_posting p
			WHERE p.library_id=? AND NOT EXISTS (SELECT 1 FROM plugin_shelf_entry e
				WHERE e.library_id=p.library_id AND e.source_ref=p.source_ref
					AND e.item_ref=p.item_ref AND e.cell=p.cell AND e.released=p.released)`,
		"entries in a cell nobody reads": `SELECT COUNT(*) FROM plugin_shelf_entry e
			WHERE e.library_id=? AND NOT EXISTS (SELECT 1 FROM plugin_shelf_cell c
				WHERE c.library_id=e.library_id AND c.cell_id=e.cell)`,
	} {
		if n := g.count(query, lib); n != 0 {
			g.t.Fatalf("%d %s", n, name)
		}
	}
}

func (g *shelfGuard) plan() shelfPlan {
	g.t.Helper()
	var raw string
	if err := g.db.QueryRowContext(g.ctx, "SELECT plan FROM plugin_shelf_library WHERE library_id=?", shelfGuardLibrary).Scan(&raw); err != nil {
		g.t.Fatal(err)
	}
	plan, err := decodeShelfPlan(raw)
	if err != nil {
		g.t.Fatal(err)
	}
	return plan
}

// requireLists fails unless the library's plan has exactly these posting
// lists.
func (g *shelfGuard) requireLists(want ...string) {
	g.t.Helper()
	var got []string
	for _, list := range g.plan().Lists {
		got = append(got, list.Key)
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		g.t.Fatalf("posting lists = %v, want %v", got, want)
	}
}

// step runs one online step in a background-writer transaction, the way the
// serving loop does. It returns what the step did, the statements and rows
// the database saw, and how long the transaction was open.
func (g *shelfGuard) step() (done bool, stats shelfSyncStats, recorded *store.QueryStats, held time.Duration) {
	g.t.Helper()
	ctx, recorded := store.WithQueryStats(g.ctx)
	began := time.Now()
	err := store.RunBackgroundTx(ctx, g.db, func(tx *sql.Tx) (err error) {
		done, stats, err = shelfChunkStep(ctx, tx, g.d, shelfGuardLibrary)
		return err
	})
	if err != nil {
		g.t.Fatal(err)
	}
	return done, stats, recorded, time.Since(began)
}

// The two statements that remove a bounded number of a library's marks: one
// chunk from the start of its marks, and the marks of the items of one chunk.
const (
	shelfGuardTakeMarks = "DELETE FROM plugin_shelf_admission_dirty WHERE (library_id,item_ref,writer) IN"
	shelfGuardDropMarks = "DELETE FROM plugin_shelf_admission_dirty WHERE library_id=? AND item_ref IN"
)

// requireMarkSeek fails unless the statement a step removed marks with seeks
// them in the mark index, by each of the keys given. A scan there would read
// every mark the library has, in every step.
func (g *shelfGuard) requireMarkSeek(recorded *store.QueryStats, statement string, args []any, keys ...string) {
	g.t.Helper()
	for _, ran := range recorded.Statements() {
		if !strings.HasPrefix(ran.SQL, statement) {
			continue
		}
		plan := g.explain(shelfGuardStatement{ran.SQL, args})
		if g.d == store.Postgres {
			if strings.Contains(plan, "Seq Scan on plugin_shelf_admission_dirty") || !strings.Contains(plan, "plugin_shelf_admission_dirty_pkey") {
				g.t.Fatalf("removing marks does not seek them by key:\n%s\n%s", plan, ran.SQL)
			}
			return
		}
		for _, key := range keys {
			seek := regexp.MustCompile(`SEARCH plugin_shelf_admission_dirty USING (COVERING )?INDEX \w+ \(` + regexp.QuoteMeta(key) + `\)`)
			if !seek.MatchString(plan) {
				g.t.Fatalf("removing marks does not seek them by (%s):\n%s\n%s", key, plan, ran.SQL)
			}
		}
		if strings.Contains(plan, "SCAN plugin_shelf_admission_dirty") || strings.Contains(plan, "TEMP B-TREE FOR ORDER BY") {
			g.t.Fatalf("removing marks reads more than the marks it removes:\n%s\n%s", plan, ran.SQL)
		}
		return
	}
	g.t.Fatalf("the step ran no statement beginning %q", statement)
}

type shelfGuardPass struct {
	steps int
	total shelfSyncStats
	held  []time.Duration
}

// longest and median describe how long the steps held the writer. They are
// logged for the reader and never compared with anything.
func (p shelfGuardPass) longest() time.Duration { return slices.Max(p.held) }

func (p shelfGuardPass) median() time.Duration {
	held := slices.Clone(p.held)
	slices.Sort(held)
	return held[len(held)/2]
}

func (p shelfGuardPass) all() time.Duration {
	var sum time.Duration
	for _, held := range p.held {
		sum += held
	}
	return sum
}

// pass runs online steps until the library's upkeep is done. Every step must
// stay inside one chunk: the items it evaluates, the rows it reads and
// writes, and its statements are bounded by the chunk and the number of
// policies, whatever the library holds.
func (g *shelfGuard) pass() shelfGuardPass {
	g.t.Helper()
	policies := int(g.rows().policies)
	views := int(g.count("SELECT COUNT(*) FROM plugin_shelf_policy WHERE library_id=? AND collection_id>0", shelfGuardLibrary))
	chunk := (&shelfState{policies: make([]shelfPolicy, policies)}).chunk()
	// A declared shelf has a list of its own, with a filter to evaluate.
	declared := 0
	for _, list := range g.plan().Lists {
		if list.Source == "" {
			declared++
		}
	}
	// An item has an entry in its library and one for each member of a
	// collection view it is. Each entry has a posting for each of its values
	// and for each declared list it is on.
	entries := 1 + g.picks
	most := entries * (1 + shelfGuardMaxValues + declared)
	var out shelfGuardPass
	for {
		done, stats, recorded, held := g.step()
		out.steps++
		out.total.add(stats)
		out.held = append(out.held, held)
		dictionary := int(g.rows().dictionary)
		statements := shelfGuardStatements(policies+declared, dictionary, stats.Items*entries*(1+declared))
		// The items, their stored entries, what each policy admits (a view's
		// policy answers for each member), their field values, the next keys
		// of the pass, and the cell dictionary.
		read := int64(chunk*(2+entries+policies-views+views*g.picks+declared+shelfGuardMaxValues) + dictionary + policies + 64)
		switch {
		case stats.Items > chunk:
			g.t.Fatalf("step %d evaluated %d items, more than a chunk of %d", out.steps, stats.Items, chunk)
		case stats.Rewritten > stats.Items:
			g.t.Fatalf("step %d rewrote %d of %d items", out.steps, stats.Rewritten, stats.Items)
		case stats.Written > stats.Rewritten*most || stats.Deleted > stats.Rewritten*most:
			g.t.Fatalf("step %d wrote %d and deleted %d rows for %d rewritten items, more than %d each",
				out.steps, stats.Written, stats.Deleted, stats.Rewritten, most)
		case stats.Statements > statements:
			g.t.Fatalf("step %d took %d statements for %d items and %d policies, want at most %d",
				out.steps, stats.Statements, stats.Items, policies, statements)
		case recorded.Queries() > int64(statements+16):
			g.t.Fatalf("step %d ran %d statements in its transaction, want at most %d", out.steps, recorded.Queries(), statements+16)
		case recorded.Rows() > read:
			g.t.Fatalf("step %d read %d rows, want at most %d", out.steps, recorded.Rows(), read)
		}
		if done {
			return out
		}
		if out.steps > g.items+16 {
			g.t.Fatal("the pass does not end")
		}
	}
}

// touch changes the rating of the first n films in one catalogue
// transaction, the way a sync that rewrites many items does. It returns the
// libraries whose marks the transaction left for online work and the
// statements it ran.
func (g *shelfGuard) touch(n int) ([]core.LibraryID, int64) {
	g.t.Helper()
	ctx, stats := store.WithQueryStats(g.ctx)
	tx, err := g.db.BeginTx(ctx, nil)
	if err != nil {
		g.t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE plugin_items SET rating=rating+0.01 WHERE library_id=? AND seq IN (
		SELECT seq FROM plugin_items WHERE library_id=? ORDER BY seq LIMIT ?)`, shelfGuardLibrary, shelfGuardLibrary, n); err != nil {
		g.t.Fatal(err)
	}
	deferred, err := commitCatalogueMarks(ctx, tx, g.d, false)
	if err != nil {
		g.t.Fatal(err)
	}
	return deferred, stats.Queries()
}

// bytes is the size on disk of the shelf tables with their indexes.
func (g *shelfGuard) bytes() int64 {
	g.t.Helper()
	names := make([]any, len(shelfTables))
	for i, table := range shelfTables {
		names[i] = table
	}
	in := store.Placeholders(len(names))
	if g.d == store.Postgres {
		return g.count(`SELECT CAST(COALESCE(SUM(pg_total_relation_size(c.oid)),0) AS BIGINT) FROM pg_class c
			JOIN pg_namespace n ON n.oid=c.relnamespace
			WHERE n.nspname=current_schema() AND c.relkind='r' AND c.relname IN (`+in+`)`, names...)
	}
	return g.count(`SELECT COALESCE(SUM(pgsize),0) FROM dbstat WHERE name IN (
		SELECT name FROM sqlite_schema WHERE tbl_name IN (`+in+`))`, names...)
}

// byteCeiling is the most the shelf tables may take for these rows. An entry
// is its row, its key and three order indexes; a posting is its row and two
// indexes. PostgreSQL pays a header for each of those tuples.
func (g *shelfGuard) byteCeiling(rows shelfGuardRows) int64 {
	entry, posting, small, fixed := int64(640), int64(352), int64(256), int64(256<<10)
	if g.d == store.Postgres {
		entry, posting, small, fixed = 1024, 640, 512, 1<<20
	}
	return rows.entries*entry + rows.postings*posting + (rows.dictionary+rows.policies+rows.viewers)*small + fixed
}

// The rows an item has in the index, and the rows a change to it writes, are
// bounded by the item alone: one entry, and one posting for each value on a
// posting list. Viewers and policies add nothing to either. A collection view
// adds the same again for each of its members, and nothing for anything else.
func TestShelfAdmissionRowsPerItemBound(t *testing.T) {
	g := newShelfGuard(t)
	const items = 500
	g.add(items)
	policies := shelfGuardPolicies(25)
	viewers := make([]int64, len(policies))

	// Publishing registers a policy and indexes nothing in the caller.
	viewers[0] = g.viewer()
	if statements := g.publish(viewers[0], policies[0]); statements > shelfGuardPublishStatements {
		t.Fatalf("publication ran %d statements, want at most %d", statements, shelfGuardPublishStatements)
	}
	if rows := g.rows(); rows.entries != 0 || rows.postings != 0 || rows.policies != 1 || rows.viewers != 1 {
		t.Fatalf("publication wrote item rows: %+v", rows)
	}
	// The lengths are many, so their list is bucketed the way the picker
	// buckets them.
	g.requireLists("n:length:int:step:50", "v:genre")
	g.pass()
	g.drain()
	g.requireBuilt()
	g.requireCurrent()

	wantEntries, wantPostings := shelfGuardExpected(items)
	one := g.rows()
	if one.entries != wantEntries || one.postings != wantPostings || one.cells != 1 || one.dictionary != 1 {
		t.Fatalf("one policy: %+v, want %d entries and %d postings in one cell", one, wantEntries, wantPostings)
	}

	// A viewer with the same rules shares the policy. Nothing is written for
	// any item and no pass is due.
	g.publish(g.viewer(), policies[0])
	g.requireBuilt()
	if shared := g.rows(); shared.entries != one.entries || shared.postings != one.postings ||
		shared.policies != 1 || shared.dictionary != 1 || shared.viewers != 2 {
		t.Fatalf("a second viewer with the same rules: %+v", shared)
	}

	// Twenty-four more policies. A pass moves each item to the cell of the
	// policies that admit it, once. The item still has one entry and the
	// same postings.
	for i := 1; i < len(policies); i++ {
		viewers[i] = g.viewer()
		if statements := g.publish(viewers[i], policies[i]); statements > shelfGuardPublishStatements {
			t.Fatalf("publication ran %d statements, want at most %d", statements, shelfGuardPublishStatements)
		}
	}
	if rows := g.rows(); rows.entries != one.entries || rows.postings != one.postings {
		t.Fatalf("publication wrote item rows: %+v", rows)
	}
	moved := g.pass()
	g.drain()
	g.requireBuilt()
	g.requireCurrent()
	many := g.rows()
	if many.entries != one.entries || many.postings != one.postings || many.policies != 25 {
		t.Fatalf("25 policies: %+v, want the %d entries and %d postings of one policy", many, one.entries, one.postings)
	}
	if moved.total.Items != items || moved.total.Rewritten > items || int64(moved.total.Written) > one.entries+one.postings {
		t.Fatalf("the pass for 24 new policies visited %d items, rewrote %d and wrote %d rows; want each of %d items once at most",
			moved.total.Items, moved.total.Rewritten, moved.total.Written, items)
	}
	// Seven patterns of blocked genres and five of rating caps: at most 35
	// sets of policies can admit a film, whatever the library holds.
	if many.cells < 2 || many.cells > 35 || many.dictionary > 315 {
		t.Fatalf("25 policies: %d cells and %d dictionary rows, want at most 35 and 315", many.cells, many.dictionary)
	}
	if most := g.count(`SELECT COALESCE(MAX(n),0) FROM (SELECT COUNT(*) AS n FROM plugin_shelf_entry
		WHERE library_id=? GROUP BY source_ref) per_item`, shelfGuardLibrary); most != 1 {
		t.Fatalf("an item has %d entries, want 1", most)
	}
	if most := g.count(`SELECT COALESCE(MAX(n),0) FROM (SELECT COUNT(*) AS n FROM plugin_shelf_posting
		WHERE library_id=? GROUP BY source_ref) per_item`, shelfGuardLibrary); most > shelfGuardMaxValues {
		t.Fatalf("an item has %d postings, want at most its %d values", most, shelfGuardMaxValues)
	}
	t.Logf("25 policies, %d items: %d entries, %d postings (%.2f rows an item), %d cells, %d dictionary rows",
		items, many.entries, many.postings, float64(many.entries+many.postings)/items, many.cells, many.dictionary)

	// More viewers on those policies write nothing for any item.
	for _, policy := range policies {
		g.publish(g.viewer(), policy)
	}
	g.requireBuilt()
	if crowded := g.rows(); crowded.entries != many.entries || crowded.postings != many.postings ||
		crowded.dictionary != many.dictionary || crowded.policies != 25 || crowded.viewers != 51 {
		t.Fatalf("25 more viewers: %+v", crowded)
	}

	// Doubling the library adds the new items' rows, written by the
	// transactions that stored them. The cells stay as they are: their
	// number follows the policies and never the items.
	g.add(items)
	g.requireBuilt()
	g.requireCurrent()
	wantEntries, wantPostings = shelfGuardExpected(2 * items)
	doubled := g.rows()
	if doubled.entries != wantEntries || doubled.postings != wantPostings ||
		doubled.cells != many.cells || doubled.dictionary != many.dictionary {
		t.Fatalf("twice the items: %+v, want %d entries, %d postings and the same %d cells", doubled, wantEntries, wantPostings, many.cells)
	}

	// A change to an item rewrites that item's rows and no others.
	changed := []int{10, 11, 12, 13, 14}
	refs := make([]any, len(changed))
	marks := make([]any, 0, 2*len(changed))
	wantRows := 0
	for i, n := range changed {
		refs[i] = string(shelfGuardRef(n))
		marks = append(marks, int64(shelfGuardLibrary), refs[i])
		wantRows += 1 + shelfGuardValues(n)
	}
	g.exec("UPDATE plugin_items SET rating=rating+0.25 WHERE item_ref IN ("+store.Placeholders(len(refs))+")", refs...)
	if marked := g.rows().marks; marked != int64(len(changed)) {
		t.Fatalf("%d marks for %d changed items", marked, len(changed))
	}
	_, stats, _, _ := g.step()
	if stats.Items != len(changed) || stats.Rewritten != len(changed) || stats.Written != wantRows || stats.Deleted != wantRows {
		t.Fatalf("changing %d items: %+v, want %d rows deleted and %d written", len(changed), stats, wantRows, wantRows)
	}
	if ceiling := shelfGuardStatements(len(policies), 0, len(changed)); stats.Statements > ceiling {
		t.Fatalf("changing %d items took %d statements with %d policies, want at most %d", len(changed), stats.Statements, len(policies), ceiling)
	}
	g.requireBuilt()
	g.requireCurrent()

	// An item that is marked and did not change is read and not written.
	g.exec("INSERT INTO plugin_shelf_admission_dirty(library_id,item_ref) VALUES "+
		strings.TrimSuffix(strings.Repeat("(?,?),", len(changed)), ","), marks...)
	_, stats, _, _ = g.step()
	if stats.Items != len(changed) || stats.Rewritten != 0 || stats.Written != 0 || stats.Deleted != 0 {
		t.Fatalf("checking %d unchanged items wrote rows: %+v", len(changed), stats)
	}
	g.requireBuilt()

	// The policy in every cell reads one range of each. The strictest reads
	// the few it is in. Both show what the exact predicate shows.
	strictest := len(policies) - 1
	g.requireSameAsExact([]shelfGuardShape{
		{"every cell, newest releases", g.query(viewers[0], policies[0], "released"), true},
		{"every cell, recently added", g.query(viewers[0], policies[0], "added"), true},
		{"every cell, best rated", g.query(viewers[0], policies[0], "rating"), true},
		{"strictest policy, newest releases", g.query(viewers[strictest], policies[strictest], "released"), true},
		{"strictest policy, recently added", g.query(viewers[strictest], policies[strictest], "added"), true},
	}, 2)

	// A collection view has rows for its members only: an entry each, with
	// that member's postings. A film the view shows three times, as itself
	// and as two of its reels, has three entries more. The view's viewers and
	// policies multiply nothing, like the library's.
	before := g.rows()
	g.picks = shelfGuardMaxPicks
	members := g.collect(func(n int) bool { return n%10 == 0 })
	for _, v := range []int{0, 1, strictest} {
		if statements := g.publishView(viewers[v], policies[v]); statements > shelfGuardPublishStatements {
			t.Fatalf("publishing a collection view ran %d statements, want at most %d", statements, shelfGuardPublishStatements)
		}
	}
	if rows := g.rows(); rows.entries != before.entries || rows.postings != before.postings || rows.policies != 28 {
		t.Fatalf("publishing a collection view wrote item rows: %+v", rows)
	}
	viewed := g.pass()
	g.drain()
	g.requireBuilt()
	g.requireCurrent()
	films := make([]int, g.items)
	for n := range films {
		films[n] = n
	}
	g.requireRows(films, members)
	memberFilms := len(slices.Compact(slices.Clone(members)))
	if viewed.total.Items != g.items || viewed.total.Rewritten != memberFilms {
		t.Fatalf("the pass for a collection view visited %d items and rewrote %d, want %d visited and its %d member films rewritten",
			viewed.total.Items, viewed.total.Rewritten, g.items, memberFilms)
	}
	if most := g.count(`SELECT COALESCE(MAX(n),0) FROM (SELECT COUNT(*) AS n FROM plugin_shelf_entry
		WHERE library_id=? GROUP BY source_ref) per_item`, shelfGuardLibrary); most != 1+shelfGuardMaxPicks {
		t.Fatalf("an item has %d entries, want %d: its own and one for each of its %d members", most, 1+shelfGuardMaxPicks, shelfGuardMaxPicks)
	}
	if most := g.count(`SELECT COALESCE(MAX(n),0) FROM (SELECT COUNT(*) AS n FROM plugin_shelf_posting
		WHERE library_id=? GROUP BY source_ref) per_item`, shelfGuardLibrary); most > (1+shelfGuardMaxPicks)*shelfGuardMaxValues {
		t.Fatalf("an item has %d postings, want at most its %d values for each of its %d entries", most, shelfGuardMaxValues, 1+shelfGuardMaxPicks)
	}
	// A change to a film the view shows three times rewrites that film's
	// rows, (1 + members) x (1 + values), and no others.
	const shown = 120
	if f := shelfGuardFilmOf(shown); f.reels != shelfGuardMaxPicks-1 || !slices.Contains(members, shown) {
		t.Fatalf("film %d is not a member with reels", shown)
	}
	g.exec("UPDATE plugin_items SET rating=rating+0.25 WHERE item_ref=?", string(shelfGuardRef(shown)))
	wantRows = (1 + shelfGuardMaxPicks) * (1 + shelfGuardValues(shown))
	_, stats, _, _ = g.step()
	if stats.Items != 1 || stats.Rewritten != 1 || stats.Written != wantRows || stats.Deleted != wantRows {
		t.Fatalf("changing a film with %d members: %+v, want %d rows deleted and %d written", shelfGuardMaxPicks, stats, wantRows, wantRows)
	}
	g.requireBuilt()
	g.requireCurrent()
	g.requireRows(films, members)
	t.Logf("a collection view of %d members over %d films: %d entries and %d postings more",
		len(members), memberFilms, g.rows().entries-before.entries, g.rows().postings-before.postings)
}

// A backfill is a sequence of bounded steps. One step evaluates at most one
// chunk of items, so the rows it reads and writes and the statements it runs
// are bounded by the chunk, not by the library. A pass keeps its place in the
// database, so a restart resumes it. A writer maintains a bounded number of
// its own items and leaves the rest to online work.
func TestShelfAdmissionBackfillChunkBound(t *testing.T) {
	g := newShelfGuard(t)
	const items = 1300
	g.add(items)
	policies := []libraryfilter.PluginTitlePolicy{{}, {RatingCap: "PG-13"}, {BlockedGenres: []string{"Horror"}}}
	viewers := make([]int64, len(policies))
	for i, policy := range policies {
		viewers[i] = g.viewer()
		if statements := g.publish(viewers[i], policy); statements > shelfGuardPublishStatements {
			t.Fatalf("publication ran %d statements, want at most %d", statements, shelfGuardPublishStatements)
		}
	}
	if rows := g.rows(); rows.entries != 0 || rows.postings != 0 {
		t.Fatalf("publication indexed items in the caller: %+v", rows)
	}
	// Until the pass ends, a page comes from the exact predicate.
	newest := g.query(viewers[0], policies[0], "released")
	if _, indexed, pages := g.read(newest, 1); indexed != 0 || pages != 1 {
		t.Fatalf("before the first pass: %d of %d pages came from the index", indexed, pages)
	}

	const chunk = shelfChunk // few policies leave the chunk at its full size
	first := g.pass()
	if want := items/chunk + 1; first.steps != want || first.total.Items != items {
		t.Fatalf("the first pass took %d steps over %d items, want %d steps over %d", first.steps, first.total.Items, want, items)
	}
	if first.total.Deleted != 0 {
		t.Fatalf("the first pass deleted %d rows of an empty index", first.total.Deleted)
	}
	g.requireBuilt()
	g.requireCurrent()
	g.drain() // the unit publication queued finds nothing left
	built := g.rows()
	if entries, postings := shelfGuardExpected(items); built.entries != entries || built.postings != postings ||
		int64(first.total.Written) != entries+postings {
		t.Fatalf("after the first pass: %+v and %d rows written, want %d entries and %d postings", built, first.total.Written, entries, postings)
	}
	if _, indexed, pages := g.read(newest, 1); indexed != 1 || pages != 1 {
		t.Fatalf("after the first pass: %d of %d pages came from the index", indexed, pages)
	}
	t.Logf("first pass: %d items in %d steps of at most %d; %d rows written (%.1f a step); longest step %s, median %s, all %s",
		items, first.steps, chunk, first.total.Written, float64(first.total.Written)/float64(first.steps),
		first.longest().Round(time.Microsecond), first.median().Round(time.Microsecond), first.all().Round(time.Microsecond))

	// A pass keeps its place. Make one due, run two chunks of it, and lose
	// the queue the way a restart does.
	g.exec("UPDATE plugin_shelf_library SET epoch=epoch+1 WHERE library_id=?", shelfGuardLibrary)
	for n := 1; n <= 2; n++ {
		done, stats, _, _ := g.step()
		if done || stats.Items != chunk || stats.Rewritten != 0 || stats.Written != 0 || stats.Deleted != 0 {
			t.Fatalf("chunk %d of a pass over a library that is already right: done=%t %+v", n, done, stats)
		}
		epoch, _, pass, at := g.progress()
		want := g.count("SELECT seq FROM plugin_items WHERE library_id=? ORDER BY seq LIMIT 1 OFFSET ?", shelfGuardLibrary, n*chunk-1)
		if pass != epoch || at != want {
			t.Fatalf("after chunk %d the pass is at key %d of epoch %d, want key %d of epoch %d", n, at, pass, want, epoch)
		}
	}
	g.drain() // nothing is queued, as after a restart
	if epoch, done, _, _ := g.progress(); done >= epoch {
		t.Fatalf("the pass finished without being queued: built %d of epoch %d", done, epoch)
	}
	// Starting again submits the library from its stored progress, and the
	// pass goes on from the chunk it had reached.
	if err := resumeShelfWork(g.ctx, g.db); err != nil {
		t.Fatal(err)
	}
	ctx, resumed := store.WithQueryStats(g.ctx)
	if err := store.DrainOnlineWork(ctx, g.db); err != nil {
		t.Fatal(err)
	}
	g.requireBuilt()
	var visited int64
	for _, statement := range resumed.Statements() {
		if strings.HasPrefix(statement.SQL, "SELECT item_ref,seq FROM plugin_items") {
			visited += statement.Rows
		}
	}
	if want := int64(items - 2*chunk); visited != want {
		t.Fatalf("the resumed pass visited %d items, want the %d after its saved position", visited, want)
	}
	if after := g.rows(); after != built {
		t.Fatalf("checking a library that is already right changed its rows: %+v, was %+v", after, built)
	}

	// A writer brings a few chunks of its own items up to date before it
	// commits.
	budget := shelfInlineChunks * chunk
	deferred, statements := g.touch(budget)
	if len(deferred) != 0 || g.rows().marks != 0 {
		t.Fatalf("a writer of %d items left %d marks for libraries %v", budget, g.rows().marks, deferred)
	}
	if ceiling := int64(shelfInlineChunks*shelfGuardStatements(len(policies), 0, chunk) + 32); statements > ceiling {
		t.Fatalf("a writer of %d items ran %d statements, want at most %d", budget, statements, ceiling)
	}
	g.requireBuilt()
	g.requireCurrent()

	// One item more and the transaction carries none of it. The marks stay
	// for online work, and readers use the exact predicate meanwhile.
	deferred, statements = g.touch(budget + 1)
	if !slices.Equal(deferred, []core.LibraryID{shelfGuardLibrary}) || g.rows().marks != int64(budget+1) {
		t.Fatalf("a writer of %d items deferred %v and left %d marks", budget+1, deferred, g.rows().marks)
	}
	if statements > 32 {
		t.Fatalf("a writer that defers its marks ran %d statements, want at most 32", statements)
	}
	if _, indexed, pages := g.read(newest, 1); indexed != 0 || pages != 1 {
		t.Fatalf("with marks pending: %d of %d pages came from the index", indexed, pages)
	}
	// Online work takes them a chunk at a time. A step seeks its chunk in the
	// mark index, so what it reads does not follow the marks that are left.
	read := int64(chunk*(3+len(policies)+shelfGuardMaxValues)) + g.rows().dictionary + int64(len(policies)) + 64
	for left := int64(budget + 1); left > 0; {
		done, stats, recorded, _ := g.step()
		if done || stats.Items == 0 || stats.Items > chunk || stats.Rewritten != stats.Items {
			t.Fatalf("an online step over marked items: done=%t %+v, want at most %d items, all rewritten", done, stats, chunk)
		}
		if recorded.Rows() > read {
			t.Fatalf("an online step over marked items read %d rows, want at most %d", recorded.Rows(), read)
		}
		if left == int64(budget+1) {
			g.requireMarkSeek(recorded, shelfGuardTakeMarks, []any{shelfGuardLibrary, chunk},
				"library_id=?", "library_id=? AND item_ref=? AND writer=?")
		}
		left -= int64(stats.Items)
		if marks := g.rows().marks; marks != left {
			t.Fatalf("%d marks left, want %d", marks, left)
		}
	}
	g.drain()
	g.requireBuilt()
	g.requireCurrent()
	if _, indexed, pages := g.read(newest, 1); indexed != 1 || pages != 1 {
		t.Fatalf("after the marks were consumed: %d of %d pages came from the index", indexed, pages)
	}
}

// A backlog of marks never costs one transaction more than a bounded piece.
// Rows written with SQL, as a fixture or a repair writes them, leave every
// item marked. While nothing is published, a writer drops a bounded number of
// those marks and leaves the rest. The first pass then takes the marks of the
// items it visits, so each item is still visited once, and the marks of items
// that are gone are taken a chunk at a time after it.
func TestShelfAdmissionMarkBacklogBound(t *testing.T) {
	g := newShelfGuard(t)
	const items = 1300
	g.add(items)
	// Every item is marked, and so are items that no longer exist. The keys
	// of those sort before the fixture's.
	const gone = shelfDropMarks + 300
	g.exec(`INSERT INTO plugin_shelf_admission_dirty(library_id,item_ref)
		SELECT library_id,item_ref FROM plugin_items WHERE library_id=?`, shelfGuardLibrary)
	g.exec(`WITH RECURSIVE n(v) AS (SELECT 1 UNION ALL SELECT v+1 FROM n WHERE v<?)
		INSERT INTO plugin_shelf_admission_dirty(library_id,item_ref) SELECT CAST(? AS BIGINT),'!gone-'||v FROM n`,
		gone, shelfGuardLibrary)
	if marks := g.rows().marks; marks != items+gone {
		t.Fatalf("%d marks, want %d", marks, items+gone)
	}

	// Nothing is published, so the marks mean nothing. A writer drops a
	// bounded number of them and leaves the rest to online work.
	deferred, statements := g.touch(0)
	left := int64(items + gone - shelfDropMarks)
	if !slices.Equal(deferred, []core.LibraryID{shelfGuardLibrary}) || g.rows().marks != left {
		t.Fatalf("a writer with nothing published deferred %v and left %d marks, want %d left", deferred, g.rows().marks, left)
	}
	if statements > 32 {
		t.Fatalf("a writer that drops marks ran %d statements, want at most 32", statements)
	}

	// The first publication starts a pass over every item. Until it ends
	// nothing reads the index, so the pass does not wait for the marks: it
	// takes those of the items it visits.
	policy := libraryfilter.PluginTitlePolicy{}
	viewer := g.viewer()
	g.publish(viewer, policy)
	done, stats, recorded, _ := g.step()
	if done || stats.Items != shelfChunk || stats.Rewritten != shelfChunk {
		t.Fatalf("the first chunk of the first pass: done=%t %+v, want %d items, all written", done, stats, shelfChunk)
	}
	if marks := g.rows().marks; marks != left-shelfChunk {
		t.Fatalf("after the first chunk %d marks are left, want %d", marks, left-shelfChunk)
	}
	g.requireMarkSeek(recorded, shelfGuardDropMarks, []any{shelfGuardLibrary, "[]"}, "library_id=? AND item_ref=?")

	// Each item is visited once. What the pass leaves are the marks of the
	// items that are gone, and those are taken a chunk at a time.
	const after = gone - shelfDropMarks
	rest := g.pass()
	if visited := stats.Items + rest.total.Items; visited != items+after {
		t.Fatalf("online work visited %d items, want each of %d once and %d that are gone", visited, items, after)
	}
	if want := items/shelfChunk + (after+shelfChunk-1)/shelfChunk + 1; rest.steps != want {
		t.Fatalf("the rest of the backlog took %d steps, want %d", rest.steps, want)
	}
	g.requireBuilt()
	g.requireCurrent()
	entries, postings := shelfGuardExpected(items)
	if rows := g.rows(); rows.entries != entries || rows.postings != postings ||
		int64(stats.Written+rest.total.Written) != entries+postings {
		t.Fatalf("after the backlog: %+v and %d rows written, want %d entries and %d postings",
			rows, stats.Written+rest.total.Written, entries, postings)
	}
	if _, indexed, pages := g.read(g.query(viewer, policy, "released"), 1); indexed != 1 || pages != 1 {
		t.Fatalf("after the backlog: %d of %d pages came from the index", indexed, pages)
	}
}

// The index's size on disk is bounded by its rows, and its rows by the
// items. More policies add dictionary rows and no item rows.
func TestShelfAdmissionGrowthBound(t *testing.T) {
	g := newShelfGuard(t)
	const items = 1000
	g.add(items)
	empty := g.bytes()
	policies := shelfGuardPolicies(25)
	for _, policy := range policies[:8] {
		g.publish(g.viewer(), policy)
	}
	g.pass()
	g.drain()
	g.requireBuilt()

	rows, size := g.rows(), g.bytes()
	wantEntries, wantPostings := shelfGuardExpected(items)
	if rows.entries != wantEntries || rows.postings != wantPostings {
		t.Fatalf("8 policies: %+v, want %d entries and %d postings", rows, wantEntries, wantPostings)
	}
	if ceiling := g.byteCeiling(rows); size > ceiling {
		t.Fatalf("the index takes %d bytes for %d entries and %d postings, want at most %d", size, rows.entries, rows.postings, ceiling)
	}
	t.Logf("8 policies, %d items: %d bytes on disk (%d before any row), %.0f bytes an item, %.2f rows an item",
		items, size, empty, float64(size-empty)/items, float64(rows.entries+rows.postings)/items)

	// Seventeen more policies rewrite each item once and leave the same
	// number of rows.
	for _, policy := range policies[8:] {
		g.publish(g.viewer(), policy)
	}
	g.pass()
	g.drain()
	g.requireBuilt()
	more := g.rows()
	if more.entries != rows.entries || more.postings != rows.postings {
		t.Fatalf("25 policies: %+v, want the %d entries and %d postings of 8 policies", more, rows.entries, rows.postings)
	}
	if g.d == store.Postgres {
		// The rows a rewrite replaced stay in the files until vacuum.
		return
	}
	grown := g.bytes()
	if ceiling := g.byteCeiling(more); grown > ceiling {
		t.Fatalf("with 25 policies the index takes %d bytes for %d entries and %d postings, want at most %d", grown, more.entries, more.postings, ceiling)
	}
	t.Logf("25 policies, %d items: %d bytes on disk, %.0f bytes an item, %d dictionary rows",
		items, grown, float64(grown-empty)/items, more.dictionary)
}

func shelfGuardRetired(g *shelfGuard) int64 {
	g.t.Helper()
	names := []any{"plugin_shelf_admission", "plugin_shelf_text_release", shelfRatingIndex("released", "DESC")}
	in := store.Placeholders(len(names))
	if g.d == store.Postgres {
		return g.count(`SELECT COUNT(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
			WHERE n.nspname=current_schema() AND c.relname IN (`+in+`)`, names...)
	}
	return g.count("SELECT COUNT(*) FROM sqlite_schema WHERE name IN ("+in+")", names...)
}

// A database that ran the first shelf admission still has its tables and
// its order indexes. Nothing drops them before the server listens: starting
// only queues the work, and each online step drops one object.
func TestShelfAdmissionUpgradeRetiresOldTablesOnline(t *testing.T) {
	g := newShelfGuard(t)
	g.add(50)
	for _, ddl := range []string{
		"CREATE TABLE plugin_shelf_admission (library_id BIGINT NOT NULL, item_ref TEXT NOT NULL)",
		"INSERT INTO plugin_shelf_admission(library_id,item_ref) SELECT library_id,item_ref FROM plugin_items",
		"CREATE TABLE plugin_shelf_text_release (library_id BIGINT NOT NULL, item_ref TEXT NOT NULL)",
		"CREATE INDEX " + shelfRatingIndex("released", "DESC") + " ON plugin_items(library_id,rating_level,released DESC,item_ref)",
	} {
		g.exec(ddl)
	}
	g.drain()
	if err := resumeShelfWork(g.ctx, g.db); err != nil {
		t.Fatal(err)
	}
	if left := shelfGuardRetired(g); left != 3 {
		t.Fatalf("resuming dropped objects itself: %d of 3 left", left)
	}
	step := retireShelfObjects(g.d)
	run := func() (done bool) {
		t.Helper()
		ctx, stats := store.WithQueryStats(g.ctx)
		if err := store.RunBackgroundTx(ctx, g.db, func(tx *sql.Tx) (err error) {
			done, err = step(ctx, tx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if stats.Queries() > 8 {
			t.Fatalf("a retirement step ran %d statements, want at most 8", stats.Queries())
		}
		return done
	}
	for want := int64(2); want >= 0; want-- {
		if done := run(); done {
			t.Fatalf("retirement reported done with %d objects left", shelfGuardRetired(g))
		}
		if left := shelfGuardRetired(g); left != want {
			t.Fatalf("one step left %d objects, want %d", left, want)
		}
	}
	if !run() {
		t.Fatal("retirement is not done with nothing left")
	}
	// The work resuming queued finds nothing left either.
	g.drain()
	if n := g.count("SELECT COUNT(*) FROM plugin_items WHERE library_id=?", shelfGuardLibrary); n != 50 {
		t.Fatalf("%d items after the old tables were dropped, want 50", n)
	}
}

// The schema migration creates empty tables with their indexes and drops
// triggers. A statement of any other kind, such as an index on plugin_items
// or a copy of its rows, would run before the server listens and take as
// long as the library is large.
func TestShelfAdmissionMigrationDoesNoLibraryWork(t *testing.T) {
	allowed := regexp.MustCompile(`^(` +
		`CREATE TABLE IF NOT EXISTS plugin_shelf_\w+ \(` +
		`|CREATE (UNIQUE )?INDEX IF NOT EXISTS plugin_shelf_\w+ ON plugin_shelf_\w+\(` +
		`|DROP TRIGGER IF EXISTS \w+( ON \w+)?$` +
		`|DROP FUNCTION IF EXISTS \w+\(\)$)`)
	for _, d := range []store.Dialect{store.SQLite, store.Postgres} {
		statements := 0
		for _, statement := range strings.Split(shelfSchemaDDL(d), ";") {
			statement = strings.TrimSpace(statement)
			if statement == "" {
				continue
			}
			statements++
			if !allowed.MatchString(statement) {
				t.Errorf("the shelf schema migration does more than create empty tables: %s", statement)
			}
		}
		if statements < len(shelfTables) {
			t.Errorf("the shelf schema migration has %d statements, fewer than its %d tables", statements, len(shelfTables))
		}
	}
}

// TestShelfAdmissionFirstStartScale measures the first start of a library
// that has items and no index, which is the upgrade from a release without
// shelf admission. It runs only when ETHER_SHELF_SCALE names a number of
// items, on a database file under TMPDIR (or the PostgreSQL test server),
// and logs what a lab gate compares: steps, rows and bytes, and how long the
// steps held the writer. Its assertions are the bounds of the small tests.
func TestShelfAdmissionFirstStartScale(t *testing.T) {
	items, _ := strconv.Atoi(os.Getenv("ETHER_SHELF_SCALE"))
	if items <= 0 {
		t.Skip("set ETHER_SHELF_SCALE to a number of items to measure a first start at that size")
	}
	var db *sql.DB
	if os.Getenv(store.TestPostgresEnv) == "" {
		var err error
		if db, err = store.Open(context.Background(), t.TempDir()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
	}
	g := openShelfGuard(t, db, shelfGuardDecl())
	g.batch = 1000
	began := time.Now()
	g.add(items)
	t.Logf("stored %d items in %s", items, time.Since(began).Round(time.Millisecond))
	var catalogue int64
	if g.d == store.SQLite {
		catalogue = g.count("SELECT COALESCE(SUM(pgsize),0) FROM dbstat")
	}

	policies := shelfGuardPolicies(9)
	viewers := make([]int64, len(policies))
	for i, policy := range policies[:8] {
		viewers[i] = g.viewer()
		if statements := g.publish(viewers[i], policy); statements > shelfGuardPublishStatements {
			t.Fatalf("publication ran %d statements, want at most %d", statements, shelfGuardPublishStatements)
		}
	}
	if rows := g.rows(); rows.entries != 0 || rows.postings != 0 {
		t.Fatalf("publication indexed items in the caller: %+v", rows)
	}
	first := g.pass()
	g.drain()
	g.requireBuilt()
	rows, size := g.rows(), g.bytes()
	wantEntries, wantPostings := shelfGuardExpected(items)
	if rows.entries != wantEntries || rows.postings != wantPostings {
		t.Fatalf("first pass: %+v, want %d entries and %d postings", rows, wantEntries, wantPostings)
	}
	if ceiling := g.byteCeiling(rows); size > ceiling {
		t.Fatalf("the index takes %d bytes for %d entries and %d postings, want at most %d", size, rows.entries, rows.postings, ceiling)
	}
	t.Logf("first start, %d items, 8 policies: %d steps; %d rows written (%.0f a step); longest step %s, median %s, all %s",
		items, first.steps, first.total.Written, float64(first.total.Written)/float64(first.steps),
		first.longest().Round(time.Microsecond), first.median().Round(time.Microsecond), first.all().Round(time.Millisecond))
	t.Logf("index: %d entries, %d postings, %d cells; %d bytes on disk, %.0f bytes an item; the database held %d bytes before it",
		rows.entries, rows.postings, rows.cells, size, float64(size)/float64(items), catalogue)

	// A policy that is new to the library moves the items it changes the
	// cell of, once each, in the same bounded steps.
	viewers[8] = g.viewer()
	g.publish(viewers[8], policies[8])
	second := g.pass()
	g.drain()
	g.requireBuilt()
	if after := g.rows(); after.entries != rows.entries || after.postings != rows.postings || second.total.Rewritten > items {
		t.Fatalf("a ninth policy: %+v after rewriting %d items, want the same rows and each item once at most", after, second.total.Rewritten)
	}
	t.Logf("a ninth policy: %d steps; %d of %d items rewritten; longest step %s, median %s, all %s; %d bytes on disk",
		second.steps, second.total.Rewritten, items, second.longest().Round(time.Microsecond),
		second.median().Round(time.Microsecond), second.all().Round(time.Millisecond), g.bytes())

	// Pages after the build cost what they cost in a small library.
	for _, shape := range []shelfGuardShape{
		{"newest releases", g.query(viewers[0], policies[0], "released"), true},
		{"recently added", g.query(viewers[0], policies[0], "added"), true},
		{"a genre", g.facet(g.query(viewers[0], policies[0], "released"), "genre", "Documentary"), true},
		{"a rare genre", g.facet(g.query(viewers[0], policies[0], "released"), "genre", "Rare"), true},
		{"a length", g.facet(g.query(viewers[0], policies[0], "released"), "length", "100..149"), true},
	} {
		ctx, stats := store.WithQueryStats(g.ctx)
		began := time.Now()
		page, err := g.s.Browse(ctx, shape.q)
		took := time.Since(began)
		if err != nil {
			t.Fatal(err)
		}
		if !shelfGuardIndexed(stats) || stats.Writes() != 0 || stats.Queries() > shelfGuardBrowseStatements ||
			stats.Rows() > shelfGuardBrowseRows {
			t.Fatalf("%s: indexed=%t, %d writes, %d statements, %d rows; want an index read of at most %d statements and %d rows",
				shape.name, shelfGuardIndexed(stats), stats.Writes(), stats.Queries(), stats.Rows(), shelfGuardBrowseStatements, shelfGuardBrowseRows)
		}
		t.Logf("%s: %d items, %d statements, %d rows, %s", shape.name, len(page.Items), stats.Queries(), stats.Rows(), took.Round(time.Microsecond))
	}
}
