package personalize

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Recommendations pages: how a page's rows bind to served rows and arrange.

func pageServedRow(id, kind string, items int) core.HomeRow {
	r := core.HomeRow{HubID: id, Kind: kind, Title: id}
	for i := 0; i < items; i++ {
		r.Items = append(r.Items, core.Title{Key: core.MovieKey(int64(len(id)*100 + i + 1))})
	}
	r.Hub = core.Hub{ID: id, Items: r.Items}
	return r
}

func pageVisibleIDs(rows []core.HomeRow) []string {
	var out []string
	for _, r := range rows {
		if !r.Hidden {
			out = append(out, r.HubID)
		}
	}
	return out
}

func TestPickedSlotSkipsHiddenViewerHub(t *testing.T) {
	first := prow(KindPickedByEther, core.PlacementAuto, 0)
	first.ID = "rfirst"
	second := first
	second.ID = "rsecond"
	rows := []core.HomeRow{
		pageServedRow("home.top10.today", KindTop10Today, 10),
		pageServedRow("home.popular", KindPopular, 5),
		pageServedRow("home.trending", KindTrending, 5),
	}
	page := core.RowPage{
		Key: core.PageHome, ListOrder: true, Rows: []core.Row{first, second},
		Variants: []core.PageVariant{{Viewer: 1, Rows: []core.RowOverride{{
			Hub: "home.top10.today", Placement: &core.RowPlacement{Mode: core.PlacementHide},
		}}}},
	}
	for _, tt := range []struct {
		viewer int64
		want   []string
	}{
		{1, []string{"home.popular", "home.trending"}},
		{2, []string{"home.top10.today", "home.popular"}},
	} {
		pl := compilePage(page, true, tt.viewer, nil)
		got := arrangeListRows(rows, pl, tt.viewer, core.HubContext{}, nil, nil)
		if ids := pageVisibleIDs(got); !slices.Equal(ids, tt.want) {
			t.Fatalf("viewer %d: visible rows = %v, want %v", tt.viewer, ids, tt.want)
		}
		if got[0].RowID != first.ID || got[1].RowID != second.ID {
			t.Fatalf("viewer %d: expected both Picked slots to stay filled", tt.viewer)
		}
	}
}

