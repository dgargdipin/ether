package mdblist

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestWatchlistSourceDecodesMoviesAndShows(t *testing.T) {
	var gotPath, gotKey string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotKey = r.URL.Query().Get("apikey")
		_, _ = w.Write([]byte(`{
			"movies": [{"id": 917496, "title": "Beetlejuice Beetlejuice", "release_year": 2024, "imdb_id": "tt2049403"}],
			"shows":  [{"tmdb_id": 1396, "title": "Breaking Bad", "year": 2008, "imdb_id": "tt0903747"}]
		}`))
	}))
	defer srv.Close()

	src := &WatchlistSource{
		Client:   Client{BaseURL: srv.URL, HTTP: srv.Client()},
		OwnerKey: func(context.Context, int64) string { return "test-mdblist-key" },
	}
	got, err := src.Watchlist(context.Background(), 1, 100)
	if err != nil {
		t.Fatalf("Watchlist: %v", err)
	}
	if gotPath != "/watchlist/items" || gotKey != "test-mdblist-key" {
		t.Fatalf("request = (%q, %q), want (/watchlist/items, test-mdblist-key)", gotPath, gotKey)
	}
	if len(got) != 2 {
		t.Fatalf("got %d items, want 2: %+v", len(got), got)
	}
	if got[0].Key != core.MovieKey(917496) || got[0].Type != core.TypeMovie || got[0].IDs.IMDB != "tt2049403" {
		t.Fatalf("movie = %+v", got[0])
	}
	if got[1].Key != core.ShowKey(1396) || got[1].Type != core.TypeShow || got[1].IDs.IMDB != "tt0903747" {
		t.Fatalf("show = %+v", got[1])
	}
}

func TestWatchlistSourceDecodesItemsEnvelopeAndNotConnected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{
			"items": [
				{"tmdb_id": 550, "type": "movie", "title": "Fight Club", "year": 1999, "imdb_id": "tt0137523"},
				{"tmdb_id": 550, "type": "movie", "title": "Duplicate", "year": 1999}
			]
		}`))
	}))
	defer srv.Close()

	unlinked := &WatchlistSource{Client: Client{BaseURL: srv.URL, HTTP: srv.Client()}}
	_, err := unlinked.Watchlist(context.Background(), 1, 50)
	var nc interface{ NotConnected() bool }
	if !errors.As(err, &nc) || !nc.NotConnected() {
		t.Fatalf("unlinked err = %v, want NotConnected()", err)
	}

	src := &WatchlistSource{
		Client:   Client{BaseURL: srv.URL, HTTP: srv.Client()},
		OwnerKey: func(context.Context, int64) string { return "k" },
	}
	got, err := src.Watchlist(context.Background(), 1, 50)
	if err != nil {
		t.Fatalf("Watchlist: %v", err)
	}
	if len(got) != 1 || got[0].Key != core.MovieKey(550) {
		t.Fatalf("got = %+v, want 1 deduplicated movie", got)
	}
}
