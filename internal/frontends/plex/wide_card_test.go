package plex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

type wideCardCall struct {
	backdrop []byte
	logo     []byte
	title    string
	widths   []int
}

type recordingWideCardOverlays struct {
	mu    sync.Mutex
	calls []wideCardCall
	out   []byte
	ct    string
	err   error
}

func (o *recordingWideCardOverlays) CustomPostersEnabled() bool { return false }

func (o *recordingWideCardOverlays) Ranked(context.Context, []byte, int, bool, ...int) ([]byte, string, error) {
	return nil, "", frontend.ErrNotFound
}

func (o *recordingWideCardOverlays) RankedPoster(context.Context, []byte, int, int) ([]byte, string, error) {
	return nil, "", frontend.ErrNotFound
}

func (o *recordingWideCardOverlays) WideCard(_ context.Context, backdrop, logo []byte, title string, widths ...int) ([]byte, string, error) {
	o.mu.Lock()
	o.calls = append(o.calls, wideCardCall{
		backdrop: append([]byte(nil), backdrop...),
		logo:     append([]byte(nil), logo...),
		title:    title,
		widths:   append([]int(nil), widths...),
	})
	out, ct, err := o.out, o.ct, o.err
	o.mu.Unlock()
	if err != nil {
		return nil, "", err
	}
	return out, ct, nil
}

func (o *recordingWideCardOverlays) Paths(context.Context, *core.User, *core.Title, string) (string, string) {
	return "", ""
}

func (o *recordingWideCardOverlays) WithSettingsSnapshot(ctx context.Context) context.Context {
	return ctx
}

func (o *recordingWideCardOverlays) WithArtworkPage(ctx context.Context, _ []core.RatingKey) (context.Context, error) {
	return ctx, nil
}

func (o *recordingWideCardOverlays) WithTitlePage(ctx context.Context, _ *core.User, _ []core.Title) (context.Context, error) {
	return ctx, nil
}

func (o *recordingWideCardOverlays) recorded() []wideCardCall {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]wideCardCall(nil), o.calls...)
}

func (o *recordingWideCardOverlays) reset() {
	o.mu.Lock()
	o.calls = nil
	o.mu.Unlock()
}

func solidWideCardJPEG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