func TestRemovedPickStaysOutOfRemainingSlots(t *testing.T) {
	h := newHarness(t, nil)
	ctx := t.Context()
	page := rpage(core.PageHome,
		prow(KindPickedByEther, core.PlacementAuto, 0),
		prow(KindPickedByEther, core.PlacementAuto, 0),
		prow(KindPickedByEther, core.PlacementAuto, 0),
	)
	page.ListOrder = true
	page = mustSavePage(t, h.e, page)
	draft := clonePage(page)
	draft.Rows = draft.Rows[1:]
	draft.ExcludedPicks = []core.PagePickExclusion{
		{Hub: "home.top10.today", Source: core.RowSource{Kind: KindTop10Today}},
	}
	rows := []core.HomeRow{
		pageServedRow("home.trending", KindTrending, 5),
		pageServedRow("home.popular", KindPopular, 5),
		pageServedRow("home.top10.today", KindTop10Today, 10),
	}
	hubs := []core.Hub{rows[0].Hub, rows[1].Hub, rows[2].Hub}
	h.e.SetExtraHomeRows(func(context.Context, *core.User, core.HubContext, string, int) []core.Hub {
		return slices.Clone(hubs)
	})
	before, err := h.e.PreviewPage(ctx, nil, page.Key, core.PagePreviewRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if ids := pageVisibleIDs(before.Rows); len(ids) != 3 || !slices.Contains(ids, "home.top10.today") {
		t.Fatalf("expected the original three picks, including the chart: %v", ids)
	}
	saved, err := h.e.SavePageVariant(ctx, draft, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.Rows) != 2 || len(saved.ExcludedPicks) != 1 {
		t.Fatalf("save restored the removed slot or lost the exclusion: %+v", saved)
	}
	check := func(adapter string, got []string) {
		t.Helper()
		if len(got) != 2 || slices.Contains(got, "home.top10.today") {
			t.Fatalf("%s served %v, want two picks without the removed chart", adapter, got)
		}
	}
	preview, err := h.e.PreviewPage(ctx, nil, page.Key, core.PagePreviewRequest{})
	if err != nil {
		t.Fatal(err)
	}
	check("preview", pageVisibleIDs(preview.Rows))
	user := &core.User{ID: 1}
	plex, err := h.e.FinalizeHome(ctx, user, core.HubContext{}, "home", hubs)
	if err != nil {
		t.Fatal(err)
	}
	var plexIDs []string
	for _, hub := range plex {
		plexIDs = append(plexIDs, hub.ID)
	}
	check("Plex", plexIDs)
	var candidates []core.NeutralHomeRow
	for _, row := range rows {
		candidates = append(candidates, core.NeutralHomeRow{ID: row.HubID, Kind: row.Kind, Items: row.Items})
	}
	for _, protocol := range []core.Protocol{"jellyfin", "vela"} {
		final, err := h.e.FinalizeNeutralHome(ctx, user, core.HomeSituation{Protocol: protocol}, "home", candidates)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, row := range final {
			ids = append(ids, row.ID)
		}
		check(string(protocol), ids)
	}
}

func TestMissingPinKeepsRoomForAutomaticRows(t *testing.T) {
	first := &rule{Slot: 1, Mode: core.PlacementPinned}
	missing := &rule{Slot: 2, Mode: core.PlacementPinned}
	later := &rule{Slot: 6, Mode: core.PlacementPinned}
	plan := &pagePlan{rules: []*rule{first, missing, later}}
	pool := []arrangeCandidate{
		{p: first, explicitAlways: true},
		{p: later, explicitAlways: true},
	}
	compactMissingPins(plan, pool)
	if got := pool[1].p.Slot; got != 5 {
		t.Fatalf("later pin = %d, want 5 after removing the one unavailable pin", got)
	}
	if later.Slot != 6 {
		t.Fatal("preview compaction mutated the saved page plan")
	}
}

func pageHiddenReason(rows []core.HomeRow, id string) string {
	for _, r := range rows {
		if r.HubID == id && r.Hidden {
			return r.HiddenCode
		}
	}
	return ""
}

func TestPinnedPageShowsListedRowsInOrder(t *testing.T) {
	rows := []core.HomeRow{
		pageServedRow("home.top10", KindTop10, 10),
		pageServedRow("home.trending", KindTrending, 12),
		pageServedRow("home.continue", KindContinue, 3),
		pageServedRow("home.popular", KindPopular, 0),
	}
	p := core.RowPage{Key: core.PageHome, Rows: []core.Row{
		prow(KindTrending, core.PlacementPinned, 1),
		prow(KindContinue, core.PlacementPinned, 2),
		prow(KindPopular, core.PlacementPinned, 3), // empty right now: skipped
	}}
	got := arrangePage(rows, compilePage(p, true, 1, nil), 1, hubContext(testNow, core.DeviceTV), 20)
	if ids := pageVisibleIDs(got); !slices.Equal(ids, []string{"home.trending", "home.continue"}) {
		t.Fatalf("pinned page = %v", ids)
	}
	if pageHiddenReason(got, "home.top10") != "" || pageHiddenReason(got, "home.popular") != "empty" {
		t.Fatalf("hidden reasons: %+v", got)
	}
	p.Rows = append(p.Rows, prow(KindTop10, core.PlacementAuto, 0))
	p.Variants = []core.PageVariant{{Viewer: 1, Rows: []core.RowOverride{{
		Row: p.Rows[0].ID, Placement: &core.RowPlacement{Mode: core.PlacementHide},
	}}}}
	got = arrangePage(rows, compilePage(p, true, 1, nil), 1, hubContext(testNow, core.DeviceTV), 20)
	if ids := pageVisibleIDs(got); !slices.Equal(ids, []string{"home.continue", "home.top10"}) {
		t.Fatalf("pinned page with first row hidden for the viewer = %v", ids)
	}
}

func TestListOrderKeepsListedRowsBeyondLegacyBudget(t *testing.T) {
	rows := []core.HomeRow{
		pageServedRow("home.top10", KindTop10, 10),
		pageServedRow("home.trending", KindTrending, 12),
		pageServedRow("home.popular", KindPopular, 12),
		pageServedRow("home.hiddengems", KindHiddenGems, 12),
	}
	p := rpage(core.PageHome, prow(KindPopular, core.PlacementPinned, 1), prow(KindTrending, core.PlacementAuto, 0))
	p.ListOrder = true
	got := arrangePage(rows, compilePage(p, true, 1, nil), 1, hubContext(testNow, core.DeviceTV), 3)
	if ids := pageVisibleIDs(got); !slices.Equal(ids, []string{"home.popular", "home.trending"}) {
		t.Fatalf("visible rows = %v", ids)
	}
	got = arrangePage(rows, compilePage(p, true, 1, nil), 1, hubContext(testNow, core.DeviceTV), 1)
	if ids := pageVisibleIDs(got); !slices.Equal(ids, []string{"home.popular", "home.trending"}) {
		t.Fatalf("short page = %+v", got)
	}
}

func TestAudienceVariantsAndSchedule(t *testing.T) {
	rows := []core.HomeRow{pageServedRow("home.trending", KindTrending, 12), pageServedRow("home.popular", KindPopular, 12)}
	kids := prow(KindPopular, core.PlacementAuto, 0)
	kids.Placement.Audience = core.Audience{Mode: core.AudienceOnly, Viewers: []int64{5}}
	tr := prow(KindTrending, core.PlacementAuto, 0)
	p := rpage(core.PageHome, tr, kids)

	viewerOverride(&p, 7, tr.ID, core.PlacementHide, 0)
	hc := hubContext(testNow, core.DeviceTV)
	if ids := pageVisibleIDs(arrangePage(rows, compilePage(p, true, 5, nil), 5, hc, 8)); !slices.Equal(ids, []string{"home.trending", "home.popular"}) && !slices.Equal(ids, []string{"home.popular", "home.trending"}) {
		t.Fatalf("viewer 5 = %v", ids)
	}
	got := arrangePage(rows, compilePage(p, true, 7, nil), 7, hc, 8)
	if ids := pageVisibleIDs(got); len(ids) != 0 || pageHiddenReason(got, "home.trending") != "hidden_viewer" {
		t.Fatalf("viewer 7 = %v %+v", ids, got)
	}
	// A saved device restriction is ignored while the schedule still applies.
	if err := json.Unmarshal([]byte(`{"when":{"days":[0,6]},"devices":["tv"]}`), &tr.Placement); err != nil {
		t.Fatal(err)
	}
	p2 := rpage(core.PageHome, tr)

	weekday := time.Date(2026, 11, 24, 21, 0, 0, 0, time.UTC) // a Tuesday
	saturday := time.Date(2026, 11, 28, 21, 0, 0, 0, time.UTC)
	if got := arrangePage(rows, compilePage(p2, true, 1, nil), 1, hubContext(weekday, core.DeviceTV), 8); pageHiddenReason(got, "home.trending") != "outside_schedule" {
		t.Fatalf("weekday: %+v", got)
	}
	if ids := pageVisibleIDs(arrangePage(rows, compilePage(p2, true, 1, nil), 1, hubContext(saturday, core.DeviceMobile), 8)); !slices.Contains(ids, "home.trending") {
		t.Fatalf("Saturday: %v", ids)
	}
}

func TestPersonalContinueWatchingOnlyClaimsItsAudience(t *testing.T) {
	h := newHarness(t, nil)
	personal := prow(KindContinue, core.PlacementPinned, 2)
	personal.Placement.Audience = core.Audience{Mode: core.AudienceOnly, Viewers: []int64{15}}
	hc := hubContext(testNow, core.DeviceTV)
	for _, page := range []struct {
		key                    core.PageKey
		continueID, trendingID string
	}{
		{core.PageHome, "home.continue", "home.trending"},
		{libPage(1), "movie.inprogress.1", "movie.trending@1"},
	} {
		t.Run(string(page.key), func(t *testing.T) {
			p := rpage(page.key, personal)
			ctx := withDraftPage(context.Background(), p)
			rows := []core.HomeRow{
				pageServedRow(page.trendingID, KindTrending, 8),
				pageServedRow(page.continueID, KindContinue, 3),
			}
			for _, viewer := range []int64{1, 2, 15} {
				pl := compilePage(p, true, viewer, nil)
				got := arrangePage(rows, pl, viewer, hc, 8)
				if ids := pageVisibleIDs(got); (viewer == 15 && !slices.Equal(ids, []string{page.continueID})) || (viewer != 15 && len(ids) > 0) {
					t.Fatalf("viewer %d: visible rows = %v", viewer, ids)
				}
				user := &core.User{ID: viewer}
				if page.key == core.PageHome && h.e.HomeRowEnabled(ctx, user, hc, page.continueID) != (viewer == 15) {
					t.Errorf("viewer %d: incorrect app-built Continue Watching visibility", viewer)
				}
				if viewer != 15 {
					preview := h.e.appendAbsentPageRows(ctx, got, pl, user, hc, "", nil)
					if pageHiddenReason(preview, "home."+personal.ID) != "audience" {
						t.Errorf("viewer %d: personal row missing from the preview's hidden rows", viewer)
					}
				}
			}
			shared := prow(KindContinue, core.PlacementAuto, 0)
			p.Rows = append(p.Rows, shared)
			if r := compilePage(p, true, 1, nil).match(rows[1]); r == nil || r.RowID != shared.ID {
				t.Fatal("the first in-audience plain row should bind the built-in hub")
			}
		})
	}
}

func TestOneRowPerLibraryBindsAndStaysTogether(t *testing.T) {
	row := prow(KindTrending, core.PlacementPinned, 2)
	row.Scope = core.RowScope{Libraries: []core.LibraryID{1, 2}, PerLibrary: true}
	p := rpage(core.PageHome, prow(KindContinue, core.PlacementPinned, 1), row)
	pl := compilePage(p, true, 1, nil)
	rows := []core.HomeRow{
		pageServedRow("home.continue", KindContinue, 2),
		pageServedRow("home."+row.ID+"@2", KindTrending, 12),
		pageServedRow("home."+row.ID+"@1", KindTrending, 12),
		pageServedRow("home.trending", KindTrending, 12), // the engine's own row: not a pick
	}
	got := arrangePage(rows, pl, 1, hubContext(testNow, core.DeviceTV), 8)
	ids := pageVisibleIDs(got)
	want := []string{"home.continue", "home." + row.ID + "@1", "home." + row.ID + "@2"}
	if len(ids) < 3 || !slices.Equal(ids[:3], want) || slices.Contains(ids, "home.trending") {
		t.Fatalf("fan-out = %v, want %v first and no plain trending", ids, want)
	}
	for _, r := range got {
		if r.HubID == "home."+row.ID+"@2" && (r.RowID != row.ID || r.Library != 2) {
			t.Fatalf("fan-out row identity: %+v", r)
		}
	}
	// Titles: "{library}" in the owner's name, else source + library.
	base := &pageRowBase{kind: KindTrending}
	named := &rule{Name: "Hot in {library}"}
	if c := pageCandRow(named, base, nil, "Anime Shows", "x", "Trending"); c.title != "Hot in Anime Shows" {
		t.Fatalf("named = %q", c.title)
	}
	if c := pageCandRow(&rule{}, base, nil, "Movies", "x", "Trending"); c.title != "Trending Movies" {
		t.Fatalf("plain = %q", c.title)
	}
}

func TestPageRowsBuiltForThePageAndScope(t *testing.T) {
	trending := testRow(KindTrending, "trending", nil)
	var items []candItem
	for i := 0; i < 6; i++ {
		typ, key := core.TypeMovie, core.MovieKey(int64(i+1))
		if i%2 == 1 {
			typ, key = core.TypeShow, core.ShowKey(int64(i+1))
		}
		items = append(items, candItem{t: core.Title{Key: key, Type: typ, Genres: []string{"Animation"}}})
	}
	trending.items = items
	trending.typed = splitTyped(items, 10)
	h := newHarness(t, func(o *Options) {
		o.PageLibraries = func(context.Context) []core.PageLibrary {
			return []core.PageLibrary{
				{ID: 1, Name: "Movies", MediaType: core.TypeMovie, Experience: "watch", Caps: []string{core.CapCharts, core.CapTaste, core.CapMovies}},
				{ID: 2, Name: "TV Shows", MediaType: core.TypeShow, Experience: "watch", Caps: []string{core.CapCharts, core.CapTaste, core.CapEpisodes}},
				{ID: 9, Name: "Music", Experience: "listen", Plugin: "Music", Caps: []string{core.CapShelves}},
			}
		}
	})
	row := prow(KindTrending, core.PlacementAuto, 0)
	row.Scope = core.RowScope{PerLibrary: true}
	p := rpage(core.PageHome, row)
	pl := h.e.compilePlan(context.Background(), p, true, 1)
	got := h.e.pageRows(context.Background(), pl, emptyModel(trending), nil, &core.User{ID: 1}, "")
	if len(got) != 2 || got[0].title != "Trending Movies" || got[1].title != "Trending TV Shows" {
		t.Fatalf("any library, one row each = %+v", got)
	}
	for _, it := range got[0].items {
		if it.t.Type != core.TypeMovie {
			t.Fatalf("a show in the movies row: %+v", it)
		}
	}
	// A viewer who can't see TV Shows gets only the movies row.
	got = h.e.pageRows(context.Background(), pl, emptyModel(trending), nil, &core.User{ID: 1, AllowedLibraries: []core.LibraryID{1}}, "")
	if len(got) != 1 || got[0].id != row.ID+"@1" {
		t.Fatalf("library limits = %+v", got)
	}

	for _, kind := range []string{KindTop10, KindDifferent, KindCrowd} {
		t.Run(kind, func(t *testing.T) {
			src, ok := h.e.sourceInfo(kind)
			if !ok || !src.Split {
				t.Fatalf("%s does not allow rows per library", kind)
			}
			modelRow := *trending
			modelRow.kind = kind
			row := prow(kind, core.PlacementAuto, 0)
			row.Name = "Picks {library}"
			row.Scope.PerLibrary = true
			pl := h.e.compilePlan(t.Context(), rpage(core.PageHome, row), true, 1)
			built := h.e.pageRows(t.Context(), pl, emptyModel(&modelRow), nil, &core.User{ID: 1}, "")
			if len(built) != 2 || built[0].title != "Picks Movies" || built[1].title != "Picks TV Shows" {
				t.Fatalf("split %s: %+v", kind, built)
			}
			for i, want := range []core.MediaType{core.TypeMovie, core.TypeShow} {
				for _, item := range built[i].items {
					if item.t.Type != want {
						t.Fatalf("%s row contains %s, want %s", kind, item.t.Type, want)
					}
				}
			}
		})
	}

}

type recentBatchContextKey struct{}

type recentBatchCatalog struct {
	core.Catalog
	completed []int
	fail      bool
}

func (c *recentBatchCatalog) DeferLibraryRowFacts(ctx context.Context) (context.Context, func([][]core.Title) error) {
	return context.WithValue(ctx, recentBatchContextKey{}, true), func(pages [][]core.Title) error {
		c.completed = append(c.completed, len(pages))
		if c.fail {
			return core.ErrNotAvailable
		}
		for _, page := range pages {
			page[0].AddedAt = testNow.Add(time.Duration(page[0].Key.TMDB()) * time.Hour)
		}
		return nil
	}
}

func TestPageRowsBatchRecentlyAddedAcrossRules(t *testing.T) {
	perLibrary := prow(KindRecentlyAdded, core.PlacementAuto, 0)
	perLibrary.Scope = core.RowScope{Libraries: []core.LibraryID{1}, PerLibrary: true}
	merged := prow(KindRecentlyAdded, core.PlacementAuto, 0)
	merged.Scope = core.RowScope{Libraries: []core.LibraryID{1, 2}}
	pl := &pagePlan{
		key: core.PageHome,
		derived: []*rule{
			{RowID: perLibrary.ID, Status: "eligible", row: &perLibrary},
			{RowID: merged.ID, Status: "eligible", row: &merged},
		},
		libraries: map[core.LibraryID]core.PageLibrary{
			1: {ID: 1, Name: "First", MediaType: core.TypeMovie, Caps: []string{core.CapMovies, core.CapAdded}},
			2: {ID: 2, Name: "Second", MediaType: core.TypeMovie, Caps: []string{core.CapMovies, core.CapAdded}},
		},
	}
	for _, tc := range []struct {
		name string
		app  string
		fail bool
	}{
		{name: "Vela", app: "vela"},
		{name: "Plex", app: "plex"},
		{name: "retry", app: "vela", fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			catalog := &recentBatchCatalog{fail: tc.fail}
			var regularReads int
			engine := &Engine{catalog: catalog, opts: Options{BrowsePageLibrary: func(ctx context.Context, id core.LibraryID, q core.BrowseQuery) (core.Page, error) {
				if q.Sort != core.SortAdded || q.Limit != pageRowListLen || !q.NoTotal || !q.Filter.KnownAddedDate || core.CatalogViewerID(ctx) != 1 {
					t.Fatalf("window query changed: %+v", q)
				}
				title := core.Title{Key: core.MovieKey(int64(id)), Type: core.TypeMovie}
				if ctx.Value(recentBatchContextKey{}) == nil {
					regularReads++
					title.AddedAt = testNow.Add(time.Duration(id) * time.Hour)
				}
				return core.Page{Items: []core.Title{title}}, nil
			}}}
			rows := engine.pageRows(core.WithLiveApp(t.Context(), tc.app), pl, emptyModel(), nil, &core.User{ID: 1}, "")
			if !slices.Equal(catalog.completed, []int{3}) {
				t.Fatalf("completion windows = %v, want one batch of three windows", catalog.completed)
			}
			wantRegularReads := 0
			if tc.fail {
				wantRegularReads = 3
			}
			if regularReads != wantRegularReads {
				t.Fatalf("independent reads = %d, want %d", regularReads, wantRegularReads)
			}
			if len(rows) != 2 || rows[0].id != perLibrary.ID+"@1" || rows[1].id != merged.ID || len(rows[0].items) != 1 || len(rows[1].items) != 2 ||
				rows[0].items[0].t.Key != core.MovieKey(1) || rows[1].items[0].t.Key != core.MovieKey(2) || rows[1].items[1].t.Key != core.MovieKey(1) {
				t.Fatalf("row membership, identity or order changed: %+v", rows)
			}
		})
	}
}

