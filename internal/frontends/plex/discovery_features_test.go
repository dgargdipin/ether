package plex

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/discovery"
	"github.com/braedonsaunders/ether/internal/overlays"
	"github.com/braedonsaunders/ether/internal/personalize"
	"github.com/braedonsaunders/ether/internal/ratings"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/watchlist"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func discoveryDB(t *testing.T) *sql.DB {
	t.Helper()
	db, e := store.OpenMemory(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { db.Close() })
	return db
}
func TestDiscoveryPlexHubsAndArtworkRespectViewerGuard(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	ctx := context.Background()
	db := discoveryDB(t)
	wl := watchlist.New(db, watchlist.Options{Catalog: f.catalog})
	if e := wl.SaveSettings(ctx, watchlist.Settings{Enabled: true, CheckHours: 6}); e != nil {
		t.Fatal(e)
	}
	owner := &core.User{ID: 1, IsOwner: true}
	if e := wl.Remind(ctx, owner, fightClub.Key); e != nil {
		t.Fatal(e)
	}
	f.srv.setDiscovery((&discovery.Features{Watchlist: wl, Overlays: overlays.New(db, overlays.Options{})}).Frontend())
	f.srv.testAuth().users["kid"] = core.User{ID: 30, Username: "kid", MaxContentRating: "PG"}
	for _, path := range []string{"/hubs", "/library/metadata/" + fightClub.Key.String() + "/discoveryPoster/version"} {
		r := f.request(t, http.MethodGet, path, map[string]string{"X-Plex-Token": "kid"})
		if path == "/hubs" {
			if r.Code != 200 || strings.Contains(r.Body.String(), "Fjord Harbor") {
				t.Fatalf("hub guard %d %s", r.Code, r.Body.String())
			}
		} else if r.Code != 404 {
			t.Fatalf("poster guard %d", r.Code)
		}
	}
}
func TestDiscoveryLocalizedGridQueuesWithoutNetworkWait(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	ctx := context.Background()
	db := discoveryDB(t)
	ov := overlays.New(db, overlays.Options{})
	if e := ov.SaveSettings(ctx, overlays.Settings{Enabled: true, Localize: true}); e != nil {
		t.Fatal(e)
	}
	var calls atomic.Int64
	d := &discovery.Features{Overlays: ov, Localize: func(ctx context.Context, t *core.Title, lang string) (*core.Title, error) {
		calls.Add(1)
		copy := *t
		copy.Title = "Titre français"
		return &copy, nil
	}}
	f.srv.setDiscovery(d.Frontend())
	pr := &Request{User: &core.User{ID: 1, IsOwner: true}, Language: "fr"}
	m := f.srv.metadata(ctx, pr, &fightClub, renderOpts{})
	if calls.Load() != 0 || m.Title != fightClub.Title {
		t.Fatal("metadata waited for remote localization")
	}
	jobCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { d.Run(jobCtx); close(done) }()
	deadline := time.After(2 * time.Second)
	for calls.Load() == 0 {
		select {
		case <-deadline:
			cancel()
			<-done
			t.Fatal("translation worker did not run")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	cancel()
	<-done
	m = f.srv.metadata(ctx, pr, &fightClub, renderOpts{})
	if m.Title != "Titre français" || fightClub.Title != "Fjord Harbor" {
		t.Fatalf("localized cache/canonical mutation %q %q", m.Title, fightClub.Title)
	}
}
func TestOverviewTranslationRunsOnDetailNotOnAList(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	var calls atomic.Int32
	f.srv.setDiscovery(&DiscoveryFeatures{OverviewTranslate: func(_ context.Context, _ *core.Title, lang string, detail bool) (string, string, bool) {
		if lang != "fr" || !detail {
			return "", "", false
		}
		calls.Add(1)
		return "Bonjour", "Slogan", true
	}})
	pr := &Request{User: &core.User{ID: 1, IsOwner: true}, Language: "fr"}
	title := fightClub
	listed := f.srv.metadata(context.Background(), pr, &title, renderOpts{})
	if calls.Load() != 0 || listed.Summary == "Bonjour" {
		t.Fatalf("list row called translation %d %q", calls.Load(), listed.Summary)
	}
	playing := f.srv.metadata(context.Background(), pr, &title, renderOpts{detail: true, playbackResponse: true})
	if calls.Load() != 0 || playing.Summary == "Bonjour" {
		t.Fatalf("playback response called translation %d %q", calls.Load(), playing.Summary)
	}
	opened := f.srv.metadata(context.Background(), pr, &title, renderOpts{detail: true})
	if calls.Load() != 1 || opened.Summary != "Bonjour" || opened.Tagline != "Slogan" {
		t.Fatalf("detail %d %q %q", calls.Load(), opened.Summary, opened.Tagline)
	}
}

func TestDiscoveryPlexRatingNormalizationAndStickyDismissal(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	ctx := context.Background()
	db := discoveryDB(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"Response": "True", "Ratings": []map[string]string{
			{"Source": "Internet Movie Database", "Value": "8.8/10"},
			{"Source": "Rotten Tomatoes", "Value": "92%"},
		}})
	}))
	defer upstream.Close()
	rs := ratings.New(db, ratings.Options{OMDbBaseURL: upstream.URL})
	if e := rs.SaveSettings(ctx, ratings.Settings{Enabled: true, Provider: "omdb", APIKey: "owner-key", Critic: "tomatoes", Audience: "imdb", CacheHours: 24}); e != nil {
		t.Fatal(e)
	}
	if _, e := rs.Refresh(ctx, &fightClub); e != nil {
		t.Fatal(e)
	}
	personal := personalize.NewDiscovery(db, f.catalog, f.srv.state(), nil)
	f.srv.setDiscovery((&discovery.Features{Ratings: rs, Personal: personal}).Frontend())
	pr := &Request{User: &core.User{ID: 1, IsOwner: true}}
	title := fightClub
	title.Rating, title.VoteCount = 8.4, 100
	for _, detail := range []bool{false, true} {
		md := f.srv.metadata(ctx, pr, &title, renderOpts{detail: detail})
		if md.Rating == nil || *md.Rating != 9.2 || md.RatingImage != "rottentomatoes://image.rating.ripe" ||
			md.AudienceRating == nil || *md.AudienceRating != 8.8 || md.AudienceRatingImage != "imdb://image.rating" || len(md.Rating_) != 3 {
			t.Fatalf("detail=%v: attributes %v %s / %v %s, Rating %+v", detail, md.Rating, md.RatingImage, md.AudienceRating, md.AudienceRatingImage, md.Rating_)
		}
	}
	if e := f.srv.discoveryRemoveContinue(ctx, pr, fightClub.Key); e != nil {
		t.Fatal(e)
	}
	if got := personal.FilterContinue(ctx, pr.User, []core.Title{fightClub}); len(got) != 0 {
		t.Fatal("sticky dismissal ignored")
	}
	other := &core.User{ID: 2}
	if got := personal.FilterContinue(ctx, other, []core.Title{fightClub}); len(got) != 1 {
		t.Fatal("dismissal crossed viewers")
	}
}

