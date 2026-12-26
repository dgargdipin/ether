package fanart

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestMovieArtworkMappingAndRanking(t *testing.T) {
	var seenKey, seenQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenKey = r.Header.Get("client-key")
		seenQuery = r.URL.RawQuery
		if r.URL.Path != "/movies/603" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{
			"movieposter": [
				{"id": "1", "url": "http://assets.fanart.tv/fanart/movies/603/movieposter/fr.jpg", "lang": "fr", "likes": "10"},
				{"id": "2", "url": "https://assets.fanart.tv/fanart/movies/603/movieposter/textless.jpg", "lang": "00", "likes": "2"},
				{"id": "3", "url": "https://assets.fanart.tv/fanart/movies/603/movieposter/en-low.jpg", "lang": "en", "likes": "3"},
				{"id": "4", "url": "https://assets.fanart.tv/fanart/movies/603/movieposter/en-high.jpg", "lang": "en", "likes": "9"},
				{"id": "5", "url": "https://evil.example/poster.jpg", "lang": "en", "likes": "999"},
				{"id": "6", "url": "https://assets.fanart.tv/fanart/movies/603/movieposter/query.jpg?token=1", "lang": "en", "likes": "999"}
			],
			"moviebackground": [
				{"id": "7", "url": "http://assets.fanart.tv/fanart/movies/603/moviebackground/bg.jpg", "lang": "", "likes": "5"}
			],
			"hdmovielogo": [
				{"id": "8", "url": "https://assets.fanart.tv/fanart/movies/603/hdmovielogo/hd-en.png", "lang": "en", "likes": "4"}
			],
			"movielogo": [
				{"id": "9", "url": "https://assets.fanart.tv/fanart/movies/603/movielogo/sd-en.png", "lang": "en", "likes": "50"}
			],
			"moviethumb": [
				{"id": "10", "url": "https://assets.fanart.tv/fanart/movies/603/moviethumb/thumb.jpg", "lang": "en", "likes": "7"}
			]
		}`))
	}))
	defer srv.Close()

	client := NewClient(WithBaseURL(srv.URL))
	art, err := client.Images(context.Background(), "secret-key", false, core.ProviderRef{
		Source: core.MetadataFanart,
		ID:     "603",
		Type:   core.TypeMovie,
	}, "en-US")
	if err != nil {
		t.Fatalf("Images() error: %v", err)
	}
	if seenKey != "secret-key" {
		t.Fatalf("unexpected key %q", seenKey)
	}
	if seenQuery != "" {
		t.Fatalf("expected empty query string, got %q", seenQuery)
	}

	// Re-run with explicit key check
	seenKey = ""
	if _, err := client.Images(context.Background(), "secret-key", false, core.ProviderRef{Source: core.MetadataFanart, ID: "603", Type: core.TypeMovie}, "en-US"); err != nil {
		t.Fatalf("second Images() error: %v", err)
	}
	// Cache hit should avoid second upstream request.
	if seenKey != "" {
		t.Fatalf("expected cache hit, saw client-key=%q", seenKey)
	}

	if len(art.Posters) != 4 {
		t.Fatalf("got %d posters, want 4: %+v", len(art.Posters), art.Posters)
	}
	if art.Posters[0].FilePath != "https://assets.fanart.tv/fanart/movies/603/movieposter/en-high.jpg" {
		t.Fatalf("poster[0] = %+v, want en-high", art.Posters[0])
	}
	if art.Posters[1].FilePath != "https://assets.fanart.tv/fanart/movies/603/movieposter/en-low.jpg" {
		t.Fatalf("poster[1] = %+v, want en-low", art.Posters[1])
	}
	if art.Posters[2].ISO639 != "" || !strings.HasSuffix(art.Posters[2].FilePath, "/textless.jpg") {
		t.Fatalf("poster[2] = %+v, want textless with empty ISO639", art.Posters[2])
	}
	if art.Posters[3].FilePath != "https://assets.fanart.tv/fanart/movies/603/movieposter/fr.jpg" {
		t.Fatalf("poster[3] = %+v, want upgraded https fr poster", art.Posters[3])
	}

	if len(art.Backdrops) != 1 || art.Backdrops[0].FilePath != "https://assets.fanart.tv/fanart/movies/603/moviebackground/bg.jpg" || art.Backdrops[0].ISO639 != "" {
		t.Fatalf("unexpected backdrops: %+v", art.Backdrops)
	}
	if len(art.Logos) != 2 || !strings.HasSuffix(art.Logos[0].FilePath, "/hd-en.png") || !strings.HasSuffix(art.Logos[1].FilePath, "/sd-en.png") {
		t.Fatalf("expected HD logo ahead of SD logo: %+v", art.Logos)
	}
	if len(art.Thumbs) != 1 || !strings.HasSuffix(art.Thumbs[0].FilePath, "/thumb.jpg") {
		t.Fatalf("unexpected thumbs: %+v", art.Thumbs)
	}
}

func TestShowAndSeasonArtwork(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/tv/81189" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{
			"tvposter": [{"id": "1", "url": "https://assets.fanart.tv/fanart/tv/81189/tvposter/p.jpg", "lang": "en", "likes": "5"}],
			"showbackground": [{"id": "2", "url": "https://assets.fanart.tv/fanart/tv/81189/showbackground/b.jpg", "lang": "00", "likes": "4"}],
			"hdtvlogo": [{"id": "3", "url": "https://assets.fanart.tv/fanart/tv/81189/hdtvlogo/l.png", "lang": "en", "likes": "9"}],
			"clearlogo": [{"id": "4", "url": "https://assets.fanart.tv/fanart/tv/81189/clearlogo/sd.png", "lang": "en", "likes": "20"}],
			"tvthumb": [{"id": "5", "url": "https://assets.fanart.tv/fanart/tv/81189/tvthumb/t.jpg", "lang": "en", "likes": "3"}],
			"seasonposter": [
				{"id": "6", "url": "https://assets.fanart.tv/fanart/tv/81189/seasonposter/s1.jpg", "lang": "en", "likes": "2", "season": "1"},
				{"id": "7", "url": "https://assets.fanart.tv/fanart/tv/81189/seasonposter/s2.jpg", "lang": "en", "likes": "9", "season": "2"}
			],
			"seasonthumb": [
				{"id": "8", "url": "https://assets.fanart.tv/fanart/tv/81189/seasonthumb/s2t.jpg", "lang": "en", "likes": "5", "season": "2"}
			]
		}`))
	}))
	defer srv.Close()

	client := NewClient(WithBaseURL(srv.URL))
	showArt, err := client.Images(context.Background(), "k", false, core.ProviderRef{Source: core.MetadataFanart, ID: "81189", Type: core.TypeShow}, "en")
	if err != nil {
		t.Fatalf("show Images() error: %v", err)
	}
	if len(showArt.Posters) != 1 || len(showArt.Backdrops) != 1 || len(showArt.Logos) != 2 || len(showArt.Thumbs) != 1 {
		t.Fatalf("unexpected show artwork: %+v", showArt)
	}
	if !strings.HasSuffix(showArt.Logos[0].FilePath, "/l.png") {
		t.Fatalf("expected hdtvlogo first, got %+v", showArt.Logos)
	}

	seasonArt, err := client.Images(context.Background(), "k", false, core.ProviderRef{Source: core.MetadataFanart, ID: "81189:2", Type: core.TypeSeason}, "en")
	if err != nil {
		t.Fatalf("season Images() error: %v", err)
	}
	if len(seasonArt.Posters) != 1 || !strings.HasSuffix(seasonArt.Posters[0].FilePath, "/s2.jpg") {
		t.Fatalf("unexpected season posters: %+v", seasonArt.Posters)
	}
	if len(seasonArt.Thumbs) != 1 || !strings.HasSuffix(seasonArt.Thumbs[0].FilePath, "/s2t.jpg") {
		t.Fatalf("unexpected season thumbs: %+v", seasonArt.Thumbs)
	}
}

