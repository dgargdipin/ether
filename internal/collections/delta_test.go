package collections

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestCollectionDeltaRejectsSupersededBuild(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	f := newDeltaFixture(t, now)
	f.seed(rand.New(rand.NewPCG(7, 7)), 10, 4)
	f.addSpec(deltaSpecs()[0])
	row := f.row(0)
	st, err := f.svc.readDeltaState(f.ctx, row.id, row.rawSpec)
	if err != nil || st == nil {
		t.Fatalf("reading delta state: %v, %v", st, err)
	}
	// A competing publisher can change the members while keeping both the
	// journal position and the second-resolution timestamp.
	if _, err := f.svc.db.ExecContext(f.ctx, `UPDATE collections_specs SET build_hash=? WHERE id=?`, "new-build", row.id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.storeDelta(f.ctx, row, st, nil, &buildResult{}, st.changePos, now); !errors.Is(err, errBuildSuperseded) {
		t.Fatalf("stale delta: got %v, want %v", err, errBuildSuperseded)
	}
	if got := f.row(0).buildHash; got != "new-build" {
		t.Fatalf("delta replaced competing build: got hash %q", got)
	}
}

// deltaFixture is a catalogue and collections service on a test clock, with
// the titles it stored so edits can change them.
type deltaFixture struct {
	t      *testing.T
	ctx    context.Context
	cat    *catalog.Catalog
	svc    *Service
	clock  *time.Time
	titles map[core.RatingKey]core.Title
	shows  []core.RatingKey
	nextID int64
	specs  []*specRow
}

var deltaGenres = []string{"Action", "Drama", "Comedy", "Horror", "Science Fiction"}

func newDeltaFixture(t *testing.T, now time.Time) *deltaFixture {
	t.Helper()
	ctx := t.Context()
	db := store.OpenTest(t)
	clock := now
	clockFn := func() time.Time { return clock }
	cat, err := catalog.New(db, nil, config.Catalog{}, nil, catalog.WithNow(clockFn))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cat.Close)
	svc, err := New(db, cat, nil, WithNow(clockFn))
	if err != nil {
		t.Fatal(err)
	}
	return &deltaFixture{t: t, ctx: ctx, cat: cat, svc: svc, clock: &clock, titles: map[core.RatingKey]core.Title{}, nextID: 1}
}

// title makes a catalogue title; recent ones are released near now.
func (f *deltaFixture) title(r *rand.Rand, show bool, released time.Time) core.Title {
	id := f.nextID
	f.nextID++
	key, typ := core.MovieKey(id), core.TypeMovie
	if show {
		key, typ = core.ShowKey(id), core.TypeShow
	}
	x := core.Title{Key: key, Type: typ, IDs: core.IDs{TMDB: id}, Title: fmt.Sprintf("Title %c%d", 'a'+rune(r.IntN(26)), id),
		Language: "en", Rating: float64(r.IntN(100)) / 10, VoteCount: 10 + r.IntN(5000), Popularity: float64(r.IntN(500)) / 4,
		Runtime: time.Duration(60+r.IntN(90)) * time.Minute, Released: released, Year: released.Year()}
	for j, g := range deltaGenres {
		if r.IntN(3) == 0 || j == int(id)%len(deltaGenres) {
			x.Genres = append(x.Genres, g)
		}
	}
	return x
}

func (f *deltaFixture) store(titles ...core.Title) {
	f.t.Helper()
	if err := f.cat.UpsertDetailedTitles(f.ctx, titles); err != nil {
		f.t.Fatal(err)
	}
	for _, x := range titles {
		if _, ok := f.titles[x.Key]; !ok && x.Type == core.TypeShow {
			f.shows = append(f.shows, x.Key)
		}
		f.titles[x.Key] = x
	}
}

// seed stores the titles near now first, from a fixed seed, so they are
// the same at every scale: recent titles released in the last weeks (some
// due in the next days) and recent episodes of their shows. Then it stores
// n titles released long ago, from r, with old episodes.
func (f *deltaFixture) seed(r *rand.Rand, n, recent int) {
	now := *f.clock
	near := rand.New(rand.NewPCG(1, 2))
	var batch []core.Title
	for i := range recent {
		released := now.Add(-time.Duration(near.IntN(40*24)) * time.Hour)
		if i%4 == 0 {
			released = now.Add(time.Duration(1+near.IntN(6*24)) * time.Hour)
		}
		batch = append(batch, f.title(near, i%3 == 0, released))
	}
	f.store(batch...)
	for _, show := range slices.Clone(f.shows) {
		if show.TMDB()%2 == 0 {
			f.episode(show, now.Add(-time.Duration(near.IntN(60*24))*time.Hour))
		}
	}
	batch = nil
	for i := range n {
		released := time.Date(1950+i%70, time.Month(1+i%12), 1+i%28, 0, 0, 0, 0, time.UTC)
		batch = append(batch, f.title(r, i%5 == 0, released))
	}
	f.store(batch...)
	for _, x := range batch {
		if x.Type == core.TypeShow && x.Key.TMDB()%2 == 0 {
			f.episode(x.Key, x.Released.AddDate(1, 0, 0))
		}
	}
}