func TestWideCardURLsAndCleanBackdropOptOut(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()

	fjord := core.Title{
		Key:          core.MovieKey(91001),
		Type:         core.TypeMovie,
		Title:        "Fjord Harbor",
		Year:         2024,
		Released:     time.Date(2024, 5, 10, 0, 0, 0, 0, time.UTC),
		PosterPath:   "/fjord-poster.jpg",
		BackdropPath: "/fjord-backdrop.jpg",
		LogoPath:     "/fjord-logo.png",
		UpdatedAt:    time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC),
	}
	alpine := core.Title{
		Key:          core.MovieKey(91002),
		Type:         core.TypeMovie,
		Title:        "Alpine Express",
		Year:         2025,
		Released:     time.Date(2025, 3, 12, 0, 0, 0, 0, time.UTC),
		PosterPath:   "/alpine-poster.jpg",
		BackdropPath: "/alpine-backdrop.jpg",
		UpdatedAt:    time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC),
	}
	f.catalog.titles[fjord.Key] = fjord
	f.catalog.titles[alpine.Key] = alpine

	overlays := &recordingWideCardOverlays{
		out: solidWideCardJPEG(t, 160, 90, color.RGBA{R: 12, G: 210, B: 245, A: 255}),
		ct:  "image/jpeg",
	}
	f.srv.setDiscovery(&frontend.DiscoveryFeatures{Overlays: overlays})

	wideRow := core.Hub{ID: "row.wide", Title: "Wide Showcase", Type: core.TypeMovie, Items: []core.Title{fjord}, Promoted: true}
	cleanRow := core.Hub{ID: "row.clean", Title: "Clean Showcase", Type: core.TypeMovie, Items: []core.Title{alpine}, Promoted: true}
	heroRow := core.Hub{ID: "row.hero", Title: "Hero Showcase", Type: core.TypeMovie, Items: []core.Title{fjord}, Promoted: true}
	heroCleanRow := core.Hub{ID: "row.hero.clean", Title: "Clean Hero", Type: core.TypeMovie, Items: []core.Title{alpine}, Promoted: true}
	f.srv.setRecommender(presentLayout{
		fakeRecommender: &fakeRecommender{
			home:    []core.Hub{wideRow, cleanRow, heroRow, heroCleanRow},
			section: map[core.MediaType][]core.Hub{core.TypeMovie: {wideRow, cleanRow, heroRow, heroCleanRow}},
		},
		order: []string{wideRow.ID, cleanRow.ID, heroRow.ID, heroCleanRow.ID},
		stamp: "wide-card-layout",
		present: map[string]core.RowPresentation{
			wideRow.ID:      {Layout: core.RowStyleWide},
			cleanRow.ID:     {Layout: core.RowStyleWide, CleanBackdrop: true},
			heroRow.ID:      {Layout: core.RowStyleHero},
			heroCleanRow.ID: {Layout: core.RowStyleHero, CleanBackdrop: true},
		},
	})

	decode := func(t *testing.T, body []byte) model.MediaContainer {
		t.Helper()
		var wire struct{ MediaContainer model.MediaContainer }
		if err := json.Unmarshal(body, &wire); err != nil {
			t.Fatalf("decode response: %v: %s", err, string(body))
		}
		return wire.MediaContainer
	}

	assertHasWideCard := func(t *testing.T, label string, item model.Metadata) {
		t.Helper()
		wantParam := wideCardImageParam + "=1"
		for _, field := range []struct {
			name, val string
		}{
			{"thumb", item.Thumb},
			{"art", item.Art},
			{"coverArt", imageURL(item, "coverArt")},
			{"coverPoster", imageURL(item, "coverPoster")},
			{"background", imageURL(item, "background")},
		} {
			if !strings.Contains(field.val, wantParam) {
				t.Fatalf("%s: %s=%q, want %s", label, field.name, field.val, wantParam)
			}
		}
	}

	assertHeroWideBackdropOnly := func(t *testing.T, label string, item model.Metadata) {
		t.Helper()
		wantParam := wideCardImageParam + "=1"
		for _, field := range []struct {
			name, val string
		}{
			{"art", item.Art},
			{"background", imageURL(item, "background")},
		} {
			if !strings.Contains(field.val, wantParam) {
				t.Fatalf("%s: %s=%q, want %s", label, field.name, field.val, wantParam)
			}
		}
		for _, field := range []struct {
			name, val string
		}{
			{"thumb", item.Thumb},
			{"coverPoster", imageURL(item, "coverPoster")},
		} {
			if strings.Contains(field.val, wantParam) {
				t.Fatalf("%s: portrait %s=%q must not include %s", label, field.name, field.val, wantParam)
			}
		}
	}

	assertNoWideCard := func(t *testing.T, label string, item model.Metadata) {
		t.Helper()
		wantParam := wideCardImageParam + "=1"
		for _, field := range []struct {
			name, val string
		}{
			{"thumb", item.Thumb},
			{"art", item.Art},
			{"coverArt", imageURL(item, "coverArt")},
			{"coverPoster", imageURL(item, "coverPoster")},
			{"background", imageURL(item, "background")},
		} {
			if strings.Contains(field.val, wantParam) {
				t.Fatalf("%s: %s=%q must not include %s", label, field.name, field.val, wantParam)
			}
		}
	}

	atvHeaders := []string{"Accept", "application/json", "X-Plex-Product", "Plex for Apple TV", "X-Plex-Platform", "tvOS"}
	paths := []string{
		"/hubs?excludeContinueWatching=1",
		"/hubs/promoted?contentDirectoryID=1&pinnedContentDirectoryID=1,2&excludeContinueWatching=1",
		"/hubs/sections/1",
	}

	for _, path := range paths {
		t.Run("AppleTV "+path, func(t *testing.T) {
			rec := f.get(t, path, atvHeaders...)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s: status %d: %s", path, rec.Code, rec.Body.String())
			}
			mc := decode(t, rec.Body.Bytes())
			if len(mc.Hub) != 4 {
				t.Fatalf("GET %s: got %d hubs, want 4: %+v", path, len(mc.Hub), mc.Hub)
			}

			gotWide, gotClean, gotHero, gotHeroClean := mc.Hub[0], mc.Hub[1], mc.Hub[2], mc.Hub[3]
			if !strings.HasPrefix(gotWide.HubIdentifier, wideRow.ID) || len(gotWide.Metadata) != 1 {
				t.Fatalf("unexpected wide hub: %+v", gotWide)
			}
			if strings.Contains(gotWide.Key, cleanBackdropShelfParam+"=1") || strings.Contains(gotWide.HubKey, cleanBackdropShelfParam+"=1") {
				t.Fatalf("default wide hub must not emit %s: key=%q hubKey=%q", cleanBackdropShelfParam, gotWide.Key, gotWide.HubKey)
			}
			assertHasWideCard(t, path+" wide initial", gotWide.Metadata[0])

			if !strings.HasPrefix(gotClean.HubIdentifier, cleanRow.ID) || len(gotClean.Metadata) != 1 {
				t.Fatalf("unexpected clean wide hub: %+v", gotClean)
			}
			if !strings.Contains(gotClean.Key, cleanBackdropShelfParam+"=1") || !strings.Contains(gotClean.HubKey, cleanBackdropShelfParam+"=1") {
				t.Fatalf("clean wide hub must emit %s=1 on key and hubKey: key=%q hubKey=%q", cleanBackdropShelfParam, gotClean.Key, gotClean.HubKey)
			}
			assertNoWideCard(t, path+" clean wide initial", gotClean.Metadata[0])

			if !strings.HasPrefix(gotHero.HubIdentifier, heroRow.ID) || len(gotHero.Metadata) != 1 {
				t.Fatalf("unexpected hero hub: %+v", gotHero)
			}
			if gotHero.Style != "hero" {
				t.Fatalf("hero hub style=%q, want hero", gotHero.Style)
			}
			assertHeroWideBackdropOnly(t, path+" hero", gotHero.Metadata[0])

			if !strings.HasPrefix(gotHeroClean.HubIdentifier, heroCleanRow.ID) || len(gotHeroClean.Metadata) != 1 {
				t.Fatalf("unexpected clean hero hub: %+v", gotHeroClean)
			}
			if gotHeroClean.Style != "hero" {
				t.Fatalf("clean hero hub style=%q, want hero", gotHeroClean.Style)
			}
			assertNoWideCard(t, path+" clean hero", gotHeroClean.Metadata[0])

			// Refresh via HubKey preserves wideCard=1 for default Wide and omits it for etherClean=1.
			wideRefresh := f.get(t, gotWide.HubKey, atvHeaders...)
			if wideRefresh.Code != http.StatusOK {
				t.Fatalf("refresh wide %s: status %d: %s", gotWide.HubKey, wideRefresh.Code, wideRefresh.Body.String())
			}
			wmc := decode(t, wideRefresh.Body.Bytes())
			if len(wmc.Metadata) != 1 {
				t.Fatalf("refresh wide: expected 1 item, got %+v", wmc.Metadata)
			}
			assertHasWideCard(t, path+" wide refresh", wmc.Metadata[0])

			cleanRefresh := f.get(t, gotClean.HubKey, atvHeaders...)
			if cleanRefresh.Code != http.StatusOK {
				t.Fatalf("refresh clean %s: status %d: %s", gotClean.HubKey, cleanRefresh.Code, cleanRefresh.Body.String())
			}
			cmc := decode(t, cleanRefresh.Body.Bytes())
			if len(cmc.Metadata) != 1 {
				t.Fatalf("refresh clean: expected 1 item, got %+v", cmc.Metadata)
			}
			assertNoWideCard(t, path+" clean wide refresh", cmc.Metadata[0])
		})
	}

	// Portrait-only web-bundle client (Plex Web) keeps Wide rows portrait with no wideCard=1,
	// while Hero rows use wideCard=1 on their hero backdrop unless CleanBackdrop is set.
	webHeaders := []string{"Accept", "application/json", "X-Plex-Product", "Plex Web", "X-Plex-Platform", "Chrome"}
	webRec := f.get(t, "/hubs?excludeContinueWatching=1", webHeaders...)
	if webRec.Code != http.StatusOK {
		t.Fatalf("Plex Web /hubs: status %d: %s", webRec.Code, webRec.Body.String())
	}
	webMC := decode(t, webRec.Body.Bytes())
	if len(webMC.Hub) != 4 {
		t.Fatalf("Plex Web /hubs: got %d hubs, want 4", len(webMC.Hub))
	}
	webWide, webHero, webHeroClean := webMC.Hub[0], webMC.Hub[2], webMC.Hub[3]
	if len(webWide.Metadata) != 1 || !strings.Contains(webWide.Metadata[0].Thumb, "/thumb/") || webWide.Metadata[0].Thumb == webWide.Metadata[0].Art {
		t.Fatalf("Plex Web wide row expected portrait thumb, got %+v", webWide.Metadata)
	}
	assertNoWideCard(t, "Plex Web wide initial", webWide.Metadata[0])
	assertHeroWideBackdropOnly(t, "Plex Web hero initial", webHero.Metadata[0])
	assertNoWideCard(t, "Plex Web clean hero initial", webHeroClean.Metadata[0])
}

