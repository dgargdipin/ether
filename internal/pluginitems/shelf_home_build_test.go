package pluginitems

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestHomeShelfDefersExactWalkDuringVisibilityUpgrade(t *testing.T) {
	g := newShelfGuard(t)
	g.add(80)
	viewer := g.viewer()
	policy := libraryfilter.PluginTitlePolicy{RatingCap: "PG-13"}
	q := g.query(viewer, policy, "released:desc")
	q.Limit = 8
	g.publish(viewer, policy)
	g.drain()

	read := func(ctx context.Context, scope string, publish, retainedOnly bool) (BrowsePage, *store.QueryStats) {
		t.Helper()
		ctx, stats := store.WithQueryStats(ctx)
		stats.TrackAllStatements()
		pages, err := g.s.BrowseShelfPages(ctx, scope, publish, retainedOnly, []BrowseQuery{q})
		if err != nil || len(pages) != 1 {
			t.Fatalf("shelf %q: %v, error %v", scope, pages, err)
		}
		return pages[0], stats
	}
	before, _ := read(g.ctx, "saved", true, false)
	if len(before.Items) != q.Limit || before.Retained {
		t.Fatalf("expected a complete published shelf, got %+v", before)
	}
	g.drain()

	g.exec(`DROP INDEX plugin_items_hidden_library`)
	g.exec(`DELETE FROM schema_migrations WHERE component='pluginitems' AND version=92`)
	// A policy that was published under a different identity is neither
	// ready nor building for this request. Leave the saved refs intact.
	g.exec(`UPDATE plugin_shelf_policy SET program_hash='other-policy' WHERE library_id=?`, shelfGuardLibrary)
	g.exec(`UPDATE plugin_items SET item_flags=item_flags | ? WHERE item_ref=?`, itemFlagHidden, before.Items[0].Ref)
	var err error
	q.Policy, err = g.s.ApplyDiscoveryScope(g.ctx, q.LibraryID, q.Policy)
	if err != nil || !q.Policy.HasPluginDiscoveryScope() {
		t.Fatalf("visibility policy during upgrade: %v", err)
	}

	pending := false
	home := core.WithHomePageWorkPending(g.ctx, func() { pending = true })
	missing, stats := read(home, "never-saved", false, false)
	if !pending || !missing.admissionPending || len(missing.Items) != 0 || missing.TotalExact || missing.NextCursor != "" {
		t.Fatalf("unindexed Home had no saved candidates but returned %+v, pending=%t", missing, pending)
	}
	if slices.ContainsFunc(stats.Statements(), func(s store.StatementStat) bool {
		return strings.Contains(s.SQL, " AS shelf_idx")
	}) {
		t.Fatal("Home ran a catalogue candidate query with no index or saved candidates")
	}

	want := shelfGuardIDs(before.Items[1:])
	for _, retainedOnly := range []bool{false, true} {
		retained, _ := read(home, "saved", false, retainedOnly)
		if !retained.Retained || !slices.Equal(shelfGuardIDs(retained.Items), want) || retained.TotalExact || retained.NextCursor != "" {
			t.Fatalf("retained-only=%t: saved candidates were not bounded and rechecked: %+v", retainedOnly, retained)
		}
	}

	ordinary, _ := read(core.WithHomeWorkPending(g.ctx, func() {}), "never-saved", false, false)
	if ordinary.admissionPending || len(ordinary.Items) != q.Limit || ordinary.NextCursor == "" {
		t.Fatalf("ordinary shelf browse changed during upgrade: %+v", ordinary)
	}
	if err := store.Migrate(g.ctx, g.db); err != nil {
		t.Fatal(err)
	}
	pending = false
	settled, _ := read(home, "never-saved", false, false)
	if pending || settled.admissionPending || !slices.Equal(shelfGuardIDs(settled.Items), shelfGuardIDs(ordinary.Items)) {
		t.Fatalf("Home did not recover the full shelf after index completion: %+v, pending=%t", settled, pending)
	}
}

