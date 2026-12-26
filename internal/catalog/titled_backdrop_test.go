package catalog

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

func TestCatalogCapturesAndPersistsTitledBackdropFromDetails(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/movie/601":
			if got := r.URL.Query().Get("include_image_language"); got != "en,null" {
				t.Errorf("movie include_image_language = %q, want en,null", got)
			}
			_, _ = w.Write([]byte(`{
				"id":601,"title":"Arrival","original_title":"Arrival","original_language":"en",
				"release_date":"2016-11-11","backdrop_path":"/clean-movie.jpg",
				"images":{
					"backdrops":[
						{"file_path":"/clean-movie.jpg","width":3840,"height":2160,"iso_639_1":"","vote_average":8.5},
						{"file_path":"/titled-movie-en.jpg","width":1920,"height":1080,"iso_639_1":"en","vote_average":6.0},
						{"file_path":"/titled-movie-fr.jpg","width":1920,"height":1080,"iso_639_1":"fr","vote_average":7.0}
					],
					"logos":[{"file_path":"/movie-logo.png","iso_639_1":"en"}]
				}
			}`))
		case "/tv/602":
			if got := r.URL.Query().Get("include_image_language"); got != "en,null" {
				t.Errorf("tv include_image_language = %q, want en,null", got)
			}
			_, _ = w.Write([]byte(`{
				"id":602,"name":"Severance","original_name":"Severance","original_language":"en",
				"first_air_date":"2022-02-18","backdrop_path":"/clean-tv.jpg",
				"images":{
					"backdrops":[
						{"file_path":"/clean-tv.jpg","width":1920,"height":1080,"iso_639_1":""},
						{"file_path":"/titled-tv-en.jpg","width":1920,"height":1080,"iso_639_1":"en","vote_average":5.5}
					]
				}
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := config.Catalog{TMDBKey: "test", Language: "en-US", Region: "US"}
	client := tmdb.NewFromConfig(cfg, slog.Default(), tmdb.WithBaseURL(srv.URL))
	defer client.Close()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c, err := New(db, client, cfg, slog.Default())
	if err != nil {
		t.Fatal(err)
	}

	md, err := client.MovieDetails(ctx, 601)
	if err != nil {
		t.Fatal(err)
	}
	movie := c.movieDetailsToTitle(ctx, md)
	if movie.TitledBackdropPath != "/titled-movie-en.jpg" || movie.TitledBackdropLanguage != "en" {
		t.Fatalf("movie titled backdrop = (%q, %q), want (/titled-movie-en.jpg, en)", movie.TitledBackdropPath, movie.TitledBackdropLanguage)
	}
	if err := c.upsert(ctx, movie, upsertOpts{detail: true}); err != nil {
		t.Fatal(err)
	}
	gotPath, gotLang := c.TitledBackdrop(ctx, core.MovieKey(601))
	if gotPath != "/titled-movie-en.jpg" || gotLang != "en" {
		t.Fatalf("persisted movie titled backdrop = (%q, %q), want (/titled-movie-en.jpg, en)", gotPath, gotLang)
	}

	// Summary-only upsert without titled backdrop must preserve the persisted titled backdrop.
	summaryOnly := movie
	summaryOnly.TitledBackdropPath = ""
	summaryOnly.TitledBackdropLanguage = ""
	if err := c.upsert(ctx, summaryOnly, upsertOpts{}); err != nil {
		t.Fatal(err)
	}
	gotPath, gotLang = c.TitledBackdrop(ctx, core.MovieKey(601))
	if gotPath != "/titled-movie-en.jpg" || gotLang != "en" {
		t.Fatalf("summary upsert overwrote titled backdrop: (%q, %q)", gotPath, gotLang)
	}

	// TV details also capture and persist titled backdrop.
	td, err := client.TVDetails(ctx, 602)
	if err != nil {
		t.Fatal(err)
	}
	show := c.tvDetailsToTitle(ctx, td)
	if show.TitledBackdropPath != "/titled-tv-en.jpg" || show.TitledBackdropLanguage != "en" {
		t.Fatalf("show titled backdrop = (%q, %q), want (/titled-tv-en.jpg, en)", show.TitledBackdropPath, show.TitledBackdropLanguage)
	}
	if err := c.upsert(ctx, show, upsertOpts{detail: true}); err != nil {
		t.Fatal(err)
	}
	gotPath, gotLang = c.TitledBackdrop(ctx, core.ShowKey(602))
	if gotPath != "/titled-tv-en.jpg" || gotLang != "en" {
		t.Fatalf("persisted show titled backdrop = (%q, %q), want (/titled-tv-en.jpg, en)", gotPath, gotLang)
	}
}