// episode stores an episode of show airing at when.
func (f *deltaFixture) episode(show core.RatingKey, when time.Time) {
	f.t.Helper()
	n := int(f.nextID)
	f.nextID++
	ep := core.Title{Key: core.EpisodeKey(show.TMDB(), 1, n), Type: core.TypeEpisode, ShowKey: show, Season: 1, Episode: n,
		Title: fmt.Sprintf("Episode %d", n), Released: when}
	if err := f.cat.UpsertTitle(f.ctx, ep, true); err != nil {
		f.t.Fatal(err)
	}
}

func (f *deltaFixture) addSpec(sp core.CollectionSpec) {
	f.t.Helper()
	sp.Sources = []core.CollectionSource{{Kind: "catalog"}}
	if sp.Match == "" {
		sp.Match = MatchAll
	}
	sp.BrowseInApps = true
	created, err := f.svc.CreateSpecDeferred(f.ctx, sp)
	if err != nil {
		f.t.Fatal(err)
	}
	row, err := f.svc.rowByID(f.ctx, created.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	if !f.svc.deltaCapable(f.ctx, row.spec) {
		f.t.Fatalf("%s: deltas cannot keep this spec", sp.Name)
	}
	if _, err := f.svc.build(f.ctx, row); err != nil {
		f.t.Fatal(err)
	}
	f.specs = append(f.specs, row)
}

func (f *deltaFixture) row(i int) *specRow {
	f.t.Helper()
	row, err := f.svc.rowByID(f.ctx, idString(f.specs[i].id))
	if err != nil {
		f.t.Fatal(err)
	}
	return row
}

// deltaSpecs are the collections the delta tests keep: an unlimited
// date-added one, a limited one, a date window, a title order with a rule,
// a rating order with an exclusion, and a shows-only display-added window.
func deltaSpecs() []core.CollectionSpec {
	return []core.CollectionSpec{
		{Name: "Recently added", MediaType: MediaMixed, Sort: "added", SortDesc: true},
		{Name: "Top action", MediaType: MediaMixed, Sort: "popularity", SortDesc: true, Limit: 20,
			Rules: []core.CollectionRule{pr("genre", "in", []string{"Action"})}},
		{Name: "New releases", MediaType: MediaMovie, Sort: "released", SortDesc: true,
			Rules: []core.CollectionRule{pr("released", "within", "30d")}},
		{Name: "Well rated A to Z", MediaType: MediaMixed, Sort: "title",
			Rules: []core.CollectionRule{pr("rating", "gte", 7)}},
		{Name: "Best but no drama", MediaType: MediaMixed, Sort: "rating", SortDesc: true,
			Exclude: []core.CollectionRule{pr("genre", "in", []string{"Drama"})}},
		{Name: "Shows with new episodes", MediaType: MediaShow, Sort: "added", SortDesc: true,
			Rules: []core.CollectionRule{pr("displayAddedAt", "within", "14d")}},
	}
}

// checkParity refreshes every spec by a delta and compares what it stored
// with a full evaluation now.
func (f *deltaFixture) checkParity(label string) {
	f.t.Helper()
	for i := range f.specs {
		row := f.row(i)
		d, err := f.svc.refreshDelta(f.ctx, row)
		if err != nil {
			f.t.Fatalf("%s: %s: delta refresh: %v", label, row.spec.Name, err)
		}
		ms, err := f.svc.deltaMembers(f.ctx, row, d)
		if err != nil {
			f.t.Fatal(err)
		}
		f.svc.mu.Lock()
		f.svc.members[row.id] = ms
		f.svc.mu.Unlock()
		want, err := f.svc.evaluate(f.ctx, row.spec, evalOptions{seed: row.spec.Name})
		if err != nil {
			f.t.Fatal(err)
		}
		stored, _, err := f.svc.loadMembers(f.ctx, row.id)
		if err != nil {
			f.t.Fatal(err)
		}
		if !slices.Equal(stored, want.keys) {
			f.t.Fatalf("%s: %s: stored members differ from a full evaluation\n got %v\nwant %v", label, row.spec.Name, stored, want.keys)
		}
		if !slices.Equal(ms.keys, want.keys) {
			f.t.Fatalf("%s: %s: cached members differ from a full evaluation\n got %v\nwant %v", label, row.spec.Name, ms.keys, want.keys)
		}
		after := f.row(i)
		if after.itemCount != want.itemCount() {
			f.t.Fatalf("%s: %s: item count %d, want %d", label, row.spec.Name, after.itemCount, want.itemCount())
		}
		if len(want.keys) == 0 {
			f.t.Logf("%s: %s: no members", label, row.spec.Name)
		}
	}
}

// TestCollectionDeltaParity edits the catalogue in random bursts and
// checks, after each, that every collection a delta keeps holds the same
// members in the same order as a full evaluation.
func TestCollectionDeltaParity(t *testing.T) {
	for _, scale := range []int{1, 10} {
		t.Run(fmt.Sprintf("%dx", scale), func(t *testing.T) { testCollectionDeltaParity(t, scale) })
	}
}

func testCollectionDeltaParity(t *testing.T, scale int) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	f := newDeltaFixture(t, now)
	r := rand.New(rand.NewPCG(42, uint64(scale)))
	f.seed(r, 150*scale, 60)
	for _, sp := range deltaSpecs() {
		f.addSpec(sp)
	}
	f.checkParity("seeded")
	keys := func() []core.RatingKey {
		out := make([]core.RatingKey, 0, len(f.titles))
		for k := range f.titles {
			out = append(out, k)
		}
		slices.Sort(out)
		return out
	}
	for burst := range 8 {
		all := keys()
		pick := func() core.Title { return f.titles[all[r.IntN(len(all))]] }
		var hidden []core.RatingKey
		for range 6 + r.IntN(10) {
			x := pick()
			cur := *f.clock
			switch r.IntN(10) {
			case 0:
				x.Popularity = float64(r.IntN(2000)) / 4
			case 1:
				x.Rating, x.VoteCount = float64(r.IntN(100))/10, 10+r.IntN(5000)
			case 2:
				x.Genres = nil
				for _, g := range deltaGenres {
					if r.IntN(2) == 0 {
						x.Genres = append(x.Genres, g)
					}
				}
			case 3:
				// Into the coming days (a later burst crosses it), or into
				// the recent past.
				x.Released = cur.Add(time.Duration(r.IntN(10*24)-5*24) * time.Hour)
				x.Year = x.Released.Year()
			case 4:
				x.Title = fmt.Sprintf("%c renamed %d", 'A'+rune(r.IntN(26)), x.Key.TMDB())
			case 5:
				// A new title at the front of the date-added order.
				x = f.title(r, r.IntN(3) == 0, cur.Add(-time.Duration(1+r.IntN(30))*time.Minute))
				x.Popularity, x.Rating, x.Title = 900, 9.9, "Aaa new "+fmt.Sprint(f.nextID)
				x.Genres = []string{"Action"}
			case 6:
				if _, err := f.svc.db.ExecContext(f.ctx, `UPDATE catalog_titles SET browsable=0 WHERE key=?`, int64(x.Key)); err != nil {
					t.Fatal(err)
				}
				hidden = append(hidden, x.Key)
				continue
			case 7:
				if _, err := f.svc.db.ExecContext(f.ctx, `DELETE FROM catalog_titles WHERE key=?`, int64(x.Key)); err != nil {
					t.Fatal(err)
				}
				delete(f.titles, x.Key)
				continue
			case 8:
				if len(f.shows) > 0 {
					show := f.shows[r.IntN(len(f.shows))]
					if _, ok := f.titles[show]; ok {
						f.episode(show, cur.Add(time.Duration(r.IntN(6*24)-3*24)*time.Hour))
					}
				}
				continue
			default:
				x.Popularity += 50
				x.Rating = min(10, x.Rating+1)
			}
			f.store(x)
		}
		f.checkParity(fmt.Sprintf("burst %d", burst))
		if len(hidden) > 0 && burst%2 == 1 {
			// A hidden title returns.
			if err := f.cat.PromoteTitles(f.ctx, hidden[:1]); err != nil {
				t.Fatal(err)
			}
		}
		*f.clock = f.clock.Add(time.Duration(1+r.IntN(72)) * time.Hour)
		f.checkParity(fmt.Sprintf("after burst %d, %s later", burst, f.clock.Sub(now)))
		if burst == 3 {
			f.rebuildAll()
		}
	}
}

