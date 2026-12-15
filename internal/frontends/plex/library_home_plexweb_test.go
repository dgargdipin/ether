package plex

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/braedonsaunders/ether/internal/personalize"
)

type libraryHomeCatalog struct {
	*fakeCatalog
	shows []core.Title
}

func (c libraryHomeCatalog) List(_ context.Context, name string, typ core.MediaType, limit int) ([]core.Title, error) {
	if typ != core.TypeShow {
		return nil, nil
	}
	var out []core.Title
	switch name {
	case "trending_day", "trending_week":
		out = append(out, c.shows...)
	case "airing_today", "on_the_air", "popular", "top_rated":
		out = append(out, c.shows...)
	default:
		return nil, nil
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

type gatedOwnerCollections struct {
	mu   sync.Mutex
	rows map[string]core.CollectionRow
	gate chan struct{}
}

func (g *gatedOwnerCollections) LayoutRow(ctx context.Context, _ *core.User, _ core.HubContext, id string) (*core.CollectionRow, error) {
	g.mu.Lock()
	gate := g.gate
	row, ok := g.rows[id]
	g.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		g.mu.Lock()
		row, ok = g.rows[id]
		g.mu.Unlock()
	}
	if !ok {
		return nil, core.ErrNotFound
	}
	cp := row
	return &cp, nil
}

// Regression test for #1304: a curated library Home Screen ("Ether TV Shows ·
// Recommendations" with SkipHome=false and >12 rows, including Top 10 Today,
// Trending This Week, Airing Today, New Series, plugin streaming rows with
// slashes/query params, and Recently Added) must render all rows on Plex Web
// and Plex for Windows, survive VirtualHubScroller mount refetches of every
// hub key (even when emittedHubs is cold), and preserve Apple TV/iOS pinned
// Home scoping.
func TestPlexWebAndWindowsCuratedLibraryHomeScreenRows(t *testing.T) {
	ctx := context.Background()
	var engine *personalize.Engine
	f := newFixture(func(d *testServerDeps) {
		d.HomeCache = &testHomeCache{
			Revision: func(context.Context, *core.User) (frontend.HomeRevision, error) {
				return frontend.HomeRevision{Viewer: "owner"}, nil
			},
			Layout: func() uint64 { return engine.LayoutVersion() },
		}
	})
	defer f.srv.Close()

	makeShows := func(base int64, prefix string, n int) []core.Title {
		out := make([]core.Title, 0, n)
		for i := 0; i < n; i++ {
			sh := breakingBad
			sh.Key = core.ShowKey(base + int64(i))
			sh.Title = fmt.Sprintf("%s %d", prefix, i+1)
			sh.Genres = []string{"Drama"}
			sh.Rating = 8.4
			sh.VoteCount = 4000
			sh.Popularity = float64(200 - i)
			sh.Released = fixedNow.AddDate(0, 0, -(i + 1))
			sh.AddedAt = fixedNow.Add(-time.Duration(i+1) * time.Hour)
			f.catalog.titles[sh.Key] = sh
			out = append(out, sh)
		}
		return out
	}

	chartShows := makeShows(51000, "Chart Show", 20)
	newSeriesShows := makeShows(52000, "New Series Show", 16)
	netflixID := core.PluginListRowID("plugin:streaming/netflix", map[string]string{"genre": "Drama"})
	netflixShows := makeShows(53000, "Netflix Drama", 18)
	primeID := core.PluginListRowID("plugin:streaming/prime", nil)
	primeShows := makeShows(54000, "Prime Show", 18)

	registerColl := func(key core.RatingKey, title string, items []core.Title) {
		f.cols.cols[key] = core.Collection{Key: key, Title: title, Type: core.TypeShow, ChildCount: len(items)}
		f.cols.items[key] = items
	}
	registerColl(core.CollectionKey(901), "New Series", newSeriesShows)

	cols := &gatedOwnerCollections{
		rows: map[string]core.CollectionRow{
			"new-series": {
				CollectionID: "new-series",
				Hub: core.Hub{
					ID: "collection.new-series", Title: "New Series", Type: core.TypeShow,
					Style: "shelf", Promoted: true, More: true, Context: "hub.home.collection",
					Key: core.CollectionKey(901), Items: newSeriesShows,
				},
			},
			netflixID: {
				CollectionID: netflixID,
				Hub: core.Hub{
					ID: netflixID, Title: "Latest Netflix Shows", Type: core.TypeShow,
					Style: "shelf", Promoted: true, More: true, Context: "hub.home.collection",
					Items: netflixShows,
				},
			},
			primeID: {
				CollectionID: primeID,
				Hub: core.Hub{
					ID: primeID, Title: "Latest Amazon Prime Shows", Type: core.TypeShow,
					Style: "shelf", Promoted: true, More: true, Context: "hub.home.collection",
					Items: primeShows,
				},
			},
		},
	}

	for idx := 1; idx <= 7; idx++ {
		cid := fmt.Sprintf("curated-%d", idx)
		items := makeShows(int64(55000+idx*100), fmt.Sprintf("Curated Shelf %d", idx), 15)
		registerColl(core.CollectionKey(int64(910+idx)), fmt.Sprintf("Curated Shelf %d", idx), items)
		cols.rows[cid] = core.CollectionRow{
			CollectionID: cid,
			Hub: core.Hub{
				ID: "collection." + cid, Title: fmt.Sprintf("Curated Shelf %d", idx), Type: core.TypeShow,
				Style: "shelf", Promoted: true, More: true, Context: "hub.home.collection",
				Key: core.CollectionKey(int64(910 + idx)), Items: items,
			},
		}
	}

	var err error
	engine, err = personalize.New(personalize.Options{
		DB:            discoveryDB(t),
		Catalog:       libraryHomeCatalog{fakeCatalog: f.catalog, shows: chartShows},
		State:         f.srv.state(),
		Collections:   cols,
		OwnerRowsWait: 20 * time.Millisecond,
		RefreshEvery:  -1,
		FlushEvery:    time.Hour,
		MinRowItems:   -1,
		Now:           func() time.Time { return fixedNow },
		ServerName:    func() string { return "Ether" },
		PageLibraries: func(context.Context) []core.PageLibrary {
			return []core.PageLibrary{
				{ID: 1, Name: "Movies", MediaType: core.TypeMovie, Caps: []string{core.CapCatalogue, core.CapCharts}},
				{ID: 2, Name: "TV Shows", MediaType: core.TypeShow, Caps: []string{core.CapCatalogue, core.CapCharts}},
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(engine.Close)
	f.srv.setRecommender(engine)
	if err := engine.Rebuild(ctx, &ownerUser); err != nil {
		t.Fatal(err)
	}

	pinnedRow := func(pos int, name string, src core.RowSource, libs ...core.LibraryID) core.Row {
		r := core.Row{
			Name:      name,
			Source:    src,
			Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: pos},
		}
		if len(libs) > 0 {
			r.Scope.Libraries = libs
		}
		return r
	}

	// Home also shows overlapping rows so SkipHome=false on the TV library page is exercised,
	// plus a Home-scoped plugin row for Apple TV / iOS pinned Home.
	homeRows := []core.Row{
		pinnedRow(1, "Top 10 on Ether Today", core.RowSource{Kind: personalize.KindTop10Today}, 2),
		pinnedRow(2, "Trending This Week", core.RowSource{Kind: personalize.KindTrending, Params: map[string]string{"window": "week"}}, 2),
		pinnedRow(3, "Latest Netflix Shows", core.RowSource{Kind: "plugin:streaming/netflix", Params: map[string]string{"genre": "Drama"}}, 2),
	}
	if _, err := engine.SavePage(ctx, core.RowPage{Key: core.PageHome, Rows: homeRows}); err != nil {
		t.Fatal(err)
	}

	tvRows := []core.Row{
		pinnedRow(1, "Top 10 on Ether Today", core.RowSource{Kind: personalize.KindTop10Today}),
		pinnedRow(2, "Trending This Week", core.RowSource{Kind: personalize.KindTrending, Params: map[string]string{"window": "week"}}),
		pinnedRow(3, "Airing Today", core.RowSource{Kind: personalize.KindAiringToday, Params: map[string]string{"window": "day"}}),
		pinnedRow(4, "New Series", core.RowSource{Kind: personalize.SourceCollection, Params: map[string]string{"collection": "new-series"}}),
		pinnedRow(5, "Latest Netflix Shows", core.RowSource{Kind: "plugin:streaming/netflix", Params: map[string]string{"genre": "Drama"}}),
		pinnedRow(6, "Latest Amazon Prime Shows", core.RowSource{Kind: "plugin:streaming/prime"}),
	}
	pos := 7
	for idx := 1; idx <= 7; idx++ {
		cid := fmt.Sprintf("curated-%d", idx)
		tvRows = append(tvRows, pinnedRow(pos, fmt.Sprintf("Curated Shelf %d", idx), core.RowSource{
			Kind:   personalize.SourceCollection,
			Params: map[string]string{"collection": cid},
		}))
		pos++
	}
	tvRows = append(tvRows, pinnedRow(pos, "", core.RowSource{Kind: personalize.KindRecentlyAdded}))

	curTV, _ := engine.Page(ctx, core.LibraryPage(2, "recommended"))
	skipHome := false
	if _, err := engine.SavePage(ctx, core.RowPage{
		Key:      core.LibraryPage(2, "recommended"),
		Revision: curTV.Revision,
		SkipHome: &skipHome,
		Rows:     tvRows,
	}); err != nil {
		t.Fatal(err)
	}

	wantTitles := []string{
		"Top 10 on Ether Today",
		"Trending This Week",
		"Airing Today",
		"New Series",
		"Latest Netflix Shows",
		"Latest Amazon Prime Shows",
		"Curated Shelf 1",
		"Curated Shelf 2",
		"Curated Shelf 3",
		"Curated Shelf 4",
		"Curated Shelf 5",
		"Curated Shelf 6",
		"Curated Shelf 7",
		"Recently Added in TV Shows",
	}

	// Gate the initial owner-rows load to prove HomeCache retires the pre-ownerRows
	// response as soon as async fetchOwnerRows completes (LayoutVersion includes ownerVer).
	gate := make(chan struct{})
	cols.mu.Lock()
	cols.gate = gate
	cols.mu.Unlock()

	webHeaders := []string{"Accept", "application/json", "X-Plex-Token", ownerToken, "X-Plex-Product", "Plex Web", "X-Plex-Platform", "Chrome"}
	winHeaders := []string{"Accept", "application/json", "X-Plex-Token", ownerToken, "X-Plex-Product", "Plex for Windows", "X-Plex-Platform", "Windows"}

	// Trigger initial cold load while gated (primes HomeCache before ownerRows lands).
	_ = f.get(t, "/hubs/promoted?contentDirectoryID=2&includeMeta=1&count=12", webHeaders...)
	verBefore := engine.LayoutVersion()
	close(gate)

	// Wait for background fetchOwnerRows to bump LayoutVersion without wall-clock assertions.
	for i := 0; i < 500 && engine.LayoutVersion() == verBefore; i++ {
		time.Sleep(2 * time.Millisecond)
	}
	if engine.LayoutVersion() == verBefore {
		t.Fatal("LayoutVersion did not advance when async fetchOwnerRows completed")
	}

	readHubs := func(t *testing.T, path string, hdrs []string) []model.Hub {
		t.Helper()
		rec := f.get(t, path, hdrs...)
		var body struct {
			MediaContainer model.MediaContainer `json:"MediaContainer"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); rec.Code != 200 || err != nil {
			t.Fatalf("%s: status %d err %v body %s", path, rec.Code, err, rec.Body.String())
		}
		return body.MediaContainer.Hub
	}

	verifyHubItemsMount := func(t *testing.T, hubs []model.Hub, hdrs []string, clearEmitted bool) {
		t.Helper()
		if clearEmitted {
			f.srv.emittedHubMu.Lock()
			clear(f.srv.emittedHubs)
			f.srv.emittedHubMu.Unlock()
		}
		for _, h := range hubs {
			if h.Key == "" {
				t.Fatalf("hub %q (%s) missing Key", h.Title, h.HubIdentifier)
			}
			pageHdrs := append(slices.Clone(hdrs), "X-Plex-Container-Start", "12", "X-Plex-Container-Size", "24")
			rec := f.get(t, h.Key, pageHdrs...)
			var page struct {
				MediaContainer struct {
					TotalSize int              `json:"totalSize"`
					Size      int              `json:"size"`
					Metadata  []model.Metadata `json:"Metadata"`
				} `json:"MediaContainer"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &page); rec.Code != 200 || err != nil {
				t.Fatalf("mount refetch %s (%s): status %d err %v", h.Title, h.Key, rec.Code, err)
			}
			if page.MediaContainer.TotalSize <= 0 {
				t.Fatalf("mount refetch %s (%s, clearEmitted=%v) returned totalSize=%d; VirtualHubScroller would unmount row",
					h.Title, h.Key, clearEmitted, page.MediaContainer.TotalSize)
			}
		}
	}

	for _, client := range []struct {
		name string
		hdrs []string
	}{
		{"Plex Web", webHeaders},
		{"Plex for Windows", winHeaders},
	} {
		t.Run(client.name, func(t *testing.T) {
			for _, endpoint := range []string{
				"/hubs/sections/2?includeMeta=1&count=12",
				"/hubs/promoted?contentDirectoryID=2&includeMeta=1&count=12",
			} {
				hubs := readHubs(t, endpoint, client.hdrs)
				var got []string
				for _, h := range hubs {
					if len(h.Metadata) == 0 {
						t.Fatalf("%s %s: row %q has 0 items", client.name, endpoint, h.Title)
					}
					got = append(got, h.Title)
				}
				if !slices.Equal(got, wantTitles) {
					t.Fatalf("%s %s:\ngot  %q\nwant %q", client.name, endpoint, got, wantTitles)
				}
				verifyHubItemsMount(t, hubs, client.hdrs, false)
				verifyHubItemsMount(t, hubs, client.hdrs, true)
			}
		})
	}

	// Apple TV pinned single-directory Home must still render the Home page (3 rows)
	// and resolve the Home-scoped encoded plugin hub key even when emittedHubs is cold.
	appleTVHeaders := []string{"Accept", "application/json", "X-Plex-Token", ownerToken, "X-Plex-Product", "Plex for Apple TV", "X-Plex-Platform", "tvOS"}
	appleHubs := readHubs(t, "/hubs/promoted?contentDirectoryID=2&pinnedContentDirectoryID=2&excludeContinueWatching=1&includeMeta=1&count=12", appleTVHeaders)
	var appleTitles []string
	var scopedPluginHub *model.Hub
	for i := range appleHubs {
		appleTitles = append(appleTitles, appleHubs[i].Title)
		if appleHubs[i].Title == "Latest Netflix Shows" {
			scopedPluginHub = &appleHubs[i]
		}
	}
	wantApple := []string{"Top 10 on Ether Today", "Trending This Week", "Latest Netflix Shows"}
	if !slices.Equal(appleTitles, wantApple) {
		t.Fatalf("Apple TV pinned Home rows = %q, want %q", appleTitles, wantApple)
	}
	if scopedPluginHub == nil {
		t.Fatalf("Apple TV pinned Home missing scoped plugin hub: %+v", appleHubs)
	}
	verifyHubItemsMount(t, []model.Hub{*scopedPluginHub}, appleTVHeaders, true)

	// Direct percent-encoded plugin hub identifiers (%2F, %3F, %40) must also
	// route through /hubs/items/* and unescape cleanly instead of returning totalSize=0.
	verifyHubItemsMount(t, []model.Hub{
		{Title: "Encoded Plugin Section Hub", HubIdentifier: netflixID, Key: "/hubs/items/plugin:streaming%2Fnetflix%3Fgenre=Drama?sectionID=2"},
		{Title: "Encoded Plugin Scoped Hub", HubIdentifier: netflixID + "@2", Key: "/hubs/items/plugin:streaming%2Fnetflix%3Fgenre=Drama%402"},
	}, webHeaders, true)
}
