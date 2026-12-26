package experience

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
)

// catalogueLikePolicy stands in for safety.Allowed -> catalog.VisibleForViewer:
// it judges a title with a compiled catalogue hide rule and nothing else.
type catalogueLikePolicy struct{ f *libraryfilter.Filter }

func (p catalogueLikePolicy) Allowed(_ *core.User, t *core.Title) bool {
	return !p.f.Hidden(context.Background(), t)
}

// levelFake is a three-level music library: artist (show) > album (season) >
// track (episode). It counts Browse calls and pages by index cursor.
type levelFake struct {
	fakePluginLibraries
	levels  map[string][]core.Title
	calls   int
	cursors []string
}

func (f *levelFake) levelFor(q frontend.ItemQuery) string {
	if q.Level != "" {
		return q.Level
	}
	for _, t := range q.Types {
		switch string(t) {
		case "album":
			return "album"
		case "track":
			return "track"
		}
	}
	return "artist"
}

func (f *levelFake) Browse(_ context.Context, _ core.Library, q frontend.ItemQuery, cursor string, limit int) (PluginBrowsePage, error) {
	f.calls++
	f.cursors = append(f.cursors, cursor)
	all := f.levels[f.levelFor(q)]
	start, _ := strconv.Atoi(cursor)
	end := min(start+limit, len(all))
	page := PluginBrowsePage{Items: all[start:end], Total: len(all), TotalExact: true}
	if end < len(all) {
		page.NextCursor = strconv.Itoa(end)
	}
	return page, nil
}

// BrowseMediaTypes mirrors adapters.KindCatalog.BrowseMediaTypes for this fixture.
func (f *levelFake) BrowseMediaTypes(_ context.Context, _ core.Library, q frontend.ItemQuery) ([]core.MediaType, bool) {
	switch f.levelFor(q) {
	case "artist":
		return []core.MediaType{core.TypeShow}, true
	case "album":
		return []core.MediaType{core.TypeSeason}, true
	}
	return []core.MediaType{core.TypeEpisode}, true
}

func newLevelFake() *levelFake {
	f := &levelFake{levels: map[string][]core.Title{}}
	key := core.RatingKey(1000)
	add := func(level string, typ core.MediaType, role string, n int, genre string) {
		for i := 0; i < n; i++ {
			key++
			g := "Pop"
			if i < n/10 {
				g = genre // the first tenth belong to the hidden artist
			}
			f.levels[level] = append(f.levels[level], core.Title{
				Key: key, Type: typ, KindLevel: level, MediaRole: core.MediaRole(role),
				Title: level + strconv.Itoa(i), Genres: []string{g},
			})
		}
	}
	add("artist", core.TypeShow, "artist", 20, "Horror")
	add("album", core.TypeSeason, "album", 1000, "Horror")
	add("track", core.TypeEpisode, "track", 1200, "Horror")
	return f
}

func newGateService(t *testing.T, f *levelFake) *Service {
	t.Helper()
	hide, err := libraryfilter.CompilePolicy([]core.LibraryExclusion{{
		Name: "Horror", MediaType: "mixed", Match: "all",
		Rules: []core.CollectionRule{{Field: "genre", Op: "in", Value: json.RawMessage(`["Horror"]`)}},
	}}, "show")
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{pluginCursors: newPluginCursorCache(), pluginCounts: &pluginCountCache{}}
	s.d.PluginLibraries = f
	s.d.Visibility.Policy = catalogueLikePolicy{hide}
	s.d.ViewerRules = func(*core.User) (int64, bool) { return 1, !hide.Passive() } // judged, as on the live server
	s.d.PageExclusions = func(context.Context, *core.User, core.MediaType) LibraryPageExclusions {
		return LibraryPageExclusions{}
	}
	return s
}

func gateKeysOf(items []core.Title) []core.RatingKey {
	out := make([]core.RatingKey, len(items))
	for i := range items {
		out[i] = items[i].Key
	}
	return out
}

