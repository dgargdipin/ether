package personalize

import (
	"context"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// Owner previews round-trip an automatic hub through the same stored placement
// rules as the apps, with viewer overrides isolated from Everyone.
func TestPreviewNamesEtherRowsBySource(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, nil)
	viewer := &core.User{ID: 2, Username: "mia"}
	h.users.users = []core.User{*viewer}
	movie := core.Title{Key: core.MovieKey(77901), Title: "Movie", Type: core.TypeMovie}
	episode := core.Title{Key: core.EpisodeKey(77902, 1, 1), Title: "Episode", Type: core.TypeEpisode}
	// Give these independent sources distinct titles. This tests placement,
	// while the composed dedupe test covers intentionally shared titles.
	rediscover := core.Title{Key: core.MovieKey(77903), Type: core.TypeMovie}
	review := core.Title{Key: core.MovieKey(77904), Type: core.TypeMovie}
	channel := core.Title{Key: core.LocalKey(77905), Type: "live"}
	coming := core.Title{Key: core.MovieKey(77906), Type: core.TypeMovie}
	saved := core.Title{Key: core.ShowKey(77907), Type: core.TypeShow}
	watchlist := prow(KindWatchlist, core.PlacementAuto, 0)
	watchlist.Source.Params = map[string]string{core.WatchlistSplitParam: "true"}
	shelves := []struct {
		hub  core.Hub
		kind string
	}{
		{core.Hub{ID: "availability.movies", Title: "Newly available movies", Items: []core.Title{movie}}, KindNewlyAvailMovies},
		{core.Hub{ID: "availability.episodes", Title: "Newly available episodes", Items: []core.Title{episode}}, KindNewlyAvailEpisodes},
		{core.Hub{ID: "discovery.rediscover", Title: "Rediscover", Items: []core.Title{rediscover}}, KindRediscover},
		{core.Hub{ID: "discovery.review.2025", Title: "Your 2025 in Review", Items: []core.Title{review}}, KindYearReview},
		{core.Hub{ID: "live", Title: "On Now", Items: []core.Title{channel}}, KindLive},
		{core.Hub{ID: "watchlist." + watchlist.ID + ".coming", Title: "Watchlist coming", Items: []core.Title{coming}}, KindWatchlist},
	}
	available := core.Hub{ID: "watchlist." + watchlist.ID + ".available", Title: "Watchlist available", Items: []core.Title{saved}}
	includeAvailable := true
	h.e.SetExtraHomeRows(func(context.Context, *core.User, core.HubContext, string, int) []core.Hub {
		var hubs []core.Hub
		if includeAvailable {
			hubs = append(hubs, available)
		}
		for _, shelf := range shelves {
			hubs = append(hubs, shelf.hub)
		}
		return hubs
	})
	page := func() core.RowPage {
		p := rpage(core.PageHome, watchlist)
		for _, shelf := range shelves[:len(shelves)-1] {
			p.Rows = append(p.Rows, prow(shelf.kind, core.PlacementAuto, 0))
		}

		return p
	}
	preview := func(p core.RowPage, as *core.User) []core.HomeRow {
		t.Helper()
		got, err := h.e.PreviewPage(ctx, as, core.PageHome, core.PagePreviewRequest{Page: &p})
		if err != nil {
			t.Fatal(err)
		}
		return got.Rows
	}
	find := func(rows []core.HomeRow, hubID string) core.HomeRow {
		i := slices.IndexFunc(rows, func(r core.HomeRow) bool { return r.HubID == hubID })
		if i >= 0 {
			return rows[i]
		}
		return core.HomeRow{}
	}
	findShelf := func(rows []core.HomeRow, hubID, kind string, as *core.User) core.HomeRow {
		if as == nil {
			for _, row := range rows {
				if row.Kind == kind && row.EmptyReason == "personal" {
					if !row.Ghost || len(row.Items) != 0 {
						t.Fatalf("Everyone preview leaked personal content: %+v", row)
					}
					return row
				}
			}
		}
		return find(rows, hubID)
	}
	for _, as := range []*core.User{nil, viewer} {
		start := preview(page(), as)
		for _, shelf := range shelves {
			original := findShelf(start, shelf.hub.ID, shelf.kind, as)
			if original.Kind != shelf.kind {
				t.Fatalf("%s preview kind = %q, want %q", shelf.hub.ID, original.Kind, shelf.kind)
			}
			p := page()
			index := slices.IndexFunc(p.Rows, func(r core.Row) bool { return r.Source.Kind == original.Kind })
			row := p.Rows[index]
			if original.RowID == watchlist.ID {
				row, index = watchlist, 0
			}
			for _, mode := range []string{core.PlacementPinned, core.PlacementAuto, core.PlacementHide} {
				placement := core.RowPlacement{Mode: mode, Audience: core.Audience{Mode: core.AudienceEveryone}}
				if mode == core.PlacementPinned {
					placement.Position = 1
				}
				effective := row
				if as == nil {
					if mode == core.PlacementHide {
						continue
					}
					effective.Placement = placement
				} else {
					p.Variants = nil
					viewerOverride(&p, as.ID, row.ID, mode, placement.Position)
				}
				if index == len(p.Rows) {
					p.Rows = append(p.Rows, effective)
				} else {
					p.Rows[index] = effective
				}
				out := preview(p, as)
				got := findShelf(out, shelf.hub.ID, shelf.kind, as)
				if mode == core.PlacementHide {
					if got.HubID != "" {
						t.Fatalf("%s still visible after Hide", shelf.hub.ID)
					}
				} else if got.RowID != row.ID || got.Mode != mode {
					t.Fatalf("%s after %s: row id %q, mode %q", shelf.hub.ID, mode, got.RowID, got.Mode)
				} else if mode == core.PlacementPinned && !got.Ghost {
					want := 1
					if shelf.kind == KindWatchlist {
						want = 2
						includeAvailable = false
						if solo := find(preview(p, as), shelf.hub.ID); solo.Slot != 1 {
							t.Fatalf("unpaired coming shelf pinned at %d, want 1", solo.Slot)
						}
						includeAvailable = true
					}
					if got.Slot != want {
						t.Fatalf("%s pinned at %d, want %d", shelf.hub.ID, got.Slot, want)
					}
				}
				for _, sibling := range shelves {
					if sibling.hub.ID != shelf.hub.ID && findShelf(out, sibling.hub.ID, sibling.kind, as).HubID == "" {
						t.Fatalf("%s disappeared while changing %s", sibling.hub.ID, shelf.hub.ID)
					}
				}
				if as != nil && mode != core.PlacementAuto {
					if other := findShelf(preview(p, nil), shelf.hub.ID, shelf.kind, nil); other.Mode != core.PlacementAuto {
						t.Fatalf("Everyone's %s changed to %q", shelf.hub.ID, other.Mode)
					}
				}
			}
		}
	}
}