// Explicit backdrop dimensions must select a covering source, with independent
// validators so a previously cached smaller response cannot satisfy the request.
func TestDiscoveryBackdropResolutionValidator(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	var source bytes.Buffer
	if err := jpeg.Encode(&source, image.NewRGBA(image.Rect(0, 0, 3000, 1688)), &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(source.Bytes())
	}))
	defer upstream.Close()
	imageURL := func(path, size string) string { return upstream.URL + "/" + size + path }
	f.srv.setImages(newFixtureArtworkCache(1<<20, upstream.Client()))
	f.srv.setImageURL(imageURL)
	overlays := overlays.New(discoveryDB(t), overlays.Options{
		Images: artwork.NewImages(artwork.ImagesOptions{ImageURL: imageURL, HTTPClient: upstream.Client()}),
	})
	f.srv.setDiscovery((&discovery.Features{Overlays: overlays}).Frontend())
	artPath := discoveryArtworkURL(fightClub.Key, "backdrop", "version", "")
	for _, tc := range []struct {
		name string
		path func(string) string
	}{
		{"pms-art", func(query string) string { return artPath + "?" + query }},
		{"pms-art-transcode", func(query string) string {
			return "/photo/:/transcode?" + query + "&url=" + url.QueryEscape(artPath)
		}},
		{"legacy-discoveryPoster", func(query string) string {
			return "/library/metadata/" + fightClub.Key.String() + "/discoveryPoster/version?kind=backdrop&" + query
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			etag := ""
			for _, width := range []int{2688, 1920, 640} {
				path := tc.path("width=" + strconv.Itoa(width))
				request := f.request(t, "GET", path, map[string]string{"If-None-Match": etag})
				cfg, err := jpeg.DecodeConfig(bytes.NewReader(request.Body.Bytes()))
				if request.Code != 200 || err != nil || cfg.Width != width || cfg.Height != 1688*width/3000 {
					t.Fatalf("width %d: status %d, config %+v, decode %v", width, request.Code, cfg, err)
				}
				if next := request.Header().Get("ETag"); next == "" || next == etag {
					t.Fatalf("width %d: missing or reused ETag", width)
				} else {
					etag = next
				}
				cached := f.request(t, "GET", path, map[string]string{"If-None-Match": etag})
				if cached.Code != 304 {
					t.Fatal("lost conditional GET", cached.Code)
				}
				t.Logf("width %d: %d source bytes, %d served", width, source.Len(), request.Body.Len())
			}
			box := f.request(t, "GET", tc.path("width=1920&height=360"), nil)
			cfg, err := jpeg.DecodeConfig(bytes.NewReader(box.Body.Bytes()))
			// Height is the tighter constraint for this source.
			if box.Code != 200 || err != nil || cfg.Width != 3000*360/1688 || cfg.Height != 360 {
				t.Fatalf("fit within box: status %d, config %+v, decode %v", box.Code, cfg, err)
			}
			webp := f.request(t, "GET", tc.path("width=640&format=webp"), map[string]string{"X-Plex-Product": "Plex for Android"})
			cfg, format, err := image.DecodeConfig(bytes.NewReader(webp.Body.Bytes()))
			if webp.Code != 200 || err != nil || format != "webp" || cfg.Width != 640 || webp.Header().Get("Content-Type") != "image/webp" || webp.Header().Get("ETag") == etag {
				t.Fatalf("Android WebP: status %d, format %s, config %+v, decode %v", webp.Code, format, cfg, err)
			}
		})
	}
}
