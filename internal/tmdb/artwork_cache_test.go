package tmdb

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestCachedArtworkVariantsNeverFetchesAndRejectsStale(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = w.Write([]byte(`{"posters":[{"file_path":"/poster.jpg"}]}`))
	}))
	defer srv.Close()
	c := New("key", nil, WithBaseURL(srv.URL), WithCacheTTL(time.Hour))
	defer c.Close()
	title := &core.Title{Key: core.MovieKey(42), Type: core.TypeMovie, IDs: core.IDs{TMDB: 42}}
	if _, ok := c.CachedArtworkVariants(title, "fr-CA"); ok || requests.Load() != 0 {
		t.Fatal("cache miss made a request")
	}
	if _, err := c.ArtworkVariants(context.Background(), title, "fr-CA"); err != nil {
		t.Fatal(err)
	}
	got, ok := c.CachedArtworkVariants(title, "fr-CA")
	if !ok || len(got.Posters) != 1 || got.Posters[0].FilePath != "/poster.jpg" || requests.Load() != 1 {
		t.Fatalf("cache hit: %+v %v, requests %d", got, ok, requests.Load())
	}
	if _, ok := c.CachedArtworkVariants(title, "en-US"); ok {
		t.Fatal("different language shared an entry")
	}
	p, q, err := artworkVariantsRequest(title, "fr-CA")
	if err != nil {
		t.Fatal(err)
	}
	cfg := c.settings()
	_, sanitized := c.buildURLs(p, q, cfg)
	key := strconv.FormatUint(cfg.generation, 10) + ":" + sanitized
	c.mu.Lock()
	entry, found := c.cache.get(key)
	if !found {
		c.mu.Unlock()
		t.Fatal("cache entry missing")
	}
	entry.expires = time.Now().Add(-time.Second)
	c.cache.put(key, entry, time.Now())
	c.mu.Unlock()
	if _, ok := c.CachedArtworkVariants(title, "fr-CA"); ok || requests.Load() != 1 {
		t.Fatal("expired entry was served or refreshed")
	}
}