// rebuildAll stores a full evaluation of every spec over the members the
// deltas placed: members that keep their order keep their positions, and
// what is stored is the evaluation.
func (f *deltaFixture) rebuildAll() {
	f.t.Helper()
	ctx := context.WithValue(f.ctx, freshListContextKey{}, true)
	for i := range f.specs {
		row := f.row(i)
		var before []memberRow
		f.readRows(row.id, &before)
		if _, err := f.svc.build(ctx, row); err != nil {
			f.t.Fatal(err)
		}
		var after []memberRow
		f.readRows(row.id, &after)
		want, err := f.svc.evaluate(f.ctx, row.spec, evalOptions{seed: row.spec.Name})
		if err != nil {
			f.t.Fatal(err)
		}
		got := make([]core.RatingKey, len(after))
		for j, m := range after {
			got[j] = m.key
		}
		if !slices.Equal(got, want.keys) {
			f.t.Fatalf("rebuild: %s: stored members differ from a full evaluation", row.spec.Name)
		}
		was := map[core.RatingKey]int64{}
		for _, m := range before {
			was[m.key] = m.pos
		}
		for _, m := range after {
			if p, ok := was[m.key]; ok && p != m.pos {
				f.t.Fatalf("rebuild: %s: an unchanged collection moved %v from %d to %d", row.spec.Name, m.key, p, m.pos)
			}
		}
	}
}

