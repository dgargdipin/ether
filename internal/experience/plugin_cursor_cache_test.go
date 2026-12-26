package experience

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// floor returns the largest cached offset at or below the request.
func TestPluginCursorCacheFloor(t *testing.T) {
	c := newPluginCursorCache()
	for _, off := range []int{5000, 500, 2500} { // out of order on purpose
		c.put("a|", off, fmt.Sprintf("cur-%d", off))
	}
	c.put("b|", 100, "other")
	cases := []struct {
		prefix string
		offset int
		want   int // 0 means no checkpoint
	}{
		{"a|", 499, 0},
		{"a|", 500, 500},
		{"a|", 501, 500},
		{"a|", 2499, 500},
		{"a|", 2500, 2500},
		{"a|", 4999, 2500},
		{"a|", 5000, 5000},
		{"a|", 21600, 5000},
		{"b|", 99, 0},
		{"b|", 20000, 100},
		{"missing|", 20000, 0},
	}
	for _, tc := range cases {
		cur, at, ok := c.floor(tc.prefix, tc.offset)
		if tc.want == 0 {
			if ok {
				t.Fatalf("floor(%s, %d) = %q at %d, want none", tc.prefix, tc.offset, cur, at)
			}
			continue
		}
		if !ok || at != tc.want || (tc.prefix == "a|" && cur != fmt.Sprintf("cur-%d", tc.want)) {
			t.Fatalf("floor(%s, %d) = %q at %d ok=%v, want offset %d", tc.prefix, tc.offset, cur, at, ok, tc.want)
		}
	}
	var nilCache *pluginCursorCache
	if _, _, ok := nilCache.floor("a|", 1); ok {
		t.Fatal("nil cache returned a checkpoint")
	}
	nilCache.put("a|", 1, "x") // must not panic
}

// An overwrite keeps one entry; eviction drops the oldest checkpoint from the
// index too, and a prefix with nothing left disappears from it.
func TestPluginCursorCacheEvictionKeepsIndexConsistent(t *testing.T) {
	c := newPluginCursorCache()
	c.put("a|", 10, "one")
	c.put("a|", 10, "two")
	if cur, at, ok := c.floor("a|", 10); !ok || at != 10 || cur != "two" || len(c.order) != 1 {
		t.Fatalf("overwrite = %q at %d ok=%v, order %d", cur, at, ok, len(c.order))
	}
	// Fill past the bound with many prefixes (each a retired catalogue
	// revision) plus one long-lived prefix.
	for i := 0; i < 3*maxPluginCursorEntries; i++ {
		c.put(fmt.Sprintf("rev%d|", i/4), i%4*500, "c")
		c.put("live|", i*10, "l")
	}
	check := func() {
		t.Helper()
		if len(c.items) > maxPluginCursorEntries || len(c.order) != len(c.items) {
			t.Fatalf("items %d, order %d, bound %d", len(c.items), len(c.order), maxPluginCursorEntries)
		}
		indexed := 0
		for prefix, offs := range c.offsets {
			if len(offs) == 0 || !slices.IsSorted(offs) {
				t.Fatalf("prefix %q has index %v", prefix, offs)
			}
			for _, off := range offs {
				if _, ok := c.items[pluginCursorKey{prefix, off}]; !ok {
					t.Fatalf("index lists %q@%d, which is not cached", prefix, off)
				}
			}
			indexed += len(offs)
		}
		if indexed != len(c.items) {
			t.Fatalf("index holds %d offsets, cache holds %d entries", indexed, len(c.items))
		}
		for _, k := range c.order {
			if _, ok := c.items[k]; !ok {
				t.Fatalf("order lists %v, which is not cached", k)
			}
		}
	}
	check()
	if _, _, ok := c.floor("a|", 1000); ok {
		t.Fatal("the evicted oldest checkpoint is still found")
	}
	if _, at, ok := c.floor("live|", 1<<30); !ok || at < 3*maxPluginCursorEntries*10-maxPluginCursorEntries*10 {
		t.Fatalf("live prefix floor = %d ok=%v", at, ok)
	}
}

// revSkipper adds a catalogue revision to the skipping fake.
type revSkipper struct {
	skipper
	rev *uint64
}

func (r revSkipper) CatalogRevision(context.Context) (uint64, bool) { return *r.rev, true }

