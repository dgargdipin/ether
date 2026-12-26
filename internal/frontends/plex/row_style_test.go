package plex

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// A page row's Look reaches the Plex hubs: Hero rows go out as style=hero
// (a shelf while no title has hero art), Wide is a landscape shelf, watched
// titles leave a Hide watched row, and plugin surface rows are skipped.
func TestOwnerRowStyleAndHideWatchedReachPlexHubs(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	f.srv.setRecommender(presentLayout{
		fakeRecommender: &fakeRecommender{},
		order:           []string{"row.lead", "surface:sports:sports.tonight", "row.hero", "row.cold", "row.wide", "row.collections"},
		present: map[string]core.RowPresentation{
			"row.lead":                      {RowID: "rlead0001", Layout: core.RowStyleStandard, HideWatched: true},
			"surface:sports:sports.tonight": {RowID: "rsurf0001", Surface: &core.RowSurface{Plugin: "sports", Surface: "sports.tonight"}},
			"row.hero":                      {RowID: "rhero0001", Layout: core.RowStyleHero},
			"row.cold":                      {RowID: "rcold0001", Layout: core.RowStyleHero},
			"row.wide":                      {RowID: "rwide0001", Layout: core.RowStyleWide},
			"row.collections":               {Layout: core.RowStyleHero},
		},
	})

	art := func(key string) model.Metadata {
		return model.Metadata{RatingKey: key, Type: "movie", Title: key, Thumb: "/t/" + key, Art: "/a/" + key}
	}
	watched := art("1")
	watched.ViewCount = 1
	cold := model.Metadata{RatingKey: "5", Type: "movie", Title: "5", Thumb: "/t/5"}
	rows := []model.Hub{
		{HubIdentifier: "row.collections", Style: "shelf", Type: "collection", Size: 1,
			Directory: []model.Directory{{Type: "collection", Thumb: "/collection/poster", Art: "/collection/backdrop"}}},
		{HubIdentifier: "row.wide", Style: "shelf", Type: "movie", Size: 1, Metadata: []model.Metadata{art("6")}},
		{HubIdentifier: "row.cold", Style: "shelf", Size: 1, Metadata: []model.Metadata{cold}},
		{HubIdentifier: "row.hero", Style: "shelf", Size: 2, HubKey: "/library/metadata/5,3?etherShelf=receipt", Metadata: []model.Metadata{cold,
			{RatingKey: "3", Type: "episode", Image: []model.Image{{Type: "coverArt", URL: "/a/3"}}, GrandparentThumb: "/show/poster"},
		}},
		{HubIdentifier: "row.lead", Style: "shelf", Size: 2, Metadata: []model.Metadata{watched, art("2")}},
	}
	got := heroReadyHomeHubs(stableHomeHubs(&Request{Product: "Plex for Apple TV", Platform: "tvOS"}, f.srv.finalizeHomeRows(context.Background(), &Request{User: &ownerUser}, core.HubContext{Now: fixedNow}, "home", rows)))
	byID := map[string]model.Hub{}
	order := []string{}
	for _, h := range got {
		byID[h.HubIdentifier] = h
		order = append(order, h.HubIdentifier)
	}
	if len(order) != 5 || order[0] != "row.lead" || order[1] != "row.hero" {
		t.Fatalf("order = %v", order)
	}
	if lead := byID["row.lead"]; lead.Style != "shelf" || len(lead.Metadata) != 1 || lead.Metadata[0].RatingKey != "2" || lead.Size != 1 {
		t.Fatalf("Hide watched lead = %+v", lead)
	}
	if h := byID["row.hero"]; h.Style != "hero" || h.Size != 1 || h.HubKey != "/library/metadata/3?etherShelf=receipt" ||
		h.Metadata[0].Art != "/a/3" || h.Metadata[0].Thumb != "/show/poster" {
		t.Fatalf("owner Hero row = %+v", h)
	}
	if h := byID["row.cold"]; h.Style != "shelf" || len(h.Metadata) != 1 {
		t.Fatalf("artless owner Hero row should fall back to a shelf: %+v", h)
	}
	if h := byID["row.wide"]; h.Style != "shelf" || h.Metadata[0].Thumb != "/a/6" || h.Meta == nil || h.Meta.DisplayImage[0].ImageType != "coverArt" ||
		imageURL(h.Metadata[0], "coverArt") != "/a/6" {
		t.Fatalf("Wide row should be a landscape shelf: %+v", h)
	}
	if h := byID["row.collections"]; h.Style != "hero" || len(h.Directory) != 1 {
		t.Fatalf("a collection row with poster and backdrop should keep Hero: %+v", h)
	}
}

