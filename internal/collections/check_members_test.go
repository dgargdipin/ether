package collections_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

// TestCheckMembersBatchParity verifies that CheckMembers and CheckMembersBatch
// enforce visibility, mixed section scoping, scanLimit, and non-member rejection
// identically to Get + Items.
func TestCheckMembersBatchParity(t *testing.T) {
	e := newEnv(t)
	owner := &core.User{ID: 1, IsOwner: true}
	other := &core.User{ID: 2}

	m1, m2 := core.MovieKey(101), core.MovieKey(102)
	s1 := core.ShowKey(501)
	missing := core.MovieKey(999999)

	ownerOnly := spec("Owner Movies", "movie", []core.CollectionSource{{Kind: "titles", Keys: []string{m1.String(), m2.String()}}})
	ownerOnly.OwnerUserID = owner.ID
	cOwner, err := e.svc.CreateSpec(e.ctx, ownerOnly)
	if err != nil {
		t.Fatal(err)
	}
	ownerKey := core.SmartKey(mustInt(t, cOwner.ID))

	mixed := spec("Shared Mixed", "mixed", []core.CollectionSource{{Kind: "titles", Keys: []string{m1.String(), s1.String(), m2.String()}}})
	cMixed, err := e.svc.CreateSpec(e.ctx, mixed)
	if err != nil {
		t.Fatal(err)
	}
	mixedKey := core.SmartKey(mustInt(t, cMixed.ID))
	mixedMovies := core.SectionCollectionKey(mixedKey, core.TypeMovie)
	mixedShows := core.SectionCollectionKey(mixedKey, core.TypeShow)

	// Owner sees both; want matching actual members passes, wrong section fails.
	cols, matched, err := e.svc.CheckMembersBatch(e.ctx, owner,
		[]core.RatingKey{ownerKey, mixedMovies, mixedShows},
		map[core.RatingKey][]core.RatingKey{
			ownerKey:    {m1, m2},
			mixedMovies: {m1},
			mixedShows:  {m1}, // wrong section: movie is not in the show section
		}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if cols[ownerKey] == nil || !matched[ownerKey] {
		t.Fatalf("owner collection: col=%v matched=%v, want visible+matched", cols[ownerKey], matched[ownerKey])
	}
	if cols[mixedMovies] == nil || !matched[mixedMovies] {
		t.Fatalf("mixed movies section: col=%v matched=%v, want visible+matched", cols[mixedMovies], matched[mixedMovies])
	}
	if cols[mixedShows] == nil || matched[mixedShows] {
		t.Fatalf("mixed shows section with movie key: col=%v matched=%v, want visible+unmatched", cols[mixedShows], matched[mixedShows])
	}

	// Collections are content: another viewer sees the Studio collection
	// too (who sees a row is the page row's audience); a missing key must
	// fail membership.
	cols2, matched2, err := e.svc.CheckMembersBatch(e.ctx, other,
		[]core.RatingKey{ownerKey, mixedKey},
		map[core.RatingKey][]core.RatingKey{
			ownerKey: {m1},
			mixedKey: {m1, missing},
		}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if cols2[ownerKey] == nil || !matched2[ownerKey] {
		t.Fatalf("another viewer lost a shared collection: col=%v matched=%v", cols2[ownerKey], matched2[ownerKey])
	}
	if cols2[mixedKey] == nil || matched2[mixedKey] {
		t.Fatalf("missing member should fail match: col=%v matched=%v", cols2[mixedKey], matched2[mixedKey])
	}

	// scanLimit=1 must reject the second member of a 2-item collection.
	_, okLimit, err := e.svc.CheckMembers(e.ctx, owner, ownerKey, []core.RatingKey{m1, m2}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if okLimit {
		t.Fatal("scanLimit=1 unexpectedly matched 2 distinct members")
	}
}

func TestCheckMembersBatchHeaderOnlySkipsEtherRowEvaluation(t *testing.T) {
	e := newEnv(t)
	owner := &core.User{ID: 1, IsOwner: true}
	calls := 0
	if err := e.svc.RegisterEtherRow(core.RowSourceInfo{Kind: "watchlist", Title: "Watchlist"}, func(_ context.Context, _ *core.User, _ core.RowSource, _ string, _ core.CollectionSpec) ([][]core.Title, error) {
		calls++
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	sp := spec("Watchlist TV", "show", []core.CollectionSource{{Kind: "ether-row:watchlist"}})
	sp.Refresh = "live"
	created, err := e.svc.CreateSpec(e.ctx, sp)
	if err != nil {
		t.Fatal(err)
	}
	key := core.SmartKey(mustInt(t, created.ID))
	cols, _, err := e.svc.CheckMembersBatch(e.ctx, owner, []core.RatingKey{key}, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if cols[key] == nil || cols[key].Type != core.TypeShow {
		t.Fatalf("expected show header for ether-row collection, got %+v", cols[key])
	}
	if calls != 0 {
		t.Fatalf("header-only CheckMembersBatch unexpectedly evaluated ether-row loader %d times", calls)
	}
}

// Most Home shelves name collections with a member limit. Proving them for a
// viewer reads their titles once, however many shelves there are.
func TestCheckMembersBatchReadsLimitedCollectionsTogether(t *testing.T) {
	e := newEnv(t)
	viewer := &core.User{ID: 2, AllowedLibraries: []core.LibraryID{core.LibraryMovies}}
	movies := []core.RatingKey{core.MovieKey(101), core.MovieKey(102), core.MovieKey(103)}
	show := core.ShowKey(501)

	measure := func(keys []core.RatingKey, want map[core.RatingKey][]core.RatingKey) (map[core.RatingKey]*core.Collection, map[core.RatingKey]bool, int64) {
		t.Helper()
		// The first proof reads the stored membership; later ones share it.
		if _, _, err := e.svc.CheckMembersBatch(e.ctx, viewer, keys, want, 100); err != nil {
			t.Fatal(err)
		}
		ctx, stats := store.WithQueryStats(e.ctx)
		cols, matched, err := e.svc.CheckMembersBatch(ctx, viewer, keys, want, 100)
		if err != nil {
			t.Fatal(err)
		}
		return cols, matched, stats.Queries()
	}
	create := func(name string, limit int, keys ...core.RatingKey) core.RatingKey {
		t.Helper()
		var titles []string
		for _, key := range keys {
			titles = append(titles, key.String())
		}
		sp := spec(name, "movie", []core.CollectionSource{{Kind: "titles", Keys: titles}})
		if keys[len(keys)-1].Kind() == core.KindShow {
			sp.MediaType = "mixed"
		}
		sp.Limit = limit
		c, err := e.svc.CreateSpec(e.ctx, sp)
		if err != nil {
			t.Fatal(err)
		}
		return core.SmartKey(mustInt(t, c.ID))
	}

	want := map[core.RatingKey][]core.RatingKey{}
	var keys []core.RatingKey
	for i := range 8 {
		key := create(fmt.Sprintf("Shelf %d", i), 2, movies...)
		keys = append(keys, key)
		want[key] = movies[:2]
	}
	_, _, one := measure(keys[:1], want)
	cols, matched, all := measure(keys, want)
	for _, key := range keys {
		if cols[key] == nil || !matched[key] {
			t.Fatalf("collection %d: header=%v matched=%v", key, cols[key], matched[key])
		}
	}
	if all > one {
		t.Fatalf("proving %d shelves ran %d statements, one shelf runs %d", len(keys), all, one)
	}

	// The shared read keeps each collection's own limit and the viewer's
	// library rule.
	beyond := create("Beyond the limit", 2, movies...)
	mixed := create("With a show", 10, movies[0], show)
	cols, matched, _ = measure([]core.RatingKey{keys[0], beyond, mixed}, map[core.RatingKey][]core.RatingKey{
		keys[0]: movies[:2], beyond: movies[2:], mixed: {show},
	})
	if !matched[keys[0]] || matched[beyond] || matched[mixed] {
		t.Fatalf("matched = %v: want only the member within the limit and the library", matched)
	}
	if cols[beyond] == nil || cols[mixed] == nil || cols[mixed].ChildCount != 1 {
		t.Fatalf("headers = %+v, %+v", cols[beyond], cols[mixed])
	}

	// Artwork comes from the section's own first members.
	sectioned := create("Movies, then a show", 10, movies[0], movies[1], movies[2], core.MovieKey(104), show)
	shows := core.SectionCollectionKey(sectioned, core.TypeShow)
	everyone := &core.User{ID: 1, IsOwner: true}
	single, _, err := e.svc.CheckMembers(e.ctx, everyone, shows, []core.RatingKey{show}, 100)
	if err != nil || single.PosterPath == "" {
		t.Fatalf("header = %+v, err = %v", single, err)
	}
	cols, _, err = e.svc.CheckMembersBatch(e.ctx, everyone, []core.RatingKey{keys[0], shows}, map[core.RatingKey][]core.RatingKey{keys[0]: movies[:1], shows: {show}}, 100)
	if err != nil {
		t.Fatal(err)
	}
	if got := cols[shows]; got == nil || got.PosterPath != single.PosterPath || got.BackdropPath != single.BackdropPath {
		t.Fatalf("section header = %+v, want the artwork of %+v", got, single)
	}
}

// A Home lays out and proves its collections several times in one read. It
// reads each member's stored facts once, and applies each viewer's own rules.
func TestCollectionReadsShareMemberTitlesWithinRequest(t *testing.T) {
	e := newEnv(t)
	adult := &core.User{ID: 2, AllowedLibraries: []core.LibraryID{core.LibraryMovies}}
	child := &core.User{ID: 3, MaxContentRating: "PG"}
	pg, restricted, other := core.MovieKey(101), core.MovieKey(102), core.MovieKey(103)
	var ids []string
	var keys []core.RatingKey
	want := map[core.RatingKey][]core.RatingKey{}
	for i, members := range [][]core.RatingKey{{pg, restricted}, {restricted, pg}, {pg, restricted, other}} {
		var titles []string
		for _, key := range members {
			titles = append(titles, key.String())
		}
		sp := spec(fmt.Sprintf("Shelf %d", i), "movie", []core.CollectionSource{{Kind: "titles", Keys: titles}})
		sp.Limit = 10
		c, err := e.svc.CreateSpec(e.ctx, sp)
		if err != nil {
			t.Fatal(err)
		}
		key := core.SmartKey(mustInt(t, c.ID))
		ids, keys = append(ids, c.ID), append(keys, key)
		want[key] = members
	}
	visit := func(ctx context.Context, user *core.User) (rows [][]core.RatingKey, matched map[core.RatingKey]bool) {
		t.Helper()
		for _, id := range ids {
			row, ok := e.svc.LayoutMaterializedRow(ctx, user, id)
			if !ok || row == nil {
				t.Fatalf("collection %s was not laid out", id)
			}
			var got []core.RatingKey
			for _, title := range row.Hub.Items {
				got = append(got, title.Key)
			}
			rows = append(rows, got)
		}
		for range 2 {
			var err error
			if _, matched, err = e.svc.CheckMembersBatch(ctx, user, keys, want, 100); err != nil {
				t.Fatal(err)
			}
		}
		return rows, matched
	}
	served := func(stats *store.QueryStats) (rows int64) {
		for _, statement := range stats.Statements() {
			if strings.Contains(statement.SQL, "catalog_keywords") && !strings.Contains(statement.SQL, "catalog_credits") {
				rows += statement.Rows
			}
		}
		return rows
	}
	visit(e.ctx, adult)

	ctx, stats := store.WithQueryStats(reqmemo.With(e.ctx))
	rows, matched := visit(ctx, adult)
	if len(rows[2]) != 3 || !matched[keys[0]] || !matched[keys[1]] || !matched[keys[2]] {
		t.Fatalf("rows = %v, matched = %v", rows, matched)
	}
	// Three members to serve, and the seven cards of the three rows.
	if got := served(stats); got > 3+7 {
		t.Fatalf("one visit read %d title rows for 3 members: %+v", got, stats.Statements())
	}

	// The shared facts do not carry one viewer's rules to the next.
	rows, matched = visit(ctx, child)
	for _, row := range rows {
		if slices.Contains(row, restricted) {
			t.Fatalf("a PG viewer was served an R title: %v", rows)
		}
	}
	if matched[keys[0]] || matched[keys[1]] || matched[keys[2]] {
		t.Fatalf("a PG viewer's rows proved an R title: %v", matched)
	}

	// The next request sees a rating that changed after this one.
	title, err := e.cat.Get(e.ctx, pg)
	if err != nil {
		t.Fatal(err)
	}
	changed := *title
	changed.ContentRating, changed.EnforcementRating = "R", "R"
	if err := e.cat.UpsertTitle(e.ctx, changed, true); err != nil {
		t.Fatal(err)
	}
	row, ok := e.svc.LayoutMaterializedRow(reqmemo.With(e.ctx), child, ids[2])
	if !ok || row == nil {
		t.Fatal("the row was not laid out after a rating change")
	}
	for _, item := range row.Hub.Items {
		if item.Key != other {
			t.Fatalf("a later request still served %d under its old rating", item.Key)
		}
	}
}
