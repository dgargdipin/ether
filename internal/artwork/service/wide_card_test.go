package service

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/overlays"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

type spyDiscoveryOverlays struct {
	delegate          *overlays.Service
	rankedCalls       int
	rankedWideCalls   int
	rankedPosterCalls int
	rankedPosterRanks []int
	wideCardCalls     int
	lastWideBackdrop  []byte
	lastWideLogo      []byte
	lastWideTitle     string
}

func (s *spyDiscoveryOverlays) CustomPostersEnabled() bool { return s.delegate.CustomPostersEnabled() }

func (s *spyDiscoveryOverlays) Ranked(ctx context.Context, source []byte, rank int, wide bool, widths ...int) ([]byte, string, error) {
	s.rankedCalls++
	if wide {
		s.rankedWideCalls++
	}
	return s.delegate.Ranked(ctx, source, rank, wide, widths...)
}

func (s *spyDiscoveryOverlays) RankedPoster(ctx context.Context, source []byte, rank, width int) ([]byte, string, error) {
	s.rankedPosterCalls++
	s.rankedPosterRanks = append(s.rankedPosterRanks, rank)
	return s.delegate.RankedPoster(ctx, source, rank, width)
}

func (s *spyDiscoveryOverlays) WideCard(ctx context.Context, backdrop, logo []byte, title string, widths ...int) ([]byte, string, error) {
	s.wideCardCalls++
	s.lastWideBackdrop = append([]byte(nil), backdrop...)
	s.lastWideLogo = append([]byte(nil), logo...)
	s.lastWideTitle = title
	return s.delegate.WideCard(ctx, backdrop, logo, title, widths...)
}

func (s *spyDiscoveryOverlays) Paths(ctx context.Context, viewer *core.User, t *core.Title, lang string) (string, string) {
	return s.delegate.Paths(ctx, viewer, t, lang)
}

func (s *spyDiscoveryOverlays) WithSettingsSnapshot(ctx context.Context) context.Context {
	return s.delegate.WithSettingsSnapshot(ctx)
}

func (s *spyDiscoveryOverlays) WithArtworkPage(ctx context.Context, keys []core.RatingKey) (context.Context, error) {
	return s.delegate.WithArtworkPage(ctx, keys)
}

func (s *spyDiscoveryOverlays) WithTitlePage(ctx context.Context, viewer *core.User, titles []core.Title) (context.Context, error) {
	return s.delegate.WithTitlePage(ctx, viewer, titles)
}

func encodeSolidPNG(t *testing.T, w, h int, c color.NRGBA) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestReadWideCardCompositesBackdropAndLogo(t *testing.T) {
	ctx := context.Background()
	key := core.MovieKey(701)
	backdropPNG := encodeSolidPNG(t, 160, 90, color.NRGBA{R: 35, G: 110, B: 200, A: 255})
	logoPNG := encodeSolidPNG(t, 120, 40, color.NRGBA{R: 245, G: 45, B: 215, A: 255})

	catalog := storedArtwork{
		key: {
			Key:          key,
			Type:         core.TypeMovie,
			Title:        "Arrival",
			BackdropPath: "/back.png",
			LogoPath:     "/logo.png",
			Released:     time.Unix(1, 0),
		},
	}
	viewer := &core.User{ID: 7, IsOwner: true}
	images := newFixtureRemoteCache(1<<20, &http.Client{Transport: imageTransport(func(r *http.Request) (*http.Response, error) {
		body := backdropPNG
		if strings.HasSuffix(r.URL.Path, "/logo.png") {
			body = logoPNG
		}
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"image/png"}},
			Body:       io.NopCloser(bytes.NewReader(body)),
		}, nil
	})})

	spy := &spyDiscoveryOverlays{delegate: overlays.New(nil, overlays.Options{CacheDir: t.TempDir()})}
	source := Source{
		Catalog:    catalog,
		Visibility: experience.Visibility{Policy: &artworkPolicy{viewer: viewer}},
		Discovery:  &frontend.DiscoveryFeatures{Overlays: spy},
		Images:     images,
		ImageURL:   func(path, size string) string { return "https://fixture.invalid/" + size + path },
		Variants:   func(*core.Title, string) (*tmdb.Images, bool) { return nil, false },
	}
	req := frontend.ArtworkRequest{Viewer: viewer, Item: key}
	listed, _, err := source.List(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	var backdrop frontend.Image
	for _, img := range listed {
		if img.Kind == frontend.ImageBackdrop {
			backdrop = img
			break
		}
	}
	if backdrop.Path == "" {
		t.Fatal("backdrop missing from listing")
	}

	wrapped := frontend.WideCardArtwork(backdrop)
	data, ct, err := source.Read(ctx, req, wrapped, frontend.ArtworkTransform{})
	if err != nil || ct != "image/jpeg" {
		t.Fatalf("Read widecard with logo: ct=%s err=%v", ct, err)
	}
	if spy.wideCardCalls != 1 {
		t.Fatalf("wideCardCalls=%d, want 1", spy.wideCardCalls)
	}
	if !bytes.Equal(spy.lastWideBackdrop, backdropPNG) {
		t.Fatal("widecard did not receive authorized backdrop bytes")
	}
	if !bytes.Equal(spy.lastWideLogo, logoPNG) {
		t.Fatal("widecard did not receive authorized logo bytes")
	}
	if spy.lastWideTitle != "Arrival" {
		t.Fatalf("widecard title=%q, want Arrival", spy.lastWideTitle)
	}
	got, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if got.Bounds() != image.Rect(0, 0, 960, 540) {
		t.Fatalf("bounds=%v, want 960x540", got.Bounds())
	}
}