func TestHomeRecentlyAddedKeepsPersonalVideosInDedicatedRows(t *testing.T) {
	const movies, videos = core.LibraryID(1), core.LibraryID(3)
	movieKey, videoKey := core.MovieKey(101), core.LocalKey(301)
	pl := &pagePlan{key: core.PageHome, libraries: map[core.LibraryID]core.PageLibrary{
		movies: {ID: movies, Name: "Movies", MediaType: core.TypeMovie, Caps: []string{core.CapMovies, core.CapAdded}},
		videos: {ID: videos, Name: "Family videos", MediaType: core.TypeHomeVideo, Caps: []string{core.CapAdded}},
	}}
	for _, tc := range []struct {
		id    string
		scope core.RowScope
	}{
		{"global", core.RowScope{}},
		{"combined", core.RowScope{Libraries: []core.LibraryID{movies, videos}}},
		{"family", core.RowScope{Libraries: []core.LibraryID{videos}}},
		{"split", core.RowScope{PerLibrary: true}},
	} {
		row := prow(KindRecentlyAdded, core.PlacementAuto, 0)
		row.ID, row.Scope = tc.id, tc.scope
		pl.derived = append(pl.derived, &rule{RowID: row.ID, Status: "eligible", row: &row})
	}
	for _, app := range []string{"plex", "vela", "jellyfin", "emby", "stremio", "silo"} {
		t.Run(app, func(t *testing.T) {
			for _, tc := range []struct {
				name  string
				user  core.User
				visit core.LibraryID
				want  map[string]core.RatingKey
			}{
				{"owner", core.User{ID: 1, IsOwner: true}, 0,
					map[string]core.RatingKey{"global": movieKey, "combined": movieKey, "family": videoKey, "split@1": movieKey, "split@3": videoKey}},
				{"movies only", core.User{ID: 2, AllowedLibraries: []core.LibraryID{movies}}, 0,
					map[string]core.RatingKey{"global": movieKey, "combined": movieKey, "split@1": movieKey}},
				{"videos only", core.User{ID: 3, AllowedLibraries: []core.LibraryID{videos}}, 0,
					map[string]core.RatingKey{"family": videoKey, "split@3": videoKey}},
				{"scoped visit", core.User{ID: 1, IsOwner: true}, videos,
					map[string]core.RatingKey{"family": videoKey, "split@3": videoKey}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					var personalReads, wantPersonalReads int
					for _, key := range tc.want {
						if key == videoKey {
							wantPersonalReads++
						}
					}
					engine := &Engine{catalog: &recentBatchCatalog{}, opts: Options{
						BrowsePageLibrary: func(_ context.Context, id core.LibraryID, _ core.BrowseQuery) (core.Page, error) {
							if id != movies || !tc.user.AllowsLibrary(id) {
								t.Fatalf("unexpected catalogue library read: %d", id)
							}
							return core.Page{Items: []core.Title{{Key: movieKey, Type: core.TypeMovie}}}, nil
						},
						PersonalRecent: func(_ context.Context, viewer *core.User, id core.LibraryID, _ int) ([]core.Title, error) {
							if id != videos || viewer.ID != tc.user.ID || !viewer.AllowsLibrary(id) {
								t.Fatalf("unexpected personal library read: viewer %d library %d", viewer.ID, id)
							}
							personalReads++
							return []core.Title{{Key: videoKey, Type: core.TypeMovie, LibraryID: videos}}, nil
						},
					}}
					rows := engine.pageRows(core.WithLiveApp(t.Context(), app), pl, emptyModel(), nil, &tc.user, "", tc.visit)
					for _, row := range rows {
						if expected, ok := tc.want[row.id]; !ok || len(row.items) != 1 || row.items[0].t.Key != expected {
							var got []core.RatingKey
							for _, item := range row.items {
								got = append(got, item.t.Key)
							}
							t.Fatalf("unexpected keys in %s: %v, want one item with key %d", row.id, got, expected)
						}
						delete(tc.want, row.id)
					}
					if len(tc.want) != 0 {
						t.Fatalf("missing rows: %v", tc.want)
					}
					if personalReads != wantPersonalReads {
						t.Fatalf("personal library reads = %d, want %d", personalReads, wantPersonalReads)
					}
				})
			}
		})
	}
}