func TestOwnerRowStyleGoldens(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	hero := core.Hub{ID: "row.hero", Title: "Hero films", Type: core.TypeMovie, Items: []core.Title{alien, fightClub}, Promoted: true}
	wide := core.Hub{ID: "row.wide", Title: "Wide films", Type: core.TypeMovie, Items: []core.Title{fightClub}, Promoted: true}
	f.srv.setRecommender(presentLayout{
		fakeRecommender: &fakeRecommender{home: []core.Hub{hero, wide}, section: map[core.MediaType][]core.Hub{core.TypeMovie: {hero, wide}}},
		order:           []string{wide.ID, hero.ID},
		stamp:           "owner-layout",
		present: map[string]core.RowPresentation{
			hero.ID: {Layout: core.RowStyleHero},
			wide.ID: {Layout: core.RowStyleWide},
		},
	})
	// The rows carry the colours of titles a client has focused.
	f.loadBackdrops(t, fightClub.Key)
	for _, format := range []string{"application/json", "application/xml"} {
		t.Run(format, func(t *testing.T) {
			rec := f.getWarm(t, "/hubs?excludeContinueWatching=1", "Accept", format, "X-Plex-Product", "Plex for Apple TV")
			checkGolden(t, "hubs_owner_row_styles", rec)
		})
	}
	for _, path := range []string{
		"/hubs/sections/1",
		"/hubs/promoted?contentDirectoryID=1&pinnedContentDirectoryID=1,2&excludeContinueWatching=1",
		"/hubs?contentDirectoryID=1,2&pinnedContentDirectoryID=1,2&excludeContinueWatching=1",
	} {
		t.Run(path, func(t *testing.T) {
			rec := f.getWarm(t, path, "Accept", "application/json", "X-Plex-Product", "Plex for Apple TV")
			var wire struct{ MediaContainer model.MediaContainer }
			if err := json.Unmarshal(rec.Body.Bytes(), &wire); err != nil {
				t.Fatal(err)
			}
			hubs := wire.MediaContainer.Hub
			if len(hubs) != 2 || !strings.HasPrefix(hubs[0].HubIdentifier, wide.ID) ||
				hubs[0].Meta == nil || hubs[0].Meta.DisplayImage[0].ImageType != "coverArt" ||
				!strings.HasPrefix(hubs[1].HubIdentifier, hero.ID) || hubs[1].Style != "hero" || hubs[1].Size != 1 {
				t.Fatalf("unexpected rows: %+v", hubs)
			}
			if detail := f.get(t, hubs[1].HubKey, "Accept", "application/json", "X-Plex-Product", "Plex for Apple TV"); detail.Code != 200 {
				t.Fatalf("filtered hubKey: %d %s", detail.Code, detail.Body.String())
			}
			refresh := f.get(t, hubs[0].HubKey, "Accept", "application/json", "X-Plex-Product", "Plex for Apple TV")
			if refresh.Code != 200 || !strings.Contains(refresh.Body.String(), `"imageType":"coverArt"`) {
				t.Fatalf("Wide hubKey refresh: %d %s", refresh.Code, refresh.Body.String())
			}
		})
	}
}