func gateEqualKeys(a, b []core.RatingKey) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Catalogue hide rules judge only movie and show titles. Albums (season) and
// tracks (episode) of an artist the rule hides are listed anyway, and the
// walk does not consult the parent artist. This pins that, so the SQL page
// path can take over for those levels without changing what anyone sees.
func TestPluginPageGate(t *testing.T) {
	lib := core.Library{ID: 7, Source: core.LibraryPlugin}
	viewer := &core.User{ID: 5}

	type reqCase struct {
		name      string
		q         frontend.ItemQuery
		wantTotal int
		wantFirst int // index into the level's list of the first returned title
		level     string
	}
	cases := []reqCase{
		{"album page 200 at 400", frontend.ItemQuery{Level: "album", Limit: 200, Offset: 400}, 1000, 400, "album"},
		{"track page 4 at 0", frontend.ItemQuery{Level: "track", Limit: 4}, 1200, 0, "track"},
		{"typed track page, recursive", frontend.ItemQuery{Types: []core.MediaType{"track"}, Recursive: true, Limit: 4}, 1200, 0, "track"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newLevelFake()
			s := newGateService(t, f)
			page, err := s.readPluginLibraryItems(context.Background(), viewer, lib, tc.q)
			if err != nil {
				t.Fatal(err)
			}
			all := f.levels[tc.level]
			want := gateKeysOf(all[tc.wantFirst:min(tc.wantFirst+tc.q.Limit, len(all))])
			if !gateEqualKeys(gateKeysOf(page.Items), want) {
				t.Fatalf("items = %v, want %v", gateKeysOf(page.Items), want)
			}
			if page.Total != tc.wantTotal {
				t.Fatalf("total = %d, want %d", page.Total, tc.wantTotal)
			}
			t.Logf("Browse calls: %d", f.calls)
			wantCalls := (len(all) + 199) / 200 // walk to exhaustion, 200 per call
			if gateNarrowed {
				wantCalls = (tc.q.Offset+499)/500 + 1 // cold cursor: skip steps of 500, then the page
			}
			if f.calls != wantCalls {
				t.Fatalf("Browse calls = %d, want %d", f.calls, wantCalls)
			}
			if gateNarrowed && tc.q.Offset > 0 {
				// The cursor for the next page is cached: one call.
				next := tc.q
				next.Offset += tc.q.Limit
				before := f.calls
				if _, err := s.readPluginLibraryItems(context.Background(), viewer, lib, next); err != nil {
					t.Fatal(err)
				}
				if f.calls-before != 1 {
					t.Fatalf("warm Browse calls = %d, want 1", f.calls-before)
				}
			}
		})
	}

	t.Run("artist level still walks and hides the hidden artist", func(t *testing.T) {
		f := newLevelFake()
		s := newGateService(t, f)
		page, err := s.readPluginLibraryItems(context.Background(), viewer, lib, frontend.ItemQuery{Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		hidden := len(f.levels["artist"]) / 10
		if page.Total != len(f.levels["artist"])-hidden {
			t.Fatalf("total = %d, want %d", page.Total, len(f.levels["artist"])-hidden)
		}
		for _, it := range page.Items {
			if it.Genres[0] == "Horror" {
				t.Fatalf("hidden artist %q listed", it.Title)
			}
		}
		if f.calls != 1 { // 20 artists: one 200-item call reaches the end
			t.Fatalf("Browse calls = %d, want 1", f.calls)
		}
	})
}

// gateNarrowed flips the expected Browse call counts once pluginBrowseQuery
// stops giving up for levels catalogue rules cannot judge.
const gateNarrowed = true

// walkOnlyFake has no BrowseMediaTypes, like an adapter that cannot say which
// types a query reads.
type walkOnlyFake struct {
	fakePluginLibraries
	inner *levelFake
}

func (w *walkOnlyFake) Browse(ctx context.Context, lib core.Library, q frontend.ItemQuery, cursor string, limit int) (PluginBrowsePage, error) {
	return w.inner.Browse(ctx, lib, q, cursor, limit)
}

// An adapter that cannot name the query's types keeps the walk, whatever the level.
func TestPluginPageGateWithoutTypeCapability(t *testing.T) {
	lib := core.Library{ID: 7, Source: core.LibraryPlugin}
	f := newLevelFake()
	s := newGateService(t, f)
	s.d.PluginLibraries = &walkOnlyFake{inner: f}
	if _, ok := s.pluginBrowseQuery(context.Background(), &core.User{ID: 5}, lib, frontend.ItemQuery{Level: "album", Limit: 200}); ok {
		t.Fatal("album query without type capability must keep the walk")
	}
	page, err := s.readPluginLibraryItems(context.Background(), &core.User{ID: 5}, lib, frontend.ItemQuery{Level: "album", Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	if want := (len(f.levels["album"]) + 199) / 200; f.calls != want || page.Total != len(f.levels["album"]) {
		t.Fatalf("calls = %d (want %d), total = %d", f.calls, want, page.Total)
	}
}

// With no ViewerRules source, a restricted viewer is judged by the catalogue
// the same way: the walk for levels the rules can judge, SQL for the rest.
func TestPluginPageGateRestrictedViewerWithoutViewerRules(t *testing.T) {
	lib := core.Library{ID: 7, Source: core.LibraryPlugin}
	f := newLevelFake()
	s := newGateService(t, f)
	s.d.ViewerRules = nil
	v := &core.User{ID: 6, MaxContentRating: "PG"}
	if !ViewerRestricted(s.d.Visibility.Policy, v) {
		t.Fatal("fixture viewer must be restricted")
	}
	if _, ok := s.pluginBrowseQuery(context.Background(), v, lib, frontend.ItemQuery{Level: "album", Limit: 50}); !ok {
		t.Fatal("album query for a restricted viewer should be SQL-ready")
	}
	if _, ok := s.pluginBrowseQuery(context.Background(), v, lib, frontend.ItemQuery{Limit: 50}); ok {
		t.Fatal("artist query for a restricted viewer must keep the walk")
	}
}

type revisionWalkFake struct {
	walkOnlyFake
	revision uint64
}

func (f *revisionWalkFake) CatalogRevision(context.Context) (uint64, bool) {
	return f.revision, true
}

func TestMediaBrowserPluginPageKeepsExactProjectedCount(t *testing.T) {
	lib := core.Library{ID: 7, Source: core.LibraryPlugin}
	viewer := &core.User{ID: 5}
	for _, sort := range []core.SortOrder{core.SortAdded, core.SortReleased, core.SortTitle, ""} {
		f := newLevelFake()
		s := newGateService(t, f)
		libraries := &revisionWalkFake{walkOnlyFake: walkOnlyFake{inner: f}, revision: 1}
		s.d.PluginLibraries = libraries
		s.d.PluginBrowsePolicyEpoch = func(context.Context, *core.User, core.LibraryID) (string, error) { return "policy", nil }
		q := frontend.ItemQuery{MediaBrowserTypes: true, Level: "album", Sort: sort, Offset: 10, Limit: 25}
		page, err := s.readPluginLibraryItems(context.Background(), viewer, lib, q)
		if err != nil {
			t.Fatal(err)
		}
		if page.Total != len(f.levels["album"]) || !page.TotalExact {
			t.Fatalf("sort %q: count=%d exact=%v calls=%d", sort, page.Total, page.TotalExact, f.calls)
		}
		want := f.levels["album"][q.Offset : q.Offset+q.Limit]
		if !gateEqualKeys(gateKeysOf(page.Items), gateKeysOf(want)) {
			t.Fatalf("sort %q: page differs from the ordered source", sort)
		}
		calls := f.calls
		q.Offset += q.Limit
		next, err := s.readPluginLibraryItems(context.Background(), viewer, lib, q)
		if err != nil || next.Total != page.Total || !next.TotalExact || f.calls != calls+1 {
			t.Fatalf("sort %q: cached total=%d exact=%v calls=%d error=%v", sort, next.Total, next.TotalExact, f.calls-calls, err)
		}
		libraries.revision++
		f.levels["album"] = f.levels["album"][:900]
		updated, err := s.readPluginLibraryItems(context.Background(), viewer, lib, q)
		if err != nil || updated.Total != 900 || !updated.TotalExact {
			t.Fatalf("sort %q: refreshed total=%d exact=%v error=%v", sort, updated.Total, updated.TotalExact, err)
		}
	}
}