func TestSuppressedEngineRowWhenThePageBuildsItsOwn(t *testing.T) {
	day := prow(KindTrending, core.PlacementAuto, 0)
	day.Source.Params = map[string]string{"window": "day"}
	day.Placement.Audience = core.Audience{Mode: core.AudienceOnly, Viewers: []int64{15}}
	p := rpage(core.PageHome, day)
	weekly := core.HomeRow{HubID: "home.trending", Kind: KindTrending}
	pl := compilePage(p, true, 15, nil)
	if pl.match(weekly) != nil {
		t.Fatal("the engine's weekly row should give way to the page's Today row")
	}
	if pl.match(core.HomeRow{HubID: "home." + day.ID, Kind: KindTrending}) == nil {
		t.Fatal("the page's own row must bind")
	}
	if other := compilePage(p, true, 1, nil); other.match(weekly) != nil {
		t.Fatal("an unlisted weekly row must stay off the page outside the Today row's audience")
	}
	p.Rows = append(p.Rows, prow(KindTrending, core.PlacementAuto, 0))
	plain := compilePage(p, true, 1, nil)
	if plain.match(weekly) == nil {
		t.Fatal("a plain row binds the engine's own row")
	}
}

func TestUnsavedPluginPageKeepsPluginRowsInProducerOrder(t *testing.T) {
	libs := map[core.LibraryID]core.PageLibrary{9: {ID: 9, Name: "Music", Plugin: "Music"}}
	pl := compilePage(DefaultPage(core.LibraryPage(9, "home")), false, 1, libs)
	e := &Engine{}
	const nonPluginHub = "home.trending"
	rows := []core.HomeRow{
		pageServedRow("plugin:9:continue", KindContinue, 2),
		pageServedRow("plugin:9:facet:genre:rock", "plugin", 8),
		pageServedRow(nonPluginHub, KindTrending, 8),
		pageServedRow("plugin:9:shelf:new", "plugin", 8),
		pageServedRow("plugin:9:shelf:charts", "plugin", 8),
	}
	got := arrangePage(rows, e.pluginDefaultPlan(pl, rows), 1, hubContext(testNow, core.DeviceTV), 8)
	if slices.ContainsFunc(got, func(row core.HomeRow) bool { return row.HubID == nonPluginHub }) {
		t.Fatalf("non-plugin row %q appeared on the plugin page", nonPluginHub)
	}
	want := []string{
		"plugin:9:continue",
		"plugin:9:facet:genre:rock",
		"plugin:9:shelf:new",
		"plugin:9:shelf:charts",
	}
	if ids := pageVisibleIDs(got); !slices.Equal(ids, want) {
		t.Fatalf("plugin page rows = %v, want %v", ids, want)
	}
}