func TestCaching404AndNot500(t *testing.T) {
	var hits404, hits500 atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/movies/1":
			hits404.Add(1)
			http.NotFound(w, r)
		case "/movies/2":
			hits500.Add(1)
			http.Error(w, "boom", http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	client := NewClient(WithBaseURL(srv.URL))
	ref404 := core.ProviderRef{Source: core.MetadataFanart, ID: "1", Type: core.TypeMovie}
	for range 2 {
		if _, err := client.Images(context.Background(), "k", false, ref404, "en"); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("got %v, want ErrNotFound", err)
		}
	}
	if hits404.Load() != 1 {
		t.Fatalf("404 hits = %d, want 1 (negative cached)", hits404.Load())
	}

	ref500 := core.ProviderRef{Source: core.MetadataFanart, ID: "2", Type: core.TypeMovie}
	for range 2 {
		if _, err := client.Images(context.Background(), "k", false, ref500, "en"); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("got %v, want ErrUnavailable", err)
		}
	}
	if hits500.Load() != 2 {
		t.Fatalf("500 hits = %d, want 2 (transient not cached)", hits500.Load())
	}
}

func TestInvalidRefRejected(t *testing.T) {
	client := NewClient(WithBaseURL("http://127.0.0.1:0"))
	for _, ref := range []core.ProviderRef{
		{Source: core.MetadataFanart, ID: "../secret", Type: core.TypeMovie},
		{Source: core.MetadataFanart, ID: "abc", Type: core.TypeShow},
		{Source: core.MetadataFanart, ID: "123", Type: core.TypeSeason},
	} {
		if _, err := client.Images(context.Background(), "k", false, ref, "en"); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("ref %+v: got %v, want ErrNotFound", ref, err)
		}
	}
}