func TestServeWideCardArtworkDirectAndTranscode(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()

	fjord := core.Title{
		Key:          core.MovieKey(91011),
		Type:         core.TypeMovie,
		Title:        "Fjord Harbor",
		Year:         2024,
		Released:     time.Date(2024, 5, 10, 0, 0, 0, 0, time.UTC),
		PosterPath:   "/fjord-poster.jpg",
		BackdropPath: "/fjord-backdrop.jpg",
		LogoPath:     "/fjord-logo.png",
		UpdatedAt:    time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC),
	}
	alpine := core.Title{
		Key:          core.MovieKey(91012),
		Type:         core.TypeMovie,
		Title:        "Alpine Express",
		Year:         2025,
		Released:     time.Date(2025, 3, 12, 0, 0, 0, 0, time.UTC),
		PosterPath:   "/alpine-poster.jpg",
		BackdropPath: "/alpine-backdrop.jpg",
		UpdatedAt:    time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC),
	}
	f.catalog.titles[fjord.Key] = fjord
	f.catalog.titles[alpine.Key] = alpine

	compositeJPEG := solidWideCardJPEG(t, 160, 90, color.RGBA{R: 12, G: 210, B: 245, A: 255})
	overlays := &recordingWideCardOverlays{
		out: compositeJPEG,
		ct:  "image/jpeg",
	}
	f.srv.setDiscovery(&frontend.DiscoveryFeatures{Overlays: overlays})
	f.srv.bindHost(frontend.Host{Artwork: FrontendArtwork{Server: f.srv}})

	atvHeaders := []string{"X-Plex-Product", "Plex for Apple TV", "X-Plex-Platform", "tvOS"}
	fjordBase := "/library/metadata/" + fjord.Key.String() + "/art/1700000000"
	fjordWide := fjordBase + "?wideCard=1"
	alpineWide := "/library/metadata/" + alpine.Key.String() + "/art/1700000000?wideCard=1"

	// Baseline clean backdrop responses for comparison.
	cleanDirect := f.get(t, fjordBase, atvHeaders...)
	if cleanDirect.Code != http.StatusOK || len(cleanDirect.Body.Bytes()) == 0 {
		t.Fatalf("clean direct backdrop: status=%d len=%d", cleanDirect.Code, cleanDirect.Body.Len())
	}
	cleanTranscode := f.get(t, "/photo/:/transcode?width=480&url="+url.QueryEscape(fjordBase), atvHeaders...)
	if cleanTranscode.Code != http.StatusOK || len(cleanTranscode.Body.Bytes()) == 0 {
		t.Fatalf("clean transcode backdrop: status=%d len=%d", cleanTranscode.Code, cleanTranscode.Body.Len())
	}

	// Direct wideCard=1 with logo invokes WideCard with backdrop, logo, and title.
	direct := f.get(t, fjordWide, atvHeaders...)
	if direct.Code != http.StatusOK {
		t.Fatalf("direct wideCard: status=%d body=%s", direct.Code, direct.Body.String())
	}
	if !bytes.Equal(direct.Body.Bytes(), compositeJPEG) {
		t.Fatalf("direct wideCard did not return composited image")
	}
	if vary := strings.Join(direct.Header().Values("Vary"), ", "); !strings.Contains(vary, "X-Plex-Product") || !strings.Contains(vary, "X-Plex-Platform") || !strings.Contains(vary, "X-Plex-Token") {
		t.Fatalf("direct wideCard Vary=%q, want product/platform/token", vary)
	}
	calls := overlays.recorded()
	if len(calls) != 1 {
		t.Fatalf("expected 1 WideCard call, got %d", len(calls))
	}
	if len(calls[0].backdrop) == 0 || len(calls[0].logo) == 0 || calls[0].title != "Fjord Harbor" {
		t.Fatalf("direct WideCard call = backdrop:%d logo:%d title:%q, want non-empty backdrop+logo and title Fjord Harbor",
			len(calls[0].backdrop), len(calls[0].logo), calls[0].title)
	}
	if len(calls[0].widths) != 1 || calls[0].widths[0] != 960 {
		t.Fatalf("direct WideCard widths = %v, want [960]", calls[0].widths)
	}

	// Direct wideCard=1 without a clearLogo still passes backdrop + title (empty logo triggers typography fallback).
	overlays.reset()
	noLogo := f.get(t, alpineWide, atvHeaders...)
	if noLogo.Code != http.StatusOK || !bytes.Equal(noLogo.Body.Bytes(), compositeJPEG) {
		t.Fatalf("direct wideCard without logo: status=%d match=%t", noLogo.Code, bytes.Equal(noLogo.Body.Bytes(), compositeJPEG))
	}
	calls = overlays.recorded()
	if len(calls) != 1 || len(calls[0].backdrop) == 0 || len(calls[0].logo) != 0 || calls[0].title != "Alpine Express" {
		t.Fatalf("no-logo WideCard call = %+v, want backdrop + empty logo + title Alpine Express", calls)
	}

	// /photo/:/transcode forwards wideCard=1 and target width to WideCard.
	overlays.reset()
	transcodeURL := "/photo/:/transcode?width=480&url=" + url.QueryEscape(fjordWide)
	transcoded := f.get(t, transcodeURL, atvHeaders...)
	if transcoded.Code != http.StatusOK {
		t.Fatalf("transcode wideCard: status=%d body=%s", transcoded.Code, transcoded.Body.String())
	}
	if bytes.Equal(transcoded.Body.Bytes(), cleanTranscode.Body.Bytes()) {
		t.Fatalf("transcode wideCard returned clean backdrop instead of composite")
	}
	if _, _, err := image.Decode(bytes.NewReader(transcoded.Body.Bytes())); err != nil {
		t.Fatalf("transcode wideCard returned invalid image: %v", err)
	}
	calls = overlays.recorded()
	if len(calls) != 1 || len(calls[0].backdrop) == 0 || len(calls[0].logo) == 0 || calls[0].title != "Fjord Harbor" || len(calls[0].widths) != 1 || calls[0].widths[0] != 480 {
		t.Fatalf("transcode WideCard call = %+v", calls)
	}

	// Oversized width (> 4000) is rejected with 404.
	oversized := f.get(t, "/photo/:/transcode?width=4001&url="+url.QueryEscape(fjordWide), atvHeaders...)
	if oversized.Code != http.StatusNotFound {
		t.Fatalf("oversized wideCard status=%d, want 404", oversized.Code)
	}

	// Fallback to clean backdrop when Overlays returns an error.
	overlays.err = errors.New("composite failed")
	errDirect := f.get(t, fjordWide, atvHeaders...)
	if errDirect.Code != http.StatusOK || !bytes.Equal(errDirect.Body.Bytes(), cleanDirect.Body.Bytes()) {
		t.Fatalf("error fallback direct: status=%d match=%t", errDirect.Code, bytes.Equal(errDirect.Body.Bytes(), cleanDirect.Body.Bytes()))
	}
	errTranscode := f.get(t, transcodeURL, atvHeaders...)
	if errTranscode.Code != http.StatusOK || !bytes.Equal(errTranscode.Body.Bytes(), cleanTranscode.Body.Bytes()) {
		t.Fatalf("error fallback transcode: status=%d match=%t", errTranscode.Code, bytes.Equal(errTranscode.Body.Bytes(), cleanTranscode.Body.Bytes()))
	}

	// Fallback to clean backdrop when Overlays is absent.
	f.srv.setDiscovery(nil)
	nilDirect := f.get(t, fjordWide, atvHeaders...)
	if nilDirect.Code != http.StatusOK || !bytes.Equal(nilDirect.Body.Bytes(), cleanDirect.Body.Bytes()) {
		t.Fatalf("nil overlays fallback direct: status=%d match=%t", nilDirect.Code, bytes.Equal(nilDirect.Body.Bytes(), cleanDirect.Body.Bytes()))
	}
	nilTranscode := f.get(t, transcodeURL, atvHeaders...)
	if nilTranscode.Code != http.StatusOK || !bytes.Equal(nilTranscode.Body.Bytes(), cleanTranscode.Body.Bytes()) {
		t.Fatalf("nil overlays fallback transcode: status=%d match=%t", nilTranscode.Code, bytes.Equal(nilTranscode.Body.Bytes(), cleanTranscode.Body.Bytes()))
	}
}

