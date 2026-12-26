package pluginitems

import (
	"database/sql/driver"
	"path/filepath"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestSQLiteShelfBatchStopsAtFilledReleaseRange(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "shelf.db")
	db, err := store.OpenPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	g := openShelfGuard(t, db, shelfGuardDecl())
	var films []core.KindItem
	for i, released := range []int64{shelfGuardStart, shelfGuardStart, shelfGuardStart - shelfGuardDay, -shelfGuardDay, 0, 0} {
		film := shelfGuardFilmOf(i)
		film.released = released
		films = append(films, g.item(i, film))
	}
	g.upsert(films)
	viewer := g.viewer()
	policy := libraryfilter.PluginTitlePolicy{}
	g.publish(viewer, policy)
	g.pass()
	g.drain()
	g.requireBuilt()
	short := g.query(viewer, policy, "released:desc")
	short.Limit = 2
	long := short
	long.Limit = 5
	pages, err := g.s.BrowseBatch(ctx, []BrowseQuery{short, long})
	if err != nil {
		t.Fatal(err)
	}
	for i, q := range []BrowseQuery{short, long} {
		want := []string{shelfGuardID(0), shelfGuardID(1), shelfGuardID(2), shelfGuardID(3), shelfGuardID(4)}[:q.Limit]
		if got := shelfGuardIDs(pages[i].Items); !slices.Equal(got, want) {
			t.Fatalf("limit %d: got %v, want %v", q.Limit, got, want)
		}
		single, err := g.s.Browse(ctx, q)
		if err != nil || pages[i].NextCursor == "" || pages[i].NextCursor != single.NextCursor {
			t.Fatalf("limit %d: batch cursor %q, single cursor %q, error %v", q.Limit, pages[i].NextCursor, single.NextCursor, err)
		}
	}

	reader, err := store.OpenSQLitePlanReader(path, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	steps := func(q BrowseQuery) int64 {
		t.Helper()
		plan, _ := g.statements(q)
		if !plan.shelfAdmission.served {
			t.Fatal("expected an indexed shelf walk")
		}
		// Rows in later ranges would have to pass the same residual
		// item checks if the batch walked them.
		plan.baseWhere += " AND i.title <> 'Skipped'"
		query, args := sqliteBrowseBatchSQL([]browseBatchEntry{
			{plan: plan, col: "released", desc: true, limit: q.Limit},
		}, []int{0})
		for i, arg := range args {
			value, err := driver.DefaultParameterConverter.ConvertValue(arg)
			if err != nil {
				t.Fatal(err)
			}
			args[i] = value
		}
		n, err := store.SQLiteStatementSteps(ctx, reader, query, args)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	secondRange := short
	secondRange.Limit = 3 // Three positive dates and one negative date fill the page and its lookahead.
	before := steps(short)
	beforeSecondRange := steps(secondRange)
	for start := 100; start < 400; start += 100 {
		var older []core.KindItem
		for i := start; i < start+100; i++ {
			film := shelfGuardFilmOf(i)
			film.released = -int64(i%2) * shelfGuardDay
			item := g.item(i, film)
			item.Title = "Skipped"
			older = append(older, item)
		}
		g.upsert(older)
	}
	g.drain()
	g.requireBuilt()
	if after := steps(short); after > before+32 {
		t.Fatalf("adding 300 rejected rows to unused release ranges grew the batch from %d to %d VM steps", before, after)
	}
	if after := steps(secondRange); after > beforeSecondRange+32 {
		t.Fatalf("adding 300 rejected rows after the second range filled the batch grew it from %d to %d VM steps", beforeSecondRange, after)
	}
}

func TestShelfItemCountsReadOnlyRequestedKindsDuringBackfill(t *testing.T) {
	decl := shelfGuardDecl()
	decl.Levels = append(decl.Levels, plugins.KindLevel{Key: "list", Label: "List", Container: true, Members: true})
	g := openShelfGuard(t, nil, decl)
	g.add(2)
	g.upsert([]core.KindItem{{ID: "list", Title: "List", Level: "list", Members: []string{shelfGuardID(0), "missing"}}})
	list := core.NewItemRef(shelfGuardPlugin, shelfGuardKind, "list")
	film := shelfGuardRef(0)
	if _, err := g.s.SaveParts(g.ctx, film, []core.KindItemPart{{Name: "One"}, {Name: "Two"}}, "resolve"); err != nil {
		t.Fatal(err)
	}

	check := func(ready bool) {
		t.Helper()
		ctx, done, err := g.s.beginCatalogueRead(g.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer done()
		if got, err := g.s.shelfProjectionReady(ctx, 2); err != nil || got != ready {
			t.Fatalf("projection ready = %t, want %t, error %v", got, ready, err)
		}
		members, parts, err := g.s.ShelfItemCounts(ctx, []core.ItemRef{list, list}, []core.ItemRef{film, film, shelfGuardRef(1)})
		if err != nil || len(members) != 1 || members[list] != 1 || parts[film] != 2 || parts[shelfGuardRef(1)] != 0 {
			t.Fatalf("ready %t: members %v, parts %v, error %v", ready, members, parts, err)
		}
		members, parts, err = g.s.ShelfItemCounts(ctx, nil, []core.ItemRef{list, film})
		if err != nil || len(members) != 0 || parts[film] != 2 || parts[list] != 0 {
			t.Fatalf("ready %t, parts only: members %v, parts %v, error %v", ready, members, parts, err)
		}
	}
	check(true)
	g.exec("DELETE FROM schema_migrations WHERE component=? AND version=2", shelfProjectionBackfill)
	g.exec("UPDATE plugin_shelf_item_count SET total=42 WHERE item_ref IN (?,?)", list, film)
	check(false)
}
