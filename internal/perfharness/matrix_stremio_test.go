package perfharness

import (
	"slices"
	"testing"
)

func TestMatrixStremioDiscoveryUsesCatalogItems(t *testing.T) {
	clients := MatrixClients(false, false)
	client := clients[slices.IndexFunc(clients, func(c Client) bool { return c.Name == "stremio" })]
	steps := make(map[string]Step)
	for _, step := range client.Steps {
		steps[step.Name] = step
	}
	movies := steps["catalog movies"].Discover
	series := steps["catalog series"].Discover
	vars := map[string]string{"movieMeta": "tmdb:9", "seriesMeta": "tmdb:7", "stremioPoster": "old-poster"}
	movies(vars, []byte(`{"metas":[]}`))
	if vars["movieMeta"] != "" || vars["stremioPoster"] != "" {
		t.Fatal("empty movie catalog retained a title or poster from a previous discovery")
	}
	series(vars, []byte(`{"metas":[{"type":"series","id":"tmdb:42","poster":"http://127.0.0.1/stremio/image/show-poster"}]}`))
	if vars["seriesMeta"] != "tmdb:42" || vars["stremioPoster"] != "show-poster" {
		t.Fatalf("series discovery = %v", vars)
	}
	movies(vars, []byte(`{"id":"tmdb:9","metas":[{"type":"movie","id":"ether:123","poster":"http://127.0.0.1/stremio/image/movie-poster"}]}`))
	series(vars, []byte(`{"metas":[{"type":"series","id":"tmdb:42","poster":"http://127.0.0.1/stremio/image/show-poster"}]}`))
	if vars["movieMeta"] != "ether:123" || vars["stremioPoster"] != "movie-poster" {
		t.Fatalf("movie discovery = %v", vars)
	}
}
