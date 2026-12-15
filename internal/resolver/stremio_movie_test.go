package resolver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/stremio"
)

func TestStremioMovieIDAllowsYearMismatchOnlyForMatchingTitle(t *testing.T) {
	for _, route := range []struct{ prefix, id string }{{"tt", "tt8503618"}, {"tmdb:", "tmdb:556574"}} {
		t.Run(route.prefix, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("/manifest.json", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"id":"test","resources":["stream"],"types":["movie"],"idPrefixes":["` + route.prefix + `"]}`))
			})
			mux.HandleFunc("/stream/movie/"+route.id+".json", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"streams":[
					{"title":"Hamilton.2020.1080p.WEB-DL","url":"https://debrid.example/film.mkv"},
					{"title":"Hamilton County Commissioners 10/20/26","url":"https://archive.example/meeting.mp4"}
				]}`))
			})
			server := httptest.NewServer(mux)
			t.Cleanup(server.Close)
			backend, err := stremio.NewService(server.Client()).Backend(config.Indexer{URL: server.URL + "/manifest.json"})
			if err != nil {
				t.Fatal(err)
			}
			title := &core.Title{Key: core.MovieKey(556574), Type: core.TypeMovie, Title: "Hamilton", Year: 2025, IDs: core.IDs{TMDB: 556574, IMDB: "tt8503618"}}
			req := searchRequestFor(title)
			releases, err := backend.Search(t.Context(), req, func(context.Context, string) error { return nil })
			if err != nil || len(releases) != 2 {
				t.Fatalf("got %d releases, err=%v", len(releases), err)
			}
			if got := rejectIdentity(releases[0], title, req, "en-US"); got != "" {
				t.Errorf("Hamilton rejected: %s", got)
			}
			if got := rejectIdentity(releases[1], title, req, "en-US"); !strings.HasPrefix(got, "title mismatch") {
				t.Errorf("unrelated meeting: %q", got)
			}
			unscoped := releases[0]
			unscoped.StremioMovieLookup = core.IDs{}
			if got := rejectIdentity(unscoped, title, req, "en-US"); got != "year mismatch" {
				t.Errorf("ordinary source with a different year: %q", got)
			}
			conflict := releases[0]
			conflict.TitleIDs = core.IDs{TMDB: 42}
			if got := rejectIdentity(conflict, title, req, "en-US"); got != "indexer title identifier mismatch" {
				t.Errorf("reported ID conflict: %q", got)
			}
		})
	}
}

// An add-on's HTTP row named after a whole pack answers an episode lookup with
// that episode's file: it is not rejected as a season pack.
func TestStremioHTTPPackRowForEpisodeIsNotAPack(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/manifest.json", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":"test","resources":["stream"],"types":["series"],"idPrefixes":["tt"]}`))
	})
	mux.HandleFunc("/stream/series/tt4426042:1:3.json", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"streams":[
			{"name":"Мажор [S01-05] WEB-DL 1080p","url":"https://debrid.example/play/x","behaviorHints":{"filename":"Мажор [S01-05 + Фильм + Сочи + Дубай]","videoSize":735313920}}
		]}`))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	backend, err := stremio.NewService(server.Client()).Backend(config.Indexer{URL: server.URL + "/manifest.json"})
	if err != nil {
		t.Fatal(err)
	}
	title := &core.Title{Key: core.EpisodeKey(1, 1, 3), ShowKey: core.ShowKey(1), Type: core.TypeEpisode, Title: "Episode 3", ShowTitle: "Silver Spoon", ShowOriginalTitle: "Мажор",
		ShowYear: 2014, Season: 1, Episode: 3, ShowIDs: core.IDs{IMDB: "tt4426042"}}
	req := searchRequestFor(title)
	releases, err := backend.Search(t.Context(), req, func(context.Context, string) error { return nil })
	if err != nil || len(releases) != 1 {
		t.Fatalf("got %d releases, err=%v", len(releases), err)
	}
	if got := rejectIdentity(releases[0], title, req, "en-US"); got != "" {
		t.Errorf("rejected: %s (info %+v)", got, releases[0].Info)
	}
}