// A cached cursor is used only while the catalogue revision is unchanged, and
// a request deeper than a checkpoint walks only the difference.
func TestDeepPageCursorKeyedByCatalogRevision(t *testing.T) {
	lib := core.Library{ID: 7, Source: core.LibraryPlugin}
	viewer := &core.User{ID: 5}
	f := newSkipFake()
	s := newSkipService(t, f, true)
	rev := uint64(1)
	s.d.PluginLibraries = revSkipper{skipper{f}, &rev}
	ctx := context.Background()
	read := func(offset int) {
		t.Helper()
		q := frontend.ItemQuery{Level: "album", Limit: 20, Offset: offset}
		if _, err := s.readPluginLibraryItems(ctx, viewer, lib, q); err != nil {
			t.Fatal(err)
		}
	}
	read(600)
	skipped := f.skippedRows
	read(620) // the page after the first: its cursor was cached
	if f.skippedRows != skipped {
		t.Fatalf("warm page skipped %d rows, want 0", f.skippedRows-skipped)
	}
	read(700) // nearest checkpoint is 640 (after the page at 620): walk 60, not 700
	if got := f.skippedRows - skipped; got != 60 {
		t.Fatalf("page at 700 skipped %d rows from the nearest checkpoint, want 60", got)
	}
	skipped = f.skippedRows
	rev = 2 // the catalogue changed
	read(720)
	if got := f.skippedRows - skipped; got != 720 {
		t.Fatalf("page after a revision change skipped %d rows, want 720 (cold)", got)
	}
}

func TestDeepPageDoesNotCacheCursorAcrossCatalogueWrite(t *testing.T) {
	v := &virtualLibrary{size: 1_000, rev: 1}
	s := newVirtualService(t, v)
	v.onBrowse = func() error {
		// SkipBrowse obtained the old checkpoint. A write commits while
		// the page is being read, before it can publish another checkpoint.
		v.rev++
		v.onBrowse = nil
		return nil
	}
	if _, err := readDeepPage(s, 600); err != nil {
		t.Fatal(err)
	}
	q := frontend.ItemQuery{Level: "album", Limit: 20, Offset: 600}
	if _, at, ok := s.pluginCursors.floor(pluginCursorPrefix("lib:7:u:5:rev:1", q), 620); ok && at == 620 {
		t.Fatal("cached a page cursor under a revision that ended during its read")
	}
	if _, at, ok := s.pluginCursors.floor(pluginCursorPrefix("lib:7:u:5:rev:2", q), 620); !ok || at != 620 {
		t.Fatal("the requested page was not rebuilt under the new committed revision")
	}
}

type pluginCollectionCursorFixture struct {
	fakePluginLibraries
	revision string
}

func (f *pluginCollectionCursorFixture) CollectionBrowseRevision(context.Context, core.Library) (string, error) {
	return f.revision, nil
}

func TestPluginCollectionRebuildInvalidatesOffsetCheckpoint(t *testing.T) {
	f := &pluginCollectionCursorFixture{revision: "before"}
	s := &Service{d: ServiceDeps{PluginLibraries: f}, pluginCursors: newPluginCursorCache()}
	lib := core.Library{ID: 8, Source: core.LibraryCollection, CollectionID: 23}
	q := frontend.ItemQuery{Limit: 1}
	_, err := s.readCommittedPluginPage(t.Context(), "collection", &lib, q, func(_ string, checkpoint func(int, string)) (core.Page, error) {
		checkpoint(15, "old cursor")
		return core.Page{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	f.revision = "after"
	_, err = s.readCommittedPluginPage(t.Context(), "collection", &lib, q, func(prefix string, _ func(int, string)) (core.Page, error) {
		if cursor, _, ok := s.pluginCursors.floor(prefix, 15); ok {
			t.Fatalf("used stale checkpoint %q", cursor)
		}
		return core.Page{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestDeepPageReturnsPageWithoutErrorUnderSustainedCatalogueWrites(t *testing.T) {
	v := &virtualLibrary{size: 1_000, rev: 1}
	s := newVirtualService(t, v)
	v.onBrowse = func() error {
		// Simulate a continuous background catalogue sync advancing the revision
		// on every read so no retry observes an unchanged revision.
		v.rev++
		return nil
	}
	page, err := readDeepPage(s, 600)
	if err != nil {
		t.Fatalf("paging under sustained catalogue writes failed: %v", err)
	}
	if len(page.Items) != 20 {
		t.Fatalf("page items = %d, want 20", len(page.Items))
	}
	q := frontend.ItemQuery{Level: "album", Limit: 20, Offset: 600}
	for rev := uint64(1); rev <= v.rev; rev++ {
		prefix := pluginCursorPrefix(fmt.Sprintf("lib:7:u:5:rev:%d", rev), q)
		if _, at, ok := s.pluginCursors.floor(prefix, 620); ok && at == 620 {
			t.Fatalf("cached unstable cursor under rev %d during sustained writes", rev)
		}
	}
}