func TestSavePageRevisionsAndValidation(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	p := rpage(core.PageHome, prow(KindTrending, core.PlacementPinned, 2))
	p.Rows[0].ID = "rclient01" // client-made ids are kept when well formed
	saved, err := h.e.SavePage(ctx, p)
	if err != nil || saved.Revision != 1 || saved.Rows[0].ID != "rclient01" {
		t.Fatalf("first save = %+v %v", saved, err)
	}
	if _, err := h.e.SavePage(ctx, p); !errors.Is(err, ErrPageConflict) {
		t.Fatalf("stale save = %v", err)
	}
	bad := []func(*core.RowPage){
		func(p *core.RowPage) { p.Rows[0].Source.Kind = "no-such-row" },
		func(p *core.RowPage) { p.Rows[0].Source.Params = map[string]string{"window": "month"} },
		func(p *core.RowPage) { p.Rows[0].Source.Kind = KindContinue; p.Rows[0].Scope.PerLibrary = true },
		func(p *core.RowPage) { p.Key = libPage(1); p.Rows[0].Scope.Libraries = []core.LibraryID{2} },
		func(p *core.RowPage) { p.Key = libPage(1); p.Rows[0].Source.Kind = KindLive },
	}
	for i, m := range bad {
		q := rpage(core.PageHome, prow(KindTrending, core.PlacementAuto, 0))
		m(&q)
		var ve *ValidationError
		if _, err := h.e.NormalizePage(ctx, q); !errors.As(err, &ve) {
			t.Errorf("case %d: want a validation error, got %v", i, err)
		}
	}
	// A plugin's list stays on the page while the plugin isn't loaded.
	q := rpage(core.PageHome, prow("plugin:gone/list", core.PlacementAuto, 0))
	if _, err := h.e.NormalizePage(ctx, q); err != nil {
		t.Fatalf("unloaded plugin list: %v", err)
	}
	if err := h.e.ResetPage(ctx, core.PageHome); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.e.Page(ctx, core.PageHome); ok {
		t.Fatal("reset page still saved")
	}
}

func TestMigrateRowsPagesFromTheOldLayout(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	old := `{"global":[
		{"section":"home","maxRows":12,"rows":[
			{"row":"home.continue","status":"always","slot":1},
			{"row":"trending","status":"always","slot":2,"style":"shelf","hideWatched":true},
			{"row":"collection.trending-day-movie","status":"always"},
			{"row":"because.*","status":"eligible","maxPerPage":2},
			{"row":"top-10","status":"eligible"},
			{"row":"top-rated","status":"off"},
			{"row":"collection:42","status":"always","when":{"days":[5,6],"devices":["tv"]}}
		]},
		{"section":"library:1","maxRows":2,"rows":[
			{"row":"movie.era","status":"always","slot":1},
			{"row":"movie.trending","status":"always","slot":2}
		]}],
	 "viewers":[{"userId":7,"pages":[{"section":"home","rows":[
			{"row":"trending","status":"off"},
			{"row":"hidden-gems","status":"always"}
	 ]}]}]}`
	if err := h.e.SetMigrationState(ctx, pagesBackupMeta, old); err != nil {
		t.Fatal(err)
	}
	n, err := h.e.MigrateRowsPages(ctx, []LegacyCollectionPlacement{
		{ID: "42", MediaType: "movie", Enabled: true, HomeRow: true, Viewers: []int64{3, 4}},
		{ID: "77", MediaType: "movie", Enabled: true, HomeRow: true},
		{ID: "trending-week-movie", Enabled: true, HomeRow: true},
	})
	if err != nil || n != 2 {
		t.Fatalf("migrated %d pages: %v", n, err)
	}
	home, ok := h.e.Page(ctx, core.PageHome)
	if !ok {
		t.Fatalf("home = %+v", home)
	}
	find := func(p core.RowPage, kind, param string) *core.Row {
		for i := range p.Rows {
			r := &p.Rows[i]
			if r.Source.Kind == kind && (param == "" || r.Source.Params["collection"] == param || r.Source.Params["window"] == param) {
				return r
			}
		}
		return nil
	}
	if r := find(home, KindContinue, ""); r == nil || r.Placement.Mode != core.PlacementAuto || home.Rows[0].ID != r.ID {
		t.Fatalf("continue = %+v", r)
	}
	if r := find(home, KindTrending, ""); r == nil || home.Rows[1].ID != r.ID || r.Look.Style != core.RowStyleStandard || !r.Look.HideWatched {
		t.Fatalf("trending = %+v", r)
	}
	if r := find(home, KindTrending, "day"); r == nil || r.Placement.Mode != core.PlacementAuto || !slices.Equal(r.Scope.Libraries, []core.LibraryID{core.LibraryMovies}) {
		t.Fatalf("discovery collection → Trending Today, Movies: %+v", r)
	}
	if r := find(home, KindBecause, ""); r == nil || r.Source.Params["count"] != "2" || r.Placement.Mode != core.PlacementAuto {
		t.Fatalf("because-you-watched = %+v", r)
	}
	if find(home, KindPickedByEther, "") == nil {
		t.Fatal("suggestion placeholder is missing")
	}
	if r := find(home, KindTopRated, ""); r != nil {
		t.Fatalf("top rated = %+v", r)
	}
	r42 := find(home, SourceCollection, "42")
	if r42 == nil || r42.Placement.When == nil ||
		r42.Placement.Audience.Mode != core.AudienceOnly || !slices.Equal(r42.Placement.Audience.Viewers, []int64{3, 4}) {
		t.Fatalf("collection 42 = %+v", r42)
	}
	if r := find(home, SourceCollection, "77"); r == nil || r.Placement.Mode != core.PlacementAuto {
		t.Fatalf("collection 77 published to Home = %+v", r)
	}
	if find(home, SourceCollection, "trending-week-movie") != nil {
		t.Fatal("a discovery collection's own targets must not add a collection row")
	}
	v := home.VariantFor(7)
	if v == nil || len(v.Rows) != 1 {
		t.Fatalf("viewer 7 variant = %+v", v)
	}
	if hg := find(home, KindHiddenGems, ""); hg == nil || hg.Placement.Audience.Mode != core.AudienceOnly || !slices.Equal(hg.Placement.Audience.Viewers, []int64{7}) {
		t.Fatalf("a row only viewer 7 had = %+v", hg)
	}
	// Every row anchored and the length cut to them: an list in pinned order now.
	movies, ok := h.e.Page(ctx, libPage(1))
	if !ok || len(movies.Rows) != 2 || movies.Rows[0].Source.Kind != KindEra || movies.Rows[0].Placement.Mode != core.PlacementAuto {
		t.Fatalf("movies = %+v", movies)
	}
}