func (f *deltaFixture) readRows(id int64, out *[]memberRow) {
	f.t.Helper()
	tx, err := f.svc.db.BeginTx(f.ctx, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	defer tx.Rollback()
	rows, err := readMemberRows(f.ctx, tx, id)
	if err != nil {
		f.t.Fatal(err)
	}
	*out = rows
}

// TestCollectionDeltaCensus refreshes every collection after one title edit
// at 1x and 10x the catalogue: each refresh is a delta of the same
// statements, reading a bounded number of rows.
func TestCollectionDeltaCensus(t *testing.T) {
	type cost struct{ queries, rows int64 }
	costs := map[int][]cost{}
	var names []string
	for _, scale := range []int{1, 10} {
		now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
		f := newDeltaFixture(t, now)
		r := rand.New(rand.NewPCG(7, 7))
		f.seed(r, 300*scale, 40)
		names = nil
		for _, sp := range deltaSpecs() {
			f.addSpec(sp)
			names = append(names, sp.Name)
		}
		// One edit: a recent member of the date-added collection (the same
		// title at every scale) becomes more popular and better rated.
		first, _, err := f.svc.loadMembers(f.ctx, f.specs[0].id)
		if err != nil || len(first) < 3 {
			t.Fatalf("date-added collection: %v members, %v", len(first), err)
		}
		x := f.titles[first[2]]
		x.Popularity, x.Rating, x.Genres = 700, 9.5, append(slices.Clone(x.Genres), "Action")
		f.store(x)
		*f.clock = f.clock.Add(time.Hour)
		for i := range f.specs {
			row := f.row(i)
			before := row.buildHash
			// A scheduled refresh immediately after a restart has no
			// cached members. It still has to do bounded work.
			delete(f.svc.members, row.id)
			ctx, stats := store.WithQueryStats(context.WithValue(f.ctx, scanBuildKey{}, true))
			ms, err := f.svc.build(ctx, row)
			if err != nil || ms == nil || !ms.deferredKeys {
				t.Fatalf("scheduled delta: %v, %v", ms, err)
			}
			costs[scale] = append(costs[scale], cost{stats.Queries(), stats.Rows()})
			after := f.row(i)
			want, err := f.svc.evaluate(f.ctx, row.spec, evalOptions{seed: row.spec.Name})
			if err != nil {
				t.Fatal(err)
			}
			stored, _, _ := f.svc.loadMembers(f.ctx, row.id)
			if !slices.Equal(stored, want.keys) {
				t.Fatalf("%dx %s: members differ from a full evaluation", scale, row.spec.Name)
			}
			t.Logf("%dx %-24s %3d statements, %4d rows, %d members, changed %v", scale, row.spec.Name,
				stats.Queries(), stats.Rows(), len(stored), before != after.buildHash)
		}
	}
	for i, name := range names {
		one, ten := costs[1][i], costs[10][i]
		if one.queries != ten.queries {
			t.Errorf("%s: %d statements at 1x, %d at 10x", name, one.queries, ten.queries)
		}
		// The edited title, the titles near now (the same at every scale)
		// and the neighbours a placement reads.
		if ten.rows > 200 || ten.rows > one.rows+10 {
			t.Errorf("%s: %d rows at 1x, %d at 10x", name, one.rows, ten.rows)
		}
	}
}