func TestDetailsSeedArtworkVariantsWithoutExtraCalls(t *testing.T) {
	var requests atomic.Int32
	var gotMovieIncludeLang, gotTVIncludeLang string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		switch r.URL.Path {
		case "/movie/100":
			gotMovieIncludeLang = r.URL.Query().Get("include_image_language")
			_, _ = w.Write([]byte(`{
				"id":100,"title":"Spirited Away","original_language":"ja",
				"backdrop_path":"/textless.jpg",
				"images":{
					"backdrops":[
						{"file_path":"/textless.jpg","width":1920,"height":1080,"iso_639_1":""},
						{"file_path":"/titled-en.jpg","width":1920,"height":1080,"iso_639_1":"en","vote_average":6.2}
					],
					"logos":[{"file_path":"/logo.png","iso_639_1":"en"}]
				}
			}`))
		case "/tv/200":
			gotTVIncludeLang = r.URL.Query().Get("include_image_language")
			_, _ = w.Write([]byte(`{
				"id":200,"name":"Severance","original_language":"en",
				"backdrop_path":"/tv-textless.jpg",
				"images":{
					"backdrops":[
						{"file_path":"/tv-titled-en.jpg","width":1920,"height":1080,"iso_639_1":"en"}
					]
				}
			}`))
		default:
			t.Errorf("unexpected extra TMDB request: %s?%s", r.URL.Path, r.URL.RawQuery)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cacheDir := t.TempDir()
	c := New("key", nil, WithBaseURL(srv.URL), WithCacheTTL(time.Hour), WithCacheDir(cacheDir))
	defer c.Close()

	if _, err := c.MovieDetails(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if gotMovieIncludeLang != "en,null" {
		t.Fatalf("MovieDetails include_image_language = %q, want en,null", gotMovieIncludeLang)
	}
	if _, err := c.TVDetails(context.Background(), 200); err != nil {
		t.Fatal(err)
	}
	if gotTVIncludeLang != "en,null" {
		t.Fatalf("TVDetails include_image_language = %q, want en,null", gotTVIncludeLang)
	}

	// Non-English original language title still hits the seeded "en,null" cache entry.
	movie := &core.Title{Key: core.MovieKey(100), Type: core.TypeMovie, IDs: core.IDs{TMDB: 100}, Language: "ja"}
	gotMovie, ok := c.CachedArtworkVariants(movie, "en-US")
	if !ok || len(gotMovie.Backdrops) != 2 || gotMovie.Backdrops[1].FilePath != "/titled-en.jpg" {
		t.Fatalf("CachedArtworkVariants(movie, en-US) = (%+v, %v), want seeded backdrops", gotMovie, ok)
	}
	if _, ok := c.CachedArtworkVariants(movie, "fr-CA"); ok {
		t.Fatal("different viewer language unexpectedly hit en,null seeded entry")
	}

	show := &core.Title{Key: core.ShowKey(200), Type: core.TypeShow, IDs: core.IDs{TMDB: 200}, Language: "en"}
	gotShow, ok := c.CachedArtworkVariants(show, "en-US")
	if !ok || len(gotShow.Backdrops) != 1 || gotShow.Backdrops[0].FilePath != "/tv-titled-en.jpg" {
		t.Fatalf("CachedArtworkVariants(show, en-US) = (%+v, %v), want seeded TV backdrop", gotShow, ok)
	}

	c.Close()

	// Simulate a restart with empty memory cache and warm disk cache:
	// ArtworkVariants must serve from disk without contacting TMDB.
	c2 := New("key", nil, WithBaseURL(srv.URL), WithCacheTTL(time.Hour), WithCacheDir(cacheDir))
	defer c2.Close()
	fromDisk, err := c2.ArtworkVariants(context.Background(), show, "en-US")
	if err != nil {
		t.Fatalf("ArtworkVariants after restart: %v", err)
	}
	if len(fromDisk.Backdrops) != 1 || fromDisk.Backdrops[0].FilePath != "/tv-titled-en.jpg" {
		t.Fatalf("disk-cached variants = %+v, want /tv-titled-en.jpg", fromDisk)
	}
	if requests.Load() != 2 {
		t.Fatalf("total TMDB HTTP requests = %d, want 2 (MovieDetails + TVDetails only)", requests.Load())
	}
}

func TestLocalizedSeedsArtworkVariantsAndTitledBackdrop(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/movie/300" {
			t.Errorf("unexpected extra request: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{
			"title":"Le Voyage de Chihiro",
			"backdrop_path":"/clean.jpg",
			"images":{
				"backdrops":[
					{"file_path":"/clean.jpg","width":1920,"height":1080,"iso_639_1":""},
					{"file_path":"/titled-fr.jpg","width":1920,"height":1080,"iso_639_1":"fr","vote_average":5.5}
				]
			}
		}`))
	}))
	defer srv.Close()

	c := New("key", nil, WithBaseURL(srv.URL), WithCacheTTL(time.Hour))
	defer c.Close()
	base := &core.Title{Key: core.MovieKey(300), Type: core.TypeMovie, IDs: core.IDs{TMDB: 300}, Language: "ja"}
	loc, err := c.Localized(context.Background(), base, "fr-CA")
	if err != nil {
		t.Fatal(err)
	}
	if loc.TitledBackdropPath != "/titled-fr.jpg" || loc.TitledBackdropLanguage != "fr" {
		t.Fatalf("Localized titled backdrop = (%q, %q), want (/titled-fr.jpg, fr)", loc.TitledBackdropPath, loc.TitledBackdropLanguage)
	}
	got, ok := c.CachedArtworkVariants(base, "fr-CA")
	if !ok || len(got.Backdrops) != 2 || got.Backdrops[1].FilePath != "/titled-fr.jpg" {
		t.Fatalf("CachedArtworkVariants after Localized = (%+v, %v)", got, ok)
	}
	if requests.Load() != 1 {
		t.Fatalf("requests = %d, want 1", requests.Load())
	}
}
