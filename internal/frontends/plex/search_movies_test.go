package plex

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

type movieSearchGUIDs struct {
	lateSearchGUID
	aliases map[core.RatingKey]string
}

func (g *movieSearchGUIDs) CachedMany(_ context.Context, keys []core.RatingKey) map[core.RatingKey]string {
	out := make(map[core.RatingKey]string)
	for _, key := range keys {
		if guid := g.aliases[key]; guid != "" {
			out[key] = guid
		}
	}
	return out
}

func TestPlexMobileSearchReturnsOneMoviePerGUID(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	const (
		query     = "avengers%20age%20of%20ultron"
		title     = "Avengers Age of Ultron" // The fake catalog matches literal substrings.
		movieGUID = "plex://movie/fixture-ultron"
		otherGUID = "plex://movie/fixture-ultron-namesake"
	)
	guids := &movieSearchGUIDs{aliases: make(map[core.RatingKey]string)}
	for i := int64(0); i < 8; i++ {
		item := fightClub
		item.Title = title
		item.IDs = core.IDs{TMDB: 998000 + i}
		item.Key = core.MovieKey(item.IDs.TMDB)
		f.catalog.titles[item.Key] = item
		guid := movieGUID
		if i == 7 {
			guid = otherGUID
		}
		guids.aliases[item.Key] = guid
	}
	f.srv.setPlexGUID(guids)

	for _, client := range []struct{ product, platform string }{
		{"Plex for Android (Mobile)", "Android"},
		{"Plex for iOS", "iOS"},
		{"Plex for Amazon FireTV", "Android"},
	} {
		for _, endpoint := range []string{"/hubs/search", "/hubs/search/voice", "/library/search"} {
			contextParams := "&sectionId=1"
			if endpoint == "/library/search" {
				contextParams = "&contentDirectoryID=1&searchTypes=movies,tv,people"
			}
			for _, params := range []string{
				"",
				"&limit=10&includeCollections=1",
				"&limit=30&includeCollections=1&includeExternalMedia=1" + contextParams,
			} {
				path := endpoint + "?query=" + query + params
				t.Run(client.product+"/"+path, func(t *testing.T) {
					rec := f.get(t, path, "Accept", "application/json", "X-Plex-Product", client.product, "X-Plex-Platform", client.platform)
					if rec.Code != http.StatusOK {
						t.Fatalf("status %d: %s", rec.Code, rec.Body)
					}
					mc := decodeJSON(t, rec)
					matches := map[string][]string{}
					count := func(m any, hub string) {
						md, _ := m.(map[string]any)
						if md["type"] == "movie" {
							guid, _ := md["guid"].(string)
							key, _ := md["ratingKey"].(string)
							matches[guid] = append(matches[guid], hub+":"+key)
							if hub != "movie" && hub != "SearchResult" {
								t.Errorf("movie %q appeared in hub %q", guid, hub)
							}
						}
					}
					if endpoint == "/library/search" {
						rows, _ := mc["SearchResult"].([]any)
						for _, row := range rows {
							count(row.(map[string]any)["Metadata"], "SearchResult")
						}
						if mc["size"] != float64(len(rows)) {
							t.Errorf("size = %v, want %d", mc["size"], len(rows))
						}
					} else {
						hubs, _ := mc["Hub"].([]any)
						for _, row := range hubs {
							hub := row.(map[string]any)
							id, _ := hub["hubIdentifier"].(string)
							rows, _ := hub["Metadata"].([]any)
							for _, md := range rows {
								count(md, id)
							}
							if id == "movie" && hub["size"] != float64(len(rows)) {
								t.Errorf("movie hub size = %v, want %d", hub["size"], len(rows))
							}
						}
					}
					if len(matches) != 2 || len(matches[movieGUID]) != 1 || len(matches[otherGUID]) != 1 {
						t.Fatalf("want one movie per GUID, got %v", matches)
					}
				})
			}
		}
	}
}

func TestHubSearchKeepsHighestScoringMovieAndDirectoryRows(t *testing.T) {
	const guid = "plex://movie/fixture-ultron"
	alias, _ := core.AllocatedKey(core.KindMovie, 1)
	canonical := core.MovieKey(99861).String()
	other := core.MovieKey(100).String()
	hubs := []model.Hub{
		{HubIdentifier: "collection", Size: 2, TotalSize: model.Ptr(2), Directory: []model.Directory{{Title: "Avengers Collection"}},
			Metadata: []model.Metadata{
				{Type: "movie", GUID: guid, RatingKey: canonical, Key: "/library/metadata/" + canonical, Media: []model.Media{{ID: 2}}},
			}},
		{HubIdentifier: "actor", Size: 1, Directory: []model.Directory{{Title: "Actor match"}}},
		{HubIdentifier: "movie", Size: 3, Metadata: []model.Metadata{
			{Type: "movie", GUID: guid, RatingKey: alias.String(), Key: "/library/metadata/" + alias.String(), Score: "1.00000", Media: []model.Media{{ID: 1}}},
			{Type: "movie", GUID: "plex://movie/another", RatingKey: other, Key: "/library/metadata/" + other, Score: "0.80000"},
			{Type: "movie", GUID: guid, RatingKey: canonical, Key: "/library/metadata/" + canonical, Score: "0.60000"},
		}},
	}
	uniqueHubSearchTitles(hubs)
	if hubs[0].Size != 1 || *hubs[0].TotalSize != 1 || len(hubs[0].Metadata) != 0 || len(hubs[0].Directory) != 1 || hubs[1].Size != 1 || len(hubs[1].Directory) != 1 {
		t.Fatalf("collection or actor directory changed: %+v", hubs[:2])
	}
	movies := hubs[2].Metadata
	if hubs[2].Size != 2 || len(movies) != 2 || movies[0].Key != "/library/metadata/"+alias.String() || len(movies[0].Media) != 1 || movies[0].Media[0].ID != 1 || movies[1].RatingKey != other {
		t.Fatalf("wanted the highest-scoring movie at its original position, got %+v", movies)
	}
	if movies[0].Score != "1.00000" {
		t.Fatalf("original rank score changed: %s", movies[0].Score)
	}
}