func TestPreviewSourceKindKeepsParamSources(t *testing.T) {
	h := newHarness(t, nil)
	for _, tc := range []struct{ hub, kind, want string }{
		{"watchlist.saved", "watchlist.saved", KindWatchlist},
		{"home.collection.42", KindCollectionPrefix + "42", KindCollectionPrefix + "42"},
		{"home.top10", KindTop10, KindTop10},
	} {
		if got := h.e.previewSourceKind(tc.hub, tc.kind); got != tc.want {
			t.Errorf("previewSourceKind(%q, %q) = %q, want %q", tc.hub, tc.kind, got, tc.want)
		}
	}
}

func TestEpisodePreviewArtwork(t *testing.T) {
	show := core.Title{Key: core.ShowKey(101), PosterPath: "/show.jpg"}
	episode := core.Title{
		Key: core.EpisodeKey(101, 1, 1), Type: core.TypeEpisode,
		PosterPath: "/still.jpg", StillPath: "/still.jpg", BackdropPath: "/backdrop.jpg",
	}
	movie := core.Title{Key: core.MovieKey(101), Type: core.TypeMovie, PosterPath: "/movie.jpg", BackdropPath: "/movie-wide.jpg"}
	items := []core.Title{episode, movie}
	e := Engine{catalog: &fakeCatalog{
		titles: map[core.RatingKey]core.Title{show.Key: show}, calls: map[string]int{},
	}}
	rows := []core.HomeRow{
		{Kind: KindContinue, Items: items},
		{Kind: KindUpNext, Items: items},
		{Kind: KindNewlyAvailEpisodes, Items: items},
		{Kind: KindNewlyAvailEpisodes, Items: items, Present: core.RowPresentation{Card: "landscape"}},
	}
	e.applyEpisodePreviewArtwork(context.Background(), rows)

	if got := rows[0].Items[0]; got.PosterPath != show.PosterPath || got.BackdropPath != episode.StillPath || got.Key != episode.Key {
		t.Fatalf("Continue Watching episode = %+v", got)
	}
	if got := rows[0].Items[1]; got.PosterPath != movie.PosterPath || got.BackdropPath != movie.BackdropPath {
		t.Fatalf("Continue Watching movie = %+v", got)
	}
	if got := rows[2].Items[0]; got.PosterPath != show.PosterPath || got.StillPath != episode.StillPath || got.Key != episode.Key {
		t.Fatalf("portrait episode = %+v", got)
	}
	for _, i := range []int{1, 3} {
		if got := rows[i].Items[0]; got.PosterPath != episode.PosterPath || got.BackdropPath != episode.BackdropPath {
			t.Fatalf("landscape artwork changed = %+v", got)
		}
	}
	if items[0].PosterPath != episode.PosterPath {
		t.Fatalf("mutated original artwork: %+v", items[0])
	}
}

func TestTVPageOffersWatchlistAndNewlyAvailableEpisodes(t *testing.T) {
	h := newHarness(t, func(o *Options) {
		o.PageLibraries = func(context.Context) []core.PageLibrary {
			return []core.PageLibrary{{ID: 1, MediaType: core.TypeMovie}, {ID: 2, MediaType: core.TypeShow}}
		}
	})
	for _, id := range []core.LibraryID{1, 2} {
		key := core.LibraryPage(id, "recommended")
		sources, err := h.e.PageSources(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		for _, kind := range []string{KindWatchlist, KindNewlyAvailEpisodes} {
			offered := slices.ContainsFunc(sources.Sources, func(source core.PageSource) bool {
				return source.Kind == kind && source.Available
			})
			if offered != (id == 2) {
				t.Errorf("%s offered on %s = %t", kind, key, offered)
			}
			_, err := h.e.NormalizePage(t.Context(), rpage(key, prow(kind, core.PlacementPinned, 1)))
			if (err == nil) != (id == 2) {
				t.Errorf("%s validation on %s = %v", kind, key, err)
			}
		}
	}
}
