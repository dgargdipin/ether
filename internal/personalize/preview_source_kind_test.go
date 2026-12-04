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
	watchlist := prow(KindWatchlist, core.PlacementAuto, 0)
	watchlist.Source.Params = map[string]string{core.WatchlistSplitParam: "true"}
	shelves := []struct {
		hub  core.Hub
		kind string
	}{
		{core.Hub{ID: "availability.movies", Title: "Newly available movies", Items: []core.Title{movie}}, KindNewlyAvailMovies},
		{core.Hub{ID: "availability.episodes", Title: "Newly available episodes", Items: []core.Title{episode}}, KindNewlyAvailEpisodes},
		{core.Hub{ID: "discovery.rediscover", Title: "Rediscover", Items: []core.Title{movie}}, KindRediscover},
		{core.Hub{ID: "discovery.review.2025", Title: "Your 2025 in Review", Items: []core.Title{movie}}, KindYearReview},
		{core.Hub{ID: "live", Title: "On Now", Items: []core.Title{movie}}, KindLive},
		{core.Hub{ID: "watchlist." + watchlist.ID + ".coming", Title: "Watchlist coming", Items: []core.Title{movie}}, KindWatchlist},
	}
	available := core.Hub{ID: "watchlist." + watchlist.ID + ".available", Title: "Watchlist available", Items: []core.Title{episode}}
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
		p.Length.Rows = 20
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
	for _, as := range []*core.User{nil, viewer} {
		start := preview(page(), as)
		for _, shelf := range shelves {
			original := find(start, shelf.hub.ID)
			if original.Kind != shelf.kind {
				t.Fatalf("%s preview kind = %q, want %q", shelf.hub.ID, original.Kind, shelf.kind)
			}
			p := page()
			row := prow(original.Kind, core.PlacementAuto, 0)
			index := len(p.Rows)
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
				got := find(out, shelf.hub.ID)
				if mode == core.PlacementHide {
					if got.HubID != "" {
						t.Fatalf("%s still visible after Hide", shelf.hub.ID)
					}
				} else if got.RowID != row.ID || got.Mode != mode {
					t.Fatalf("%s after %s: row id %q, mode %q", shelf.hub.ID, mode, got.RowID, got.Mode)
				} else if mode == core.PlacementPinned {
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
					if sibling.hub.ID != shelf.hub.ID && find(out, sibling.hub.ID).HubID == "" {
						t.Fatalf("%s disappeared while changing %s", sibling.hub.ID, shelf.hub.ID)
					}
				}
				if as != nil && mode != core.PlacementAuto {
					if other := find(preview(p, nil), shelf.hub.ID); other.Mode != core.PlacementAuto {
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

func TestContinuePreviewArtwork(t *testing.T) {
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
	rows := []core.HomeRow{{Kind: KindContinue, Items: items}, {Kind: KindUpNext, Items: items}}
	e.applyContinuePreviewArtwork(context.Background(), rows)

	if got := rows[0].Items[0]; got.PosterPath != show.PosterPath || got.BackdropPath != episode.StillPath || got.Key != episode.Key {
		t.Fatalf("Continue Watching episode = %+v", got)
	}
	if got := rows[0].Items[1]; got.PosterPath != movie.PosterPath || got.BackdropPath != movie.BackdropPath {
		t.Fatalf("Continue Watching movie = %+v", got)
	}
	if got := rows[1].Items[0]; got.PosterPath != episode.PosterPath || got.BackdropPath != episode.BackdropPath {
		t.Fatalf("artwork changed elsewhere = %+v", got)
	}
}