// Two pins on one position: the first keeps it, the next says which row
// holds the place; Ether's own rows say what they really follow.
func TestPinCollisionAndNeighbourWhy(t *testing.T) {
	a := prow(KindPopular, core.PlacementPinned, 2)
	b := prow(KindTrending, core.PlacementPinned, 2)
	p := rpage(core.PageHome, a, b, prow(KindTop10, core.PlacementAuto, 0))
	rows := []core.HomeRow{
		pageServedRow("home.popular", KindPopular, 12),
		pageServedRow("home.trending", KindTrending, 12),
		pageServedRow("home.top10", KindTop10, 10),
	}
	var got []core.HomeRow
	for _, r := range arrangePage(rows, compilePage(p, true, 1, nil), 1, hubContext(testNow, core.DeviceTV), 8) {
		if !r.Hidden {
			got = append(got, r)
		}
	}
	if len(got) != 3 || got[1].HubID != "home.popular" || got[2].HubID != "home.trending" {
		t.Fatalf("order = %v", pageVisibleIDs(got))
	}
	if want := "Pinned to #2 for everyone; home.popular is pinned there too, so it's at #3"; got[2].Why != want {
		t.Fatalf("collision why = %q", got[2].Why)
	}
}

func TestPageSourcesActivityCards(t *testing.T) {
	h := newHarness(t, func(o *Options) {
		o.PageLibraries = func(context.Context) []core.PageLibrary {
			return []core.PageLibrary{
				{ID: 1, MediaType: core.TypeMovie, Caps: []string{core.CapProgress}},
				{ID: 2, MediaType: core.TypeShow, Caps: []string{core.CapProgress, core.CapEpisodes}},
				{ID: 3, Caps: []string{core.CapProgress, core.CapEpisodes}},
			}
		}
	})
	for _, tc := range []struct {
		page core.PageKey
		kind string
		card string
	}{
		{core.PageHome, KindContinue, core.CardLandscape},
		{core.PageHome, KindUpNext, core.CardLandscape},
		{libPage(1), KindContinue, ""},
		{libPage(2), KindContinue, core.CardLandscape},
		{libPage(3), KindContinue, core.CardLandscape},
	} {
		t.Run(string(tc.page)+"/"+tc.kind, func(t *testing.T) {
			sources, err := h.e.PageSources(context.Background(), tc.page)
			if err != nil {
				t.Fatal(err)
			}
			i := slices.IndexFunc(sources.Sources, func(s core.PageSource) bool { return s.Kind == tc.kind })
			if i < 0 {
				t.Fatalf("source %q is missing", tc.kind)
			}
			if got := sources.Sources[i].Look.Card; got != tc.card {
				t.Errorf("usual card = %q, want %q", got, tc.card)
			}
		})
	}
}

func TestPageSourcesListsPluginSurfaceOnce(t *testing.T) {
	h := newHarness(t, func(o *Options) {
		o.Surfaces = func(context.Context) []core.SurfaceInfo {
			return []core.SurfaceInfo{{Plugin: "org.ether.sports", ID: "tonight", Title: "Tonight", PluginName: "Sports"}}
		}
	})
	sources, err := h.e.PageSources(context.Background(), core.PageHome)
	if err != nil {
		t.Fatal(err)
	}
	for _, source := range sources.Sources {
		if source.Kind == SourceSurface {
			want := []core.ParamOption{{Value: "org.ether.sports:tonight", Label: "Sports · Tonight"}}
			if !source.Available || !slices.Equal(source.Refs, want) {
				t.Fatalf("surface options: %+v", source)
			}
			return
		}
	}
	t.Fatal("no surface source")
}

type specCollections struct {
	fakeCollections
	t       *testing.T
	reads   int
	ownerID int64
}

func (s *specCollections) GetSpec(_ context.Context, id string) (*core.CollectionSpec, error) {
	s.reads++
	if id != "14" {
		s.t.Fatalf("spec lookup = %q, want 14", id)
	}
	return &core.CollectionSpec{ID: id, Name: "Marvel Cinematic Universe", OwnerUserID: s.ownerID}, nil
}

func TestPickedSourceRowsAreNamedByWhatWasPicked(t *testing.T) {
	mcu := &pageRowBase{kind: KindCollectionPrefix + "14", title: "Marvel Cinematic Universe", source: core.RowSourceOwner}
	cases := []struct {
		name, rowName, library, want string
		base                         *pageRowBase
	}{
		{"collection per library", "", "Movies", "Marvel Cinematic Universe Movies", mcu},
		{"collection combined", "", "", "Marvel Cinematic Universe", mcu},
		{"owner name wins", "MCU {library}", "Movies", "MCU Movies", mcu},
		{"placeholder without a library", "MCU {library}", "", "MCU", mcu},
		{"placeholder only, no library", "{library}", "", "Marvel Cinematic Universe", mcu},
		{"engine rows keep the source title", "", "Movies", "Trending Movies", &pageRowBase{kind: KindTrending, title: "Because you watched Alien"}},
		{"untitled owner shelf keeps its fallback", "", "Music", "Newest Music", &pageRowBase{kind: SourceShelf, source: core.RowSourceOwner}},
	}
	for _, tc := range cases {
		sourceTitle := "Collection"
		if tc.base.kind == KindTrending {
			sourceTitle = "Trending"
		} else if tc.base.kind == SourceShelf {
			sourceTitle = "Newest"
		}
		if c := pageCandRow(&rule{Name: tc.rowName}, tc.base, nil, tc.library, "x", sourceTitle); c.title != tc.want {
			t.Errorf("%s: title = %q, want %q", tc.name, c.title, tc.want)
		}
	}
}

