package perfharness

import (
	"net/url"
	"testing"
)

func TestDiscoverStockedPlexHubReplacesGlobalHomeLinks(t *testing.T) {
	vars := map[string]string{"movieSection": "7"}
	discoverPlexHubMore(vars, []byte(`{"MediaContainer":{"Hub":[
		{"hubIdentifier":"plugin:8:latest","key":"/hubs/items/plugin:8:latest","more":true}
	]}}`))
	if vars["hubMore"] == "" || vars["hubMoreP2"] == "" {
		t.Fatal("global Home should have supplied both initial page links")
	}

	DiscoverStockedPlexHub(vars, []byte(`{"MediaContainer":{"Hub":[
		{"hubIdentifier":"movie.newreleases","key":"/hubs/items/movie.newreleases","more":true},
		{"hubIdentifier":"movie.recentlyadded.7","key":"/library/sections/7/all?sort=addedAt:desc&X-Plex-Container-Start=12&X-Plex-Container-Size=12","more":true},
		{"hubIdentifier":"movie.toprated.genre.drama","key":"/hubs/items/movie.toprated.genre.drama","more":true}
	]}}`))
	for variable, start := range map[string]string{"hubMore": "0", "hubMoreP2": "24"} {
		page, err := url.Parse(vars[variable])
		if err != nil {
			t.Fatalf("%s: %v", variable, err)
		}
		query := page.Query()
		if page.Path != "/library/sections/7/all" || query.Get("sort") != "addedAt:desc" ||
			query.Get("X-Plex-Container-Start") != start || query.Get("X-Plex-Container-Size") != "24" {
			t.Errorf("%s = %q, want section 7's Recently Added page at offset %s with 24 items", variable, page, start)
		}
	}
	if got := vars["movieGenreHub"]; got != "movie.toprated.genre.drama" {
		t.Errorf("movieGenreHub = %q, want the advertised genre shelf", got)
	}
}

func TestDiscoverFullPlexHubPages(t *testing.T) {
	body := []byte(`{"MediaContainer":{"Hub":[
		{"hubIdentifier":"movie.newreleases","key":"/hubs/items/movie.newreleases","more":true,"totalSize":40},
		{"hubIdentifier":"movie.acclaimed@7","key":"/hubs/items/movie.acclaimed?revision=abc","more":true,"totalSize":48}
	]}}`)
	vars := map[string]string{"movieSection": "7"}
	DiscoverStockedPlexHub(vars, body)
	if u, err := url.Parse(vars["hubMoreP2"]); err != nil || u.Path != "/hubs/items/movie.newreleases" {
		t.Fatalf("ordinary sweep changed shelf: %v", vars)
	}
	DiscoverFullPlexHubPages(vars, body)
	for variable, start := range map[string]string{"hubMore": "0", "hubMoreP2": "24"} {
		u, err := url.Parse(vars[variable])
		if err != nil || u.Path != "/hubs/items/movie.acclaimed" || u.Query().Get("revision") != "abc" || u.Query().Get("X-Plex-Container-Start") != start || u.Query().Get("X-Plex-Container-Size") != "24" {
			t.Errorf("expected advertised full-page shelf at %s, got %s", start, vars[variable])
		}
	}
}

func TestDiscoverFullPlexHubPagesUsesNativeCollection(t *testing.T) {
	vars := map[string]string{"movieSection": "7", "hubMore": "/hubs/items/plugin:8:latest"}
	DiscoverFullPlexHubPages(vars, []byte(`{"MediaContainer":{"Hub":[
		{"hubIdentifier":"plugin:8:latest","key":"/hubs/items/plugin:8:latest","more":true,"totalSize":200},
		{"hubIdentifier":"movie.recentlyadded.7","key":"/library/sections/7/all?sort=addedAt:desc","more":true},
		{"hubIdentifier":"collection.42","key":"/library/collections/42/children?etherShelf=frozen","more":true,"totalSize":72}
	]}}`))
	for name, start := range map[string]string{"hubMore": "0", "hubMoreP2": "24"} {
		u, err := url.Parse(vars[name])
		if err != nil || u.Path != "/library/collections/42/children" || u.Query().Get("etherShelf") != "frozen" || u.Query().Get("X-Plex-Container-Start") != start || u.Query().Get("X-Plex-Container-Size") != "24" {
			t.Errorf("%s = %q, want native collection page at offset %s", name, vars[name], start)
		}
	}
}

func TestDiscoverFullPlexHubPagesClearsStaleLinks(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"short shelf", `{"MediaContainer":{"Hub":[
			{"hubIdentifier":"movie.acclaimed@7","key":"/hubs/items/movie.acclaimed","more":true,"totalSize":47},
			{"hubIdentifier":"movie.newreleases@7","key":"/hubs/items/movie.newreleases","more":true,"totalSize":40}
		]}}`},
		{"invalid response", `{"MediaContainer":`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vars := map[string]string{"movieSection": "7"}
			discoverPlexHubMore(vars, []byte(`{"MediaContainer":{"Hub":[
				{"hubIdentifier":"plugin:8:latest","key":"/hubs/items/plugin:8:latest","more":true}
			]}}`))
			if vars["hubMore"] == "" || vars["hubMoreP2"] == "" {
				t.Fatal("expected global Home to supply both initial links")
			}
			DiscoverFullPlexHubPages(vars, []byte(tc.body))
			for _, name := range []string{"hubMore", "hubMoreP2"} {
				if link, ok := vars[name]; ok {
					t.Errorf("%s retained the global Home link %q", name, link)
				}
			}
		})
	}
}
