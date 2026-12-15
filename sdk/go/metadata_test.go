package etherplugin

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestMetadataSourceRoutes(t *testing.T) {
	man := Manifest{
		ID:      "community.example.anidb",
		Name:    "AniDB Archive",
		Version: "1.0.0",
		Ether: &EtherManifestBlock{
			Protocol:     1,
			Kind:         KindExtension,
			Summary:      "Full anime metadata source for Details from",
			Runtime:      RuntimeDecl{Kind: "remote"},
			Capabilities: []Capability{CapMetadata},
			Contributes: &Contributes{
				Metadata: &MetadataMeta{
					Source:        true,
					Types:         []string{"show", "movie"},
					EpisodeOrders: []string{"aired", "absolute"},
					People:        true,
					Images:        true,
					Search:        true,
					Lists:         true,
				},
			},
		},
	}

	p := New(Definition{
		Manifest: man,
		Routes: Routes{
			MetadataResolve: func(_ *Context, req MetadataResolveRequest) (MetadataResolveResponse, error) {
				return MetadataResolveResponse{
					Title: &MetadataTitle{ID: req.ID, Type: req.Type, Title: req.Title},
				}, nil
			},
			MetadataLookup: func(_ *Context, req MetadataLookupRequest) (MetadataLookupResponse, error) {
				return MetadataLookupResponse{
					Title: &MetadataTitle{
						ID:             req.ID,
						Type:           req.Type,
						Title:          "Lain",
						RuntimeMinutes: 24,
					},
				}, nil
			},
			MetadataFind: func(_ *Context, req MetadataFindRequest) (MetadataFindResponse, error) {
				return MetadataFindResponse{
					Refs: []MetadataProviderRef{{
						Source: "plugin:community.example.anidb",
						ID:     "imdb:" + req.IDs.IMDB,
						Type:   req.Type,
					}},
				}, nil
			},
			MetadataSearch: func(_ *Context, req MetadataSearchRequest) (MetadataSearchResponse, error) {
				return MetadataSearchResponse{
					Hits: []MetadataHit{{
						Ref:   MetadataProviderRef{Source: "plugin:community.example.anidb", ID: "a99", Type: req.Type},
						Title: req.Title,
						Year:  1998,
					}},
				}, nil
			},
			MetadataSeasons: func(_ *Context, req MetadataSeasonsRequest) (MetadataSeasonsResponse, error) {
				return MetadataSeasonsResponse{
					Seasons: []MetadataSeasonSummary{{Ref: req.Ref, Season: 1, Title: "Layer", EpisodeCount: 13}},
				}, nil
			},
			MetadataEpisodes: func(_ *Context, req MetadataEpisodesRequest) (MetadataEpisodesResponse, error) {
				return MetadataEpisodesResponse{
					Episodes: []MetadataEpisodeDetail{{
						Ref:     MetadataProviderRef{Source: req.Ref.Source, ID: "ep-1", Type: "episode"},
						Season:  req.Season,
						Episode: 1,
						Title:   "Weird",
					}},
				}, nil
			},
			MetadataEpisodeOrders: func(_ *Context, _ MetadataEpisodeOrdersRequest) (MetadataEpisodeOrdersResponse, error) {
				return MetadataEpisodeOrdersResponse{
					Orders: []MetadataEpisodeOrderOption{
						{Kind: "aired", Label: "Aired"},
						{Kind: "absolute", Label: "Absolute"},
					},
				}, nil
			},
			MetadataImages: func(_ *Context, _ MetadataImagesRequest) (MetadataImagesResponse, error) {
				return MetadataImagesResponse{
					Artwork: MetadataArtwork{
						Posters: []MetadataArtworkFile{{FilePath: "https://img.example.invalid/poster.jpg", Width: 1000, Height: 1500}},
					},
				}, nil
			},
			MetadataPerson: func(_ *Context, req MetadataPersonRequest) (MetadataPersonResponse, error) {
				return MetadataPersonResponse{
					Person: &MetadataPerson{
						ID:   req.ID,
						Name: "Yoshitoshi ABe",
						Role: "Original Character Design",
					},
				}, nil
			},
			MetadataLists: func(_ *Context, req MetadataListsRequest) (MetadataListsResponse, error) {
				return MetadataListsResponse{
					Hits: []MetadataHit{{
						Ref:   MetadataProviderRef{Source: "plugin:community.example.anidb", ID: "a99", Type: req.Type},
						Title: "List:" + req.Kind,
					}},
				}, nil
			},
		},
	})

	h := NewTestHarness(p, nil)
	post := func(path string, body any, dst any) {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal %s: %v", path, err)
		}
		res := h.Request(RawRequest{Method: http.MethodPost, Path: path, Body: raw})
		if res.Status != http.StatusOK {
			t.Fatalf("POST %s: expected 200, got %d (%s)", path, res.Status, string(res.Body))
		}
		if err := json.Unmarshal(res.Body, dst); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
	}

	var lookup MetadataLookupResponse
	post("/ether/metadata/lookup", MetadataLookupRequest{ID: "a99", Type: "show"}, &lookup)
	if lookup.Title == nil || lookup.Title.Title != "Lain" {
		t.Fatalf("unexpected lookup response: %+v", lookup)
	}

	var find MetadataFindResponse
	post("/ether/metadata/find", MetadataFindRequest{Type: "show", IDs: MetadataIDs{IMDB: "tt0500092"}}, &find)
	if len(find.Refs) != 1 || find.Refs[0].ID != "imdb:tt0500092" {
		t.Fatalf("unexpected find response: %+v", find)
	}

	var search MetadataSearchResponse
	post("/ether/metadata/search", MetadataSearchRequest{Title: "Lain", Type: "show"}, &search)
	if len(search.Hits) != 1 || search.Hits[0].Title != "Lain" {
		t.Fatalf("unexpected search response: %+v", search)
	}

	var seasons MetadataSeasonsResponse
	post("/ether/metadata/seasons", MetadataSeasonsRequest{Ref: MetadataProviderRef{ID: "a99"}, Order: MetadataEpisodeOrder{Kind: "aired"}}, &seasons)
	if len(seasons.Seasons) != 1 || seasons.Seasons[0].Title != "Layer" {
		t.Fatalf("unexpected seasons response: %+v", seasons)
	}

	var episodes MetadataEpisodesResponse
	post("/ether/metadata/episodes", MetadataEpisodesRequest{Ref: MetadataProviderRef{ID: "a99"}, Order: MetadataEpisodeOrder{Kind: "aired"}, Season: 1}, &episodes)
	if len(episodes.Episodes) != 1 || episodes.Episodes[0].Title != "Weird" {
		t.Fatalf("unexpected episodes response: %+v", episodes)
	}

	var orders MetadataEpisodeOrdersResponse
	post("/ether/metadata/episode-orders", MetadataEpisodeOrdersRequest{Ref: MetadataProviderRef{ID: "a99"}}, &orders)
	if len(orders.Orders) != 2 || orders.Orders[1].Kind != "absolute" {
		t.Fatalf("unexpected orders response: %+v", orders)
	}

	var images MetadataImagesResponse
	post("/ether/metadata/images", MetadataImagesRequest{ID: "a99", Type: "show"}, &images)
	if len(images.Artwork.Posters) != 1 {
		t.Fatalf("unexpected images response: %+v", images)
	}

	var person MetadataPersonResponse
	post("/ether/metadata/person", MetadataPersonRequest{ID: "p1"}, &person)
	if person.Person == nil || person.Person.Name != "Yoshitoshi ABe" {
		t.Fatalf("unexpected person response: %+v", person)
	}

	var lists MetadataListsResponse
	post("/ether/metadata/lists", MetadataListsRequest{Kind: "trending", Type: "show", Page: 1}, &lists)
	if len(lists.Hits) != 1 || lists.Hits[0].Title != "List:trending" {
		t.Fatalf("unexpected lists response: %+v", lists)
	}
}