func TestCollectionRowPerLibraryIsNamedAfterTheCollection(t *testing.T) {
	h := newHarness(t, func(o *Options) {
		o.PageLibraries = func(context.Context) []core.PageLibrary {
			return []core.PageLibrary{
				{ID: 1, Name: "Movies", MediaType: core.TypeMovie, Experience: "watch", Caps: []string{core.CapCatalogue, core.CapMovies}},
				{ID: 2, Name: "TV Shows", MediaType: core.TypeShow, Experience: "watch", Caps: []string{core.CapCatalogue, core.CapEpisodes}},
			}
		}
	})
	owner := testRow(KindCollectionPrefix+"14", "collection.14", []candItem{
		{t: core.Title{Key: core.MovieKey(1), Type: core.TypeMovie}},
		{t: core.Title{Key: core.ShowKey(2), Type: core.TypeShow}},
	})
	owner.title, owner.source = "Marvel Cinematic Universe", core.RowSourceOwner
	row := prow(KindCollectionPrefix+"14", core.PlacementPinned, 1)
	row.Scope = core.RowScope{PerLibrary: true}
	pl := h.e.compilePlan(context.Background(), rpage(core.PageHome, row), true, 1)
	got := h.e.pageRows(context.Background(), pl, emptyModel(), []*candRow{owner}, &core.User{ID: 1}, "")
	if len(got) != 2 || got[0].title != "Marvel Cinematic Universe Movies" || got[1].title != "Marvel Cinematic Universe TV Shows" {
		var titles []string
		for _, c := range got {
			titles = append(titles, c.title)
		}
		t.Fatalf("per-library collection rows = %q", titles)
	}
}

func TestNamedPerLibraryRowKeepsItsLibraryAfterArranging(t *testing.T) {
	row := prow(KindTrending, core.PlacementPinned, 1)
	row.Name = "Hot in {library}"
	row.Scope = core.RowScope{Libraries: []core.LibraryID{1, 2}, PerLibrary: true}
	libs := map[core.LibraryID]core.PageLibrary{1: {ID: 1, Name: "Movies"}, 2: {ID: 2, Name: "TV Shows"}}
	pl := compilePage(rpage(core.PageHome, row), true, 1, libs)
	movies := pageServedRow("home."+row.ID+"@1", KindTrending, 12)
	movies.Title, movies.Hub.Title = "Hot in Movies", "Hot in Movies"
	shows := pageServedRow("home."+row.ID+"@2", KindTrending, 12)
	shows.Title, shows.Hub.Title = "Hot in TV Shows", "Hot in TV Shows"
	got := arrangePage([]core.HomeRow{movies, shows}, pl, 1, hubContext(testNow, core.DeviceTV), 8)
	titles := map[string]string{}
	for _, r := range got {
		if !r.Hidden {
			titles[r.HubID] = r.Title + " | " + r.Hub.Title
		}
	}
	if titles[movies.HubID] != "Hot in Movies | Hot in Movies" || titles[shows.HubID] != "Hot in TV Shows | Hot in TV Shows" {
		t.Fatalf("arranged titles = %v", titles)
	}
}

func TestAbsentDerivedCollectionRowIsListedByItsName(t *testing.T) {
	collections := &specCollections{t: t}
	e := &Engine{opts: Options{Collections: collections}}
	for name, want := range map[string]string{"": "Marvel Cinematic Universe", "MCU {library}": "MCU"} {
		row := prow(KindCollectionPrefix+"14", core.PlacementPinned, 1)
		row.Scope = core.RowScope{PerLibrary: true}
		row.Name = name
		pl := compilePage(rpage(core.PageHome, row), true, 1, nil)
		got := e.appendAbsentPageRows(t.Context(), nil, pl, &core.User{ID: 1}, hubContext(testNow, core.DeviceTV), "", nil)
		if len(got) != 1 || got[0].Title != want || got[0].Hub.Title != want || got[0].HiddenCode != "collection_empty" {
			t.Fatalf("absent row with name %q = %+v, want title %q and empty reason", name, got, want)
		}
	}
	if collections.reads != 2 {
		t.Fatalf("spec lookups = %d, want one per absent row", collections.reads)
	}
}

func TestAbsentParameterizedPluginRowUsesPickedTitle(t *testing.T) {
	row := prow("plugin:example/list", core.PlacementPinned, 1)
	row.Source.Params = map[string]string{"genre": "Action"}
	row.Scope = core.RowScope{PerLibrary: true}
	pl := compilePage(rpage(core.PageHome, row), true, 1, nil)
	user := &core.User{ID: 1}
	hc := hubContext(testNow, core.DeviceTV)
	id := core.PluginListRowID(row.Source.Kind, row.Source.Params)
	e := &Engine{opts: Options{Collections: &fakeCollections{}}, owner: map[string]*ownerEntry{}}
	prefix, scope := e.ownerScopeKey(user, pl)
	e.owner[prefix+hc.Now.Format("2006-01-02")+scope] = &ownerEntry{
		at:   hc.Now,
		rows: []core.CollectionRow{{CollectionID: id, Hub: core.Hub{Title: "Action in the Alps"}}},
	}
	_, _, got, _ := e.pageRowIdentity(pl.rules[0], user, hc, "", pl, nil)
	if got != "Action in the Alps" {
		t.Fatalf("absent plugin row title = %q", got)
	}
}

func TestViewerRowTitleUsesOnlySharedOrOwnedCollectionNames(t *testing.T) {
	collections := &specCollections{t: t, ownerID: 1}
	e := &Engine{opts: Options{Collections: collections}}
	row := prow(KindCollectionPrefix+"14", core.PlacementPinned, 1)
	for viewer, want := range map[int64]string{1: "Marvel Cinematic Universe", 2: "Collection"} {
		kind, title := e.ViewerRowTitle(t.Context(), &core.User{ID: viewer}, "", &row)
		if kind != SourceCollection || title != want {
			t.Fatalf("viewer %d got (%q, %q), want collection %q", viewer, kind, title, want)
		}
	}
	row.Name = "MCU {library}"
	if _, title := e.ViewerRowTitle(t.Context(), &core.User{ID: 1}, "", &row); title != "MCU" || collections.reads != 2 {
		t.Fatalf("explicit title = %q, collection lookups = %d", title, collections.reads)
	}
}

func TestPreviewListsEveryServedRowInListOrder(t *testing.T) {
	h := newHarness(t, nil)
	first := prow(KindNewlyAvailMovies, core.PlacementAuto, 0)
	last := prow(KindNewlyAvailEpisodes, core.PlacementPinned, 1)
	page := rpage(core.PageHome, first, last)
	page.ListOrder = true

	h.e.SetExtraHomeRows(func(context.Context, *core.User, core.HubContext, string, int) []core.Hub {
		return []core.Hub{
			pageServedRow("availability.movies", KindNewlyAvailMovies, 1).Hub,
			pageServedRow("availability.episodes", KindNewlyAvailEpisodes, 1).Hub,
		}
	})
	preview, err := h.e.PreviewPage(t.Context(), nil, page.Key, core.PagePreviewRequest{Page: &page})
	if err != nil {
		t.Fatal(err)
	}
	if rows := preview.Rows; len(rows) != 2 || rows[0].RowID != first.ID || rows[0].Ghost ||
		rows[1].RowID != last.ID || rows[1].Ghost {
		t.Fatalf("preview in served order = %+v", rows)
	}
}

