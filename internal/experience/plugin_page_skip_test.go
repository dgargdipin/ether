package experience

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// skipFake is a levelFake that applies the viewer predicates the SQL page
// path folds into the query (excluded keys, excluded genres, content-rating
// cap) in both Browse and SkipBrowse, and counts what each one reads.
type skipFake struct {
	*levelFake
	loaded      int // rows returned in full by Browse
	skippedRows int // rows passed by SkipBrowse
	skipCalls   int
}

func skipRank(r string) int {
	switch r {
	case "G":
		return 1
	case "PG":
		return 2
	case "PG-13":
		return 3
	case "R":
		return 4
	}
	return 5
}

// visible returns the level's titles the query's viewer predicates keep.
func (f *skipFake) visible(q frontend.ItemQuery) []core.Title {
	var out []core.Title
	for _, t := range f.levels[f.levelFor(q)] {
		if slices.Contains(q.Filter.ExcludeKeys, t.Key) {
			continue
		}
		if len(t.Genres) > 0 && slices.Contains(q.Filter.ExcludeGenres, t.Genres[0]) {
			continue
		}
		if c := q.Filter.MaxContentRating; c != "" && skipRank(t.ContentRating) > skipRank(c) {
			continue
		}
		out = append(out, t)
	}
	return out
}

func (f *skipFake) Browse(_ context.Context, _ core.Library, q frontend.ItemQuery, cursor string, limit int) (PluginBrowsePage, error) {
	f.calls++
	f.cursors = append(f.cursors, cursor)
	all := f.visible(q)
	start, _ := strconv.Atoi(cursor)
	end := min(start+limit, len(all))
	page := PluginBrowsePage{Items: all[start:end], Total: len(all), TotalExact: true}
	f.loaded += len(page.Items)
	if end < len(all) {
		page.NextCursor = strconv.Itoa(end)
	}
	return page, nil
}

// skipper is the capability wrapper, so the same fake can be used with and
// without PluginBrowseSkipper.
type skipper struct{ *skipFake }

func (k skipper) SkipBrowse(_ context.Context, _ core.Library, q frontend.ItemQuery, cursor string, n int) (string, int, bool, error) {
	k.skipCalls++
	all := k.visible(q)
	start, _ := strconv.Atoi(cursor)
	end := min(start+n, len(all))
	k.skippedRows += end - start
	if end >= len(all) {
		return "", end - start, true, nil
	}
	return strconv.Itoa(end), end - start, true, nil
}

func newSkipService(t *testing.T, f *skipFake, withSkip bool) *Service {
	t.Helper()
	s := newGateService(t, f.levelFor0())
	if withSkip {
		s.d.PluginLibraries = skipper{f}
	} else {
		s.d.PluginLibraries = f
	}
	return s
}

func (f *skipFake) levelFor0() *levelFake { return f.levelFake }

func newSkipFake() *skipFake {
	f := &skipFake{levelFake: newLevelFake()}
	for i := range f.levels["album"] {
		if i%4 == 0 {
			f.levels["album"][i].ContentRating = "R"
		} else {
			f.levels["album"][i].ContentRating = "PG"
		}
		if i%7 == 0 {
			f.levels["album"][i].Genres = []string{"Noise"}
		}
	}
	return f
}

// A deep page whose cursor is not cached must not load the skipped rows.
func TestDeepPageSkipDoesNotLoadSkippedRows(t *testing.T) {
	lib := core.Library{ID: 7, Source: core.LibraryPlugin}
	viewer := &core.User{ID: 5}
	f := newSkipFake()
	s := newSkipService(t, f, true)
	q := frontend.ItemQuery{Level: "album", Limit: 20, Offset: 600}
	page, err := s.readPluginLibraryItems(context.Background(), viewer, lib, q, nil)
	if err != nil {
		t.Fatal(err)
	}
	all := f.levels["album"]
	if !gateEqualKeys(gateKeysOf(page.Items), gateKeysOf(all[600:620])) {
		t.Fatalf("items = %v, want %v", gateKeysOf(page.Items), gateKeysOf(all[600:620]))
	}
	if page.Total != len(all) {
		t.Fatalf("total = %d, want %d", page.Total, len(all))
	}
	t.Logf("full rows loaded by Browse: %d, rows skipped by key: %d", f.loaded, f.skippedRows)
	if f.loaded > 20 {
		t.Fatalf("Browse loaded %d rows, want <= 20 (the page only)", f.loaded)
	}
	// The next page reuses the cursor cached after the page.
	loaded := f.loaded
	q.Offset = 620
	if _, err := s.readPluginLibraryItems(context.Background(), viewer, lib, q, nil); err != nil {
		t.Fatal(err)
	}
	if f.loaded-loaded > 20 {
		t.Fatalf("warm page loaded %d rows, want <= 20", f.loaded-loaded)
	}
}

// An adapter without the capability pages with Browse as before.
func TestDeepPageSkipFallsBackWithoutCapability(t *testing.T) {
	lib := core.Library{ID: 7, Source: core.LibraryPlugin}
	f := newSkipFake()
	s := newSkipService(t, f, false)
	page, err := s.readPluginLibraryItems(context.Background(), &core.User{ID: 5}, lib,
		frontend.ItemQuery{Level: "album", Limit: 20, Offset: 600}, nil)
	if err != nil {
		t.Fatal(err)
	}
	all := f.levels["album"]
	if !gateEqualKeys(gateKeysOf(page.Items), gateKeysOf(all[600:620])) {
		t.Fatalf("items = %v", gateKeysOf(page.Items))
	}
	if f.loaded != 620 {
		t.Fatalf("loaded = %d, want 620 (skip steps plus the page)", f.loaded)
	}
}