func TestServeWideCardArtworkTier1TitledBackdrop(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()

	fjord := core.Title{
		Key:          core.MovieKey(91021),
		Type:         core.TypeMovie,
		Title:        "Fjord Harbor",
		Year:         2024,
		Released:     time.Date(2024, 5, 10, 0, 0, 0, 0, time.UTC),
		PosterPath:   "/fjord-poster.jpg",
		BackdropPath: "/fjord-backdrop.jpg",
		LogoPath:     "/fjord-logo.png",
		UpdatedAt:    time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC),
	}
	f.catalog.titles[fjord.Key] = fjord

	compositeJPEG := solidWideCardJPEG(t, 160, 90, color.RGBA{R: 12, G: 210, B: 245, A: 255})
	overlays := &recordingWideCardOverlays{
		out: compositeJPEG,
		ct:  "image/jpeg",
	}
	f.srv.setDiscovery(&frontend.DiscoveryFeatures{Overlays: overlays})
	f.srv.bindHost(frontend.Host{Artwork: FrontendArtwork{
		Server: f.srv,
		CachedVariants: func(title *frontend.Title, _ string) (*frontend.ArtworkImages, bool) {
			if title == nil || title.Key != fjord.Key {
				return nil, false
			}
			return &frontend.ArtworkImages{
				Backdrops: []core.ArtworkImageFile{
					{FilePath: "/fjord-backdrop.jpg", Width: 1920, Height: 1080, ISO639: ""},
					{FilePath: "/fjord-titled-en.jpg", Width: 1920, Height: 1080, ISO639: "en", VoteAvg: 7.0},
				},
			}, true
		},
	}})

	fjordWide := "/library/metadata/" + fjord.Key.String() + "/art/1700000000?wideCard=1"

	// English viewer hits Tier 1 titled backdrop directly without calling Overlays.WideCard.
	enRec := f.get(t, fjordWide, "X-Plex-Product", "Plex for Apple TV", "X-Plex-Platform", "tvOS", "X-Plex-Language", "en-US")
	if enRec.Code != http.StatusOK || len(enRec.Body.Bytes()) == 0 {
		t.Fatalf("en wideCard: status=%d len=%d", enRec.Code, enRec.Body.Len())
	}
	if bytes.Equal(enRec.Body.Bytes(), compositeJPEG) {
		t.Fatal("en wideCard unexpectedly returned Tier 2 composite instead of Tier 1 titled backdrop")
	}
	if calls := overlays.recorded(); len(calls) != 0 {
		t.Fatalf("Overlays.WideCard called %d times on Tier 1 hit, want 0", len(calls))
	}

	// French viewer has no French titled backdrop and falls back to Tier 2 composite.
	frRec := f.get(t, fjordWide, "X-Plex-Product", "Plex for Apple TV", "X-Plex-Platform", "tvOS", "X-Plex-Language", "fr-CA")
	if frRec.Code != http.StatusOK || !bytes.Equal(frRec.Body.Bytes(), compositeJPEG) {
		t.Fatalf("fr wideCard fallback: status=%d match=%t", frRec.Code, bytes.Equal(frRec.Body.Bytes(), compositeJPEG))
	}
	if calls := overlays.recorded(); len(calls) != 1 {
		t.Fatalf("Overlays.WideCard called %d times on fr fallback, want 1", len(calls))
	}
}