func TestScopedPageSavesPreserveOtherEdits(t *testing.T) {
	h := newHarness(t, nil)
	ctx := t.Context()
	trending := prow(KindTrending, core.PlacementAuto, 0)
	base := mustSavePage(t, h.e, rpage(core.PageHome, trending))
	const viewer = 7
	everyone := clonePage(base)
	everyone.Rows[0].Name = "Trending this week"
	kid := clonePage(base)
	kid.Rows = append(kid.Rows, prow(KindContinue, core.PlacementPinned, 1))
	kid.Rows[1].Placement.Audience = core.Audience{Mode: core.AudienceOnly, Viewers: []int64{viewer}}
	onlyFixed := true
	kid.Variants = []core.PageVariant{{Viewer: viewer, OnlyFixed: &onlyFixed}}
	save := func(p core.RowPage, scope int64) core.RowPage {
		t.Helper()
		saved, err := h.e.SavePageVariant(ctx, p, scope)
		if err != nil {
			t.Fatal(err)
		}
		return saved
	}
	save(kid, viewer)
	merged := save(everyone, 0)
	if merged.RowByID(trending.ID).Name != everyone.Rows[0].Name ||
		merged.RowByID(kid.Rows[1].ID) == nil || !compilePage(merged, true, viewer, nil).onlyFixed() ||
		compilePage(merged, true, viewer+1, nil).onlyFixed() {
		t.Fatalf("scoped saves did not merge: %+v", merged)
	}
	if _, err := h.e.SavePageVariant(ctx, kid, viewer); !errors.Is(err, ErrPageConflict) {
		t.Fatalf("stale save in the same scope returned %v", err)
	}

	laterKid := clonePage(merged)
	laterKid.Variants[0].OnlyFixed = nil
	laterEveryone := clonePage(merged)
	laterEveryone.RowByID(trending.ID).Name = "Fresh picks"
	save(laterEveryone, 0)
	merged = save(laterKid, viewer)
	if merged.RowByID(trending.ID).Name != "Fresh picks" || compilePage(merged, true, viewer, nil).onlyFixed() {
		t.Fatalf("reverse-order scoped saves did not merge: %+v", merged)
	}
}

func TestEmptyFixedRowCollapsesBeforeAutomaticRows(t *testing.T) {
	for _, tc := range []struct {
		key                          core.PageKey
		continueID, upNext, trending string
	}{
		{core.PageHome, "home.continue", "home.ondeck", "home.trending"},
		{libPage(2), "tv.inprogress.2", "tv.ondeck@2", "tv.trending@2"},
	} {
		t.Run(string(tc.key), func(t *testing.T) {
			trending := prow(KindTrending, core.PlacementAuto, 0)
			trending.ID = starterRowID(tc.key, KindTrending)
			page := rpage(tc.key, prow(KindContinue, core.PlacementPinned, 1),
				trending, prow(KindUpNext, core.PlacementPinned, 2))
			rows := []core.HomeRow{
				pageServedRow(tc.trending, KindTrending, 12),
				pageServedRow(tc.continueID, KindContinue, 0),
				pageServedRow(tc.upNext, KindUpNext, 1),
			}
			pl := compilePage(page, true, 1, nil)
			hc := hubContext(testNow, core.DeviceTV)
			got := pageVisibleIDs(arrangePage(rows, pl, 1, hc, 8))
			if !slices.Equal(got, []string{tc.upNext, tc.trending}) {
				t.Fatalf("order with empty Continue Watching = %v", got)
			}
			rows[1] = pageServedRow(tc.continueID, KindContinue, 1)
			got = pageVisibleIDs(arrangePage(rows, pl, 1, hc, 8))
			if !slices.Equal(got, []string{tc.continueID, tc.upNext, tc.trending}) {
				t.Fatalf("order with populated Continue Watching = %v", got)
			}
		})
	}
}

func TestPageCuratedViewerKeepsNewSharedRowsHidden(t *testing.T) {
	const curated, automatic = 7, 8
	h := newHarness(t, func(opts *Options) {
		opts.Users = &fakeUsers{users: []core.User{{ID: curated, Username: "kid"}, {ID: automatic, Username: "adult"}}}
	})
	ctx := t.Context()
	fixed, auto := true, false
	page := rpage(core.PageHome, prow(KindContinue, core.PlacementPinned, 1))
	page.Variants = []core.PageVariant{{Viewer: curated, OnlyFixed: &fixed}, {Viewer: automatic, OnlyFixed: &auto}}
	base := mustSavePage(t, h.e, page)
	draft := clonePage(base)
	added := prow(KindTrending, core.PlacementPinned, 2)
	draft.Rows = append(draft.Rows, added)
	impact, err := h.e.PageImpact(ctx, core.PageHome, draft)
	if err != nil || len(impact.NotAddedRowViewers[added.ID]) != 1 || impact.NotAddedRowViewers[added.ID][0].ID != curated ||
		len(impact.SharedRowViewers[added.ID]) != 1 || impact.SharedRowViewers[added.ID][0].ID != automatic {
		t.Fatalf("new shared row impact = %+v, %v", impact, err)
	}
	if _, err := h.e.SavePageVariant(ctx, draft, 0); err != nil {
		t.Fatal(err)
	}
	stale := clonePage(base)
	stale.VariantFor(curated).Rows = []core.RowOverride{{Row: base.Rows[0].ID, Look: &core.RowLook{Style: core.RowStyleWide}}}
	saved, err := h.e.SavePageVariant(ctx, stale, curated)
	if err != nil {
		t.Fatal(err)
	}
	if got := compilePage(saved, true, curated, nil).byRow[added.ID].Mode; got != core.PlacementHide {
		t.Fatalf("curated viewer placement after concurrent save = %q", got)
	}
	v := saved.VariantFor(curated)
	for i := range v.Rows {
		if v.Rows[i].Row == added.ID {
			v.Rows[i].Placement = &core.RowPlacement{Mode: core.PlacementAuto}
		}
	}
	saved, err = h.e.SavePageVariant(ctx, saved, curated)
	if err != nil || compilePage(saved, true, curated, nil).byRow[added.ID].Mode != core.PlacementAuto {
		t.Fatalf("explicitly adding the shared row = %+v, %v", saved, err)
	}
}

func TestVelaColdPageKeepsFallbackForCurrentMinute(t *testing.T) {
	at := testNow.Truncate(time.Minute)
	now := at
	viewer := &core.User{ID: 42}
	generic := &userModel{generic: true, version: 1, builtAt: at}
	personal := &userModel{version: 2, builtAt: at}
	e := &Engine{
		opts:  Options{Now: func() time.Time { return now }, ModelTTL: time.Hour},
		users: map[int64]core.User{}, models: map[int64]*userModel{genericID: generic},
		flights: map[int64]*flight{viewer.ID: {fresh: true}},
	}
	first, _ := e.pageModelFor(viewer, at, "")
	e.models[viewer.ID] = personal
	delete(e.flights, viewer.ID)
	if preview, _ := e.pageModelFor(viewer, at.Add(time.Second), ""); first != generic || preview != first {
		t.Fatal("the first Vela visit and preview selected different models")
	}
	now = at.Add(time.Minute)
	if next, _ := e.pageModelFor(viewer, now, ""); next != personal {
		t.Fatal("the personalized model did not take over in the next minute")
	}
}