// A capability that declines (ok=false) leaves the page to Browse.
type declineSkipper struct{ *skipFake }

func (d declineSkipper) SkipBrowse(context.Context, core.Library, frontend.ItemQuery, string, int) (string, int, bool, error) {
	return "", 0, false, nil
}

func TestDeepPageSkipDeclinedFallsBack(t *testing.T) {
	lib := core.Library{ID: 7, Source: core.LibraryPlugin}
	f := newSkipFake()
	s := newSkipService(t, f, false)
	s.d.PluginLibraries = declineSkipper{f}
	page, err := s.readPluginLibraryItems(context.Background(), &core.User{ID: 5}, lib,
		frontend.ItemQuery{Level: "album", Limit: 20, Offset: 600}, nil)
	if err != nil {
		t.Fatal(err)
	}
	all := f.levels["album"]
	if !gateEqualKeys(gateKeysOf(page.Items), gateKeysOf(all[600:620])) || f.loaded != 620 {
		t.Fatalf("items = %v loaded = %d", gateKeysOf(page.Items), f.loaded)
	}
}

// A failed boundary query must not turn into a full-row walk.
type failSkipper struct{ *skipFake }

func (d failSkipper) SkipBrowse(context.Context, core.Library, frontend.ItemQuery, string, int) (string, int, bool, error) {
	return "", 0, false, errors.New("skip failed")
}

func TestDeepPageSkipErrorDoesNotWalkFullRows(t *testing.T) {
	lib := core.Library{ID: 7, Source: core.LibraryPlugin}
	f := newSkipFake()
	s := newSkipService(t, f, false)
	s.d.PluginLibraries = failSkipper{f}
	_, err := s.readPluginLibraryItems(context.Background(), &core.User{ID: 5}, lib,
		frontend.ItemQuery{Level: "album", Limit: 20, Offset: 600}, nil)
	if err == nil || err.Error() != "skip failed" || f.loaded != 0 {
		t.Fatalf("skip error = %v, loaded %d full rows", err, f.loaded)
	}
}

// A restricted viewer gets the same items and total whether the skip is by
// key or by Browse, cold or warm, and never sees a hidden title.
func TestDeepPageSkipRestrictedViewerSameItems(t *testing.T) {
	lib := core.Library{ID: 7, Source: core.LibraryPlugin}
	viewer := &core.User{ID: 6, MaxContentRating: "PG"}
	q := frontend.ItemQuery{Level: "album", Limit: 20, Offset: 300}

	setup := func(withSkip bool) (*Service, *skipFake) {
		f := newSkipFake()
		s := newSkipService(t, f, withSkip)
		hiddenKeys := []core.RatingKey{f.levels["album"][1].Key, f.levels["album"][2].Key, f.levels["album"][301].Key}
		s.d.PageExclusions = func(context.Context, *core.User, core.MediaType) LibraryPageExclusions {
			return LibraryPageExclusions{ExcludeGenres: []string{"Horror"}, Keys: hiddenKeys}
		}
		return s, f
	}
	read := func(s *Service) core.Page {
		t.Helper()
		page, err := s.readPluginLibraryItems(context.Background(), viewer, lib, q, nil)
		if err != nil {
			t.Fatal(err)
		}
		return page
	}

	sOld, fOld := setup(false)
	old := read(sOld)
	sNew, fNew := setup(true)
	cold := read(sNew)
	warm := read(sNew)

	if len(old.Items) != 20 {
		t.Fatalf("old page has %d items, want 20", len(old.Items))
	}
	for name, got := range map[string]core.Page{"cold": cold, "warm": warm} {
		if !gateEqualKeys(gateKeysOf(got.Items), gateKeysOf(old.Items)) || got.Total != old.Total {
			t.Fatalf("%s: items %v total %d, want items %v total %d", name,
				gateKeysOf(got.Items), got.Total, gateKeysOf(old.Items), old.Total)
		}
	}
	hidden := map[core.RatingKey]bool{fNew.levels["album"][1].Key: true, fNew.levels["album"][2].Key: true, fNew.levels["album"][301].Key: true}
	for _, it := range cold.Items {
		if hidden[it.Key] || it.ContentRating == "R" || (len(it.Genres) > 0 && it.Genres[0] == "Horror") {
			t.Fatalf("hidden title %d (%s) listed", it.Key, it.ContentRating)
		}
	}
	if fNew.loaded > 40 || fOld.loaded < 300 {
		t.Fatalf("loaded: new %d (cold+warm pages, want <= 40), old %d (want >= 300)", fNew.loaded, fOld.loaded)
	}
}

// The walk judges each row on its facts and is not touched: a viewer on it
// never reaches SkipBrowse and the hidden artist is still dropped.
func TestDeepPageSkipNotUsedByWalk(t *testing.T) {
	lib := core.Library{ID: 7, Source: core.LibraryPlugin}
	f := newSkipFake()
	s := newSkipService(t, f, true)
	page, err := s.readPluginLibraryItems(context.Background(), &core.User{ID: 5}, lib,
		frontend.ItemQuery{Limit: 10, Offset: 5}, nil) // artist level, Horror rule
	if err != nil {
		t.Fatal(err)
	}
	if f.skipCalls != 0 || f.skippedRows != 0 {
		t.Fatalf("SkipBrowse used on the walk: %d calls", f.skipCalls)
	}
	for _, it := range page.Items {
		if it.Genres[0] == "Horror" {
			t.Fatalf("hidden artist %q listed", it.Title)
		}
	}
}