func TestReadWideCardFallsBackToTitleWithoutLogo(t *testing.T) {
	ctx := context.Background()
	key := core.MovieKey(702)
	backdropPNG := encodeSolidPNG(t, 160, 90, color.NRGBA{R: 40, G: 95, B: 160, A: 255})

	catalog := storedArtwork{
		key: {
			Key:          key,
			Type:         core.TypeMovie,
			Title:        "Blade Runner 2049",
			BackdropPath: "/back.png",
			Released:     time.Unix(1, 0),
		},
	}
	viewer := &core.User{ID: 7, IsOwner: true}
	images := newFixtureRemoteCache(1<<20, &http.Client{Transport: imageTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"image/png"}},
			Body:       io.NopCloser(bytes.NewReader(backdropPNG)),
		}, nil
	})})

	spy := &spyDiscoveryOverlays{delegate: overlays.New(nil, overlays.Options{CacheDir: t.TempDir()})}
	source := Source{
		Catalog:    catalog,
		Visibility: experience.Visibility{Policy: &artworkPolicy{viewer: viewer}},
		Discovery:  &frontend.DiscoveryFeatures{Overlays: spy},
		Images:     images,
		ImageURL:   func(path, size string) string { return "https://fixture.invalid/" + size + path },
		Variants:   func(*core.Title, string) (*tmdb.Images, bool) { return nil, false },
	}
	req := frontend.ArtworkRequest{Viewer: viewer, Item: key}
	listed, _, err := source.List(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	var backdrop frontend.Image
	for _, img := range listed {
		if img.Kind == frontend.ImageBackdrop {
			backdrop = img
			break
		}
	}
	if backdrop.Path == "" {
		t.Fatal("backdrop missing from listing")
	}

	wrapped := frontend.WideCardArtwork(backdrop)
	data, ct, err := source.Read(ctx, req, wrapped, frontend.ArtworkTransform{})
	if err != nil || ct != "image/jpeg" {
		t.Fatalf("Read widecard without logo: ct=%s err=%v", ct, err)
	}
	if spy.wideCardCalls != 1 {
		t.Fatalf("wideCardCalls=%d, want 1", spy.wideCardCalls)
	}
	if len(spy.lastWideLogo) != 0 {
		t.Fatalf("expected empty logo bytes, got %d", len(spy.lastWideLogo))
	}
	if spy.lastWideTitle != "Blade Runner 2049" {
		t.Fatalf("widecard title=%q, want Blade Runner 2049", spy.lastWideTitle)
	}
	got, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if got.Bounds() != image.Rect(0, 0, 960, 540) {
		t.Fatalf("bounds=%v, want 960x540", got.Bounds())
	}
}

func TestReadRankedPortraitInvokesUnifiedFullBleedRankedPoster(t *testing.T) {
	ctx := context.Background()
	key := core.MovieKey(703)
	posterPNG := encodeSolidPNG(t, 100, 150, color.NRGBA{R: 225, G: 165, B: 105, A: 255})

	catalog := storedArtwork{
		key: {
			Key:        key,
			Type:       core.TypeMovie,
			Title:      "Dune",
			PosterPath: "/poster.png",
			Released:   time.Unix(1, 0),
		},
	}
	viewer := &core.User{ID: 7, IsOwner: true}
	images := newFixtureRemoteCache(1<<20, &http.Client{Transport: imageTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"image/png"}},
			Body:       io.NopCloser(bytes.NewReader(posterPNG)),
		}, nil
	})})

	spy := &spyDiscoveryOverlays{delegate: overlays.New(nil, overlays.Options{CacheDir: t.TempDir()})}
	source := Source{
		Catalog:    catalog,
		Visibility: experience.Visibility{Policy: &artworkPolicy{viewer: viewer}},
		Discovery:  &frontend.DiscoveryFeatures{Overlays: spy},
		Images:     images,
		ImageURL:   func(path, size string) string { return "https://fixture.invalid/" + size + path },
		Variants:   func(*core.Title, string) (*tmdb.Images, bool) { return nil, false },
	}
	req := frontend.ArtworkRequest{Viewer: viewer, Item: key}
	listed, _, err := source.List(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	var poster frontend.Image
	for _, img := range listed {
		if img.Kind == frontend.ImagePoster {
			poster = img
			break
		}
	}
	if poster.Path == "" {
		t.Fatal("poster missing from listing")
	}

	for _, rank := range []int{1, 10} {
		rankedImg := frontend.RankedArtwork(poster, rank, false)
		data, ct, err := source.Read(ctx, req, rankedImg, frontend.ArtworkTransform{})
		if err != nil || ct != "image/jpeg" {
			t.Fatalf("Read ranked portrait %d: ct=%s err=%v", rank, ct, err)
		}
		got, _, err := image.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		if got.Bounds() != image.Rect(0, 0, 500, 750) {
			t.Fatalf("rank %d bounds=%v, want 500x750", rank, got.Bounds())
		}
		// Upper half preserves full-bleed bright poster rather than the old shrunk 41% layout.
		r, g, b, _ := got.At(250, 120).RGBA()
		if r < 200*257 || g < 140*257 || b > 130*257 {
			t.Fatalf("rank %d upper poster darkened: rgb=(%d,%d,%d)", rank, r>>8, g>>8, b>>8)
		}
	}
	if spy.rankedPosterCalls != 2 || spy.rankedCalls != 0 {
		t.Fatalf("expected 2 RankedPoster calls and 0 Ranked calls, got RankedPoster=%d Ranked=%d", spy.rankedPosterCalls, spy.rankedCalls)
	}
	if len(spy.rankedPosterRanks) != 2 || spy.rankedPosterRanks[0] != 1 || spy.rankedPosterRanks[1] != 10 {
		t.Fatalf("rankedPosterRanks=%v, want [1 10]", spy.rankedPosterRanks)
	}
}