// A home page never reads a shelf by the exact predicate while the shelf
// index can be built instead: that read visits every item that passes the
// shelf's filter, so its cost follows the library. The page leaves the shelf
// out, reports it pending, and shows it once the index is built. A library
// page reads the exact predicate meanwhile. A library nothing has published
// yet, as after an upgrade, is published by its first read.
func TestHomeShelfWaitsForTheIndexNotTheExactPredicate(t *testing.T) {
	g := newShelfGuard(t)
	g.add(300)
	viewer := g.viewer()
	var policy libraryfilter.PluginTitlePolicy
	q := g.query(viewer, policy, "released:desc")
	q.Facets = map[string][]string{"genre": {"Drama"}}

	var published []func()
	g.s.shelfPublish = func(library core.LibraryID, done func()) bool {
		if library != shelfGuardLibrary {
			t.Errorf("published library %d", library)
		}
		published = append(published, done)
		return true
	}
	home := func(stage string) (ids []string, pending, indexed bool) {
		t.Helper()
		ctx, stats := store.WithQueryStats(core.WithHomeWorkPending(g.ctx, func() { pending = true }))
		page, err := g.s.Browse(ctx, q)
		if err != nil {
			t.Fatalf("%s: %v", stage, err)
		}
		if stats.Writes() != 0 {
			t.Fatalf("%s: a home read wrote %d statements", stage, stats.Writes())
		}
		matches := slices.ContainsFunc(stats.Statements(), func(s store.StatementStat) bool {
			return strings.Contains(s.SQL, "plugin_item_fields")
		})
		if pending && (len(page.Items) != 0 || matches) {
			t.Fatalf("%s: a pending shelf showed %d items, read its matches=%t", stage, len(page.Items), matches)
		}
		return shelfGuardIDs(page.Items), pending, shelfGuardIndexed(stats)
	}
	library := func(stage string) []string {
		t.Helper()
		page, err := g.s.Browse(g.ctx, q)
		if err != nil {
			t.Fatalf("%s: %v", stage, err)
		}
		if len(page.Items) == 0 {
			t.Fatalf("%s: a library page showed nothing", stage)
		}
		return shelfGuardIDs(page.Items)
	}

	// Nothing is published: the first read publishes, once.
	if _, pending, _ := home("unpublished"); !pending {
		t.Fatal("a home page read an unpublished library by the exact predicate")
	}
	exact := library("unpublished")
	if _, pending, _ := home("publishing"); !pending || len(published) != 1 {
		t.Fatalf("pending=%t after %d publications, want one publication still pending", pending, len(published))
	}

	// Published: the index is built by online work, and home work settles
	// when the publication ends.
	g.publish(viewer, policy)
	epoch := core.HomeWorkEpoch()
	published[0]()
	if core.HomeWorkEpoch() == epoch {
		t.Fatal("the end of a publication did not settle home work")
	}
	if _, pending, _ := home("building"); !pending {
		t.Fatal("a home page read a library whose index is being built by the exact predicate")
	}
	if got := library("building"); !slices.Equal(got, exact) {
		t.Fatalf("a library page changed while the index was built\nbefore: %v\nnow:    %v", exact, got)
	}

	epoch = core.HomeWorkEpoch()
	g.drain()
	if core.HomeWorkEpoch() == epoch {
		t.Fatal("the end of the index build did not settle home work")
	}
	ids, pending, indexed := home("built")
	if pending || !indexed || !slices.Equal(ids, exact) {
		t.Fatalf("built: pending=%t indexed=%t\nhome:  %v\nexact: %v", pending, indexed, ids, exact)
	}
	if len(published) != 1 {
		t.Fatalf("%d publications, want one", len(published))
	}

	// A pass that keeps failing is no index being built: home reads the
	// exact predicate rather than waiting for it.
	if g.d == store.Postgres {
		return
	}
	g.exec("UPDATE plugin_shelf_library SET epoch=epoch+1 WHERE library_id=?", shelfGuardLibrary)
	g.exec("UPDATE plugin_shelf_policy SET since=(SELECT epoch FROM plugin_shelf_library WHERE library_id=?) WHERE library_id=?", shelfGuardLibrary, shelfGuardLibrary)
	g.exec("CREATE TEMP TRIGGER shelf_pass_fails BEFORE UPDATE ON plugin_shelf_library BEGIN SELECT RAISE(ABORT,'pass fails'); END")
	g.s.submitShelfWork(shelfGuardLibrary)
	epoch = core.HomeWorkEpoch()
	if err := store.DrainOnlineWork(context.WithoutCancel(g.ctx), g.db); err == nil {
		t.Fatal("the pass did not fail")
	}
	if core.HomeWorkEpoch() == epoch {
		t.Fatal("a failed pass did not settle home work")
	}
	if ids, pending, _ := home("failing"); pending || !slices.Equal(ids, exact) {
		t.Fatalf("failing pass: pending=%t\nhome:  %v\nexact: %v", pending, ids, exact)
	}
}