func TestSearchMovieAiringsKeepTheirOwnKeys(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	const guid = "plex://movie/fixture-ultron"
	now := f.srv.now()
	ch := frontend.LiveTVChannel{ID: "movies"}
	onNow := frontend.LiveTVProgramme{
		ID: "movies-now", ChannelID: ch.ID, Start: now.Add(-time.Hour), End: now.Add(time.Hour),
		Item: frontend.LiveTVItem{MediaType: "movie", GUID: guid, Thumb: "https://example.com/movie.jpg"},
	}
	later := onNow
	later.ID, later.Start, later.End = "movies-later", now.Add(2*time.Hour), now.Add(4*time.Hour)
	req := httptest.NewRequest(http.MethodGet, "/hubs/search?query=ultron", nil)
	hubs := f.srv.liveSearchHubs(req, frontend.LiveSearchResults{
		Programmes: []frontend.LiveTVProgramme{onNow, later}, ProgrammeChannels: []frontend.LiveTVChannel{ch},
	})
	if len(hubs) != 1 || hubs[0].HubIdentifier != "tv.plex.provider.epg" || hubs[0].Size != 2 || len(hubs[0].Metadata) != 2 {
		t.Fatalf("wanted a populated On TV hub with both airings, got %+v", hubs)
	}
	for i, id := range []string{onNow.ID, later.ID} {
		md := hubs[0].Metadata[i]
		if md.GUID != "ether://livetv/"+id || md.Key != liveProviderPath+"/metadata/"+id || md.RatingKey != id {
			t.Fatalf("airing %q lost its identity: %+v", id, md)
		}
	}
	key := core.MovieKey(99861).String()
	movie := model.Metadata{Type: "movie", GUID: guid, Key: "/library/metadata/" + key, RatingKey: key}
	hubs = append(hubs, model.Hub{HubIdentifier: "movie", Size: 1, Metadata: []model.Metadata{movie}})
	uniqueHubSearchTitles(hubs)
	if hubs[0].Size != 2 || hubs[1].Size != 1 || hubs[1].Metadata[0].Key != movie.Key {
		t.Fatalf("expected both airings and the library movie, got %+v", hubs)
	}

	// Even a non-library row carrying the film GUID cannot take the
	// library movie's place, whichever hit ranks first.
	airing := hubs[0].Metadata[0]
	airing.GUID = guid
	for _, rows := range [][]model.SearchResult{
		{{Score: 0.82, Metadata: &airing}, {Score: 0.81, Metadata: &movie}},
		{{Score: 0.82, Metadata: &movie}, {Score: 0.81, Metadata: &airing}},
	} {
		firstKey, secondKey := rows[0].Metadata.Key, rows[1].Metadata.Key
		got := uniqueSearchRows(rows, func(_ int, row *model.SearchResult) wireSearchTitle {
			return wireSearchTitle{metadata: row.Metadata, score: row.Score}
		})
		if len(got) != 2 || got[0].Metadata.Key != firstKey || got[1].Metadata.Key != secondKey {
			t.Fatalf("expected both keys in rank order, got %+v", got)
		}
	}
}

func TestPlexSearchPublishesOneMediaAndDetailKeepsVersions(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	f.srv.setVariants(&listSlotVariants{byKey: map[core.RatingKey][]core.ReleaseVariant{
		fightClub.Key: {
			mkVariant("auto-release", "Auto", "", true, 1080, "h264", "aac", false, 7000),
			mkVariant("alternate-release", "720p", "", false, 720, "h264", "aac", false, 4000),
		},
	}})
	headers := []string{"X-Plex-Product", "Plex for Android (Mobile)", "X-Plex-Platform", "Android"}
	for _, path := range []string{"/library/search", "/hubs/search", "/hubs/search/voice", "/search"} {
		rec := f.get(t, path+"?query=fjord", headers...)
		if n := strings.Count(rec.Body.String(), "<Media "); rec.Code != http.StatusOK || n != 1 {
			t.Errorf("%s: status %d, Media count %d, want 1\n%s", path, rec.Code, n, rec.Body)
		}
	}
	rec := f.get(t, "/library/metadata/"+fightClub.Key.String(), headers...)
	if n := strings.Count(rec.Body.String(), "<Media "); rec.Code != http.StatusOK || n != 2 {
		t.Fatalf("detail: status %d, Media count %d, want 2\n%s", rec.Code, n, rec.Body)
	}
}