func TestConnectionTestAndHeaderAuth(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusOK)
	var requests atomic.Int32
	var gotHeader, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		gotHeader = r.Header.Get("client-key")
		gotQuery = r.URL.RawQuery
		code := int(status.Load())
		if code != http.StatusOK {
			w.WriteHeader(code)
			return
		}
		_, _ = w.Write([]byte(`{"name":"The Matrix"}`))
	}))
	defer srv.Close()

	client := NewClient(WithBaseURL(srv.URL))
	if err := client.Test(context.Background(), "   "); !errors.Is(err, ErrKeyRequired) {
		t.Fatalf("blank key: got %v, want ErrKeyRequired", err)
	}
	if err := client.Test(context.Background(), "my-fanart-key"); err != nil {
		t.Fatalf("200: got %v, want nil", err)
	}
	if gotHeader != "my-fanart-key" || gotQuery != "" {
		t.Fatalf("auth header=%q query=%q, want header only", gotHeader, gotQuery)
	}
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		status.Store(int32(code))
		if err := client.Test(context.Background(), "bad"); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("%d: got %v, want ErrUnauthorized", code, err)
		}
	}
	status.Store(http.StatusTooManyRequests)
	if err := client.Test(context.Background(), "limited"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("429: got %v, want ErrRateLimited", err)
	}
	before := requests.Load()
	if err := client.Test(context.Background(), "limited"); !errors.Is(err, ErrRateLimited) || requests.Load() != before {
		t.Fatalf("request during cooldown: got %v and %d requests, want ErrRateLimited and %d requests", err, requests.Load(), before)
	}
}

func TestEnvKeyPrecedence(t *testing.T) {
	t.Setenv(APIKeyEnv, "")
	cfg := config.Catalog{FanartKey: "owner-key", FanartDisabled: false}
	if k, op := ResolveCredential(cfg); k != "owner-key" || op {
		t.Fatalf("owner key: got (%q, %v)", k, op)
	}
	if KeySource(cfg) != KeySourceOwner || !Enabled(cfg) {
		t.Fatalf("unexpected source/enabled for owner key")
	}

	cfg.FanartDisabled = true
	if k, op := ResolveCredential(cfg); k != "" || op {
		t.Fatalf("disabled owner key: got (%q, %v)", k, op)
	}
	if k, op := CandidateCredential(cfg); k != "owner-key" || op {
		t.Fatalf("candidate key: got (%q, %v)", k, op)
	}

	t.Setenv(APIKeyEnv, "env-key")
	if k, op := ResolveCredential(cfg); k != "env-key" || !op {
		t.Fatalf("env overrides disabled: got (%q, %v)", k, op)
	}
	if KeySource(cfg) != KeySourceEnvironment || !Enabled(cfg) {
		t.Fatalf("unexpected source/enabled for env key")
	}
}

func TestSourceCapabilitiesAndFindByExternal(t *testing.T) {
	t.Setenv(APIKeyEnv, "")
	src := NewCatalogSource(func() config.Catalog { return config.Catalog{FanartKey: "k"} })
	if src.ID() != core.MetadataFanart || src.Name() != "Fanart.tv" || !src.Enabled() || !src.Configured() {
		t.Fatalf("unexpected source identity/state")
	}
	caps := src.Capabilities()
	if !caps.Images || caps.Movies || caps.Shows || caps.People || caps.Search || caps.Lists {
		t.Fatalf("expected image-only caps, got %+v", caps)
	}
	refs, err := src.FindByExternal(context.Background(), core.IDs{TMDB: 603}, core.TypeMovie)
	if err != nil || len(refs) != 1 || refs[0].ID != "603" {
		t.Fatalf("movie TMDB ref: %+v %v", refs, err)
	}
	refs, err = src.FindByExternal(context.Background(), core.IDs{IMDB: "tt0133093"}, core.TypeMovie)
	if err != nil || len(refs) != 1 || refs[0].ID != "tt0133093" {
		t.Fatalf("movie IMDB ref: %+v %v", refs, err)
	}
	refs, err = src.FindByExternal(context.Background(), core.IDs{TVDB: 81189}, core.TypeShow)
	if err != nil || len(refs) != 1 || refs[0].ID != "81189" {
		t.Fatalf("show TVDB ref: %+v %v", refs, err)
	}
}

func TestFanartCacheRespectsChangedCredential(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("client-key") == "old" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("api-key") != "new" {
			t.Error("expected project credential header")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"movieposter":[{"url":"https://assets.fanart.tv/fanart/movies/603/movieposter/en.jpg","lang":"en"}]}`))
	}))
	defer server.Close()
	c := NewClient(WithBaseURL(server.URL))
	ref := core.ProviderRef{Source: core.MetadataFanart, ID: "603", Type: core.TypeMovie}
	if _, err := c.Images(t.Context(), "old", false, ref, "en"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("old credential lookup = %v", err)
	}
	for range 2 {
		images, err := c.Images(t.Context(), "new", true, ref, "en")
		if err != nil || len(images.Posters) != 1 {
			t.Fatalf("project credential did not replace the cached miss: %+v, %v", images, err)
		}
	}
	if hits.Load() != 2 {
		t.Fatalf("requests = %d, want 2", hits.Load())
	}
}
