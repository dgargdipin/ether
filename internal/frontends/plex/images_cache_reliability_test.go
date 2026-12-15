package plex

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

type stubStoredArtworkCatalog struct {
	frontend.Catalog
	memory      *frontend.Title // held without a row; nil means the key has a row
	cached      *frontend.Title
	cachedErr   error
	get         *frontend.Title
	getErr      error
	getCalls    int
	cachedCalls int
}

func (s *stubStoredArtworkCatalog) MemoryTitle(_ context.Context, _ frontend.RatingKey) (*frontend.Title, bool, error) {
	if s.memory != nil {
		return s.memory, false, nil
	}
	return nil, true, nil
}

func (s *stubStoredArtworkCatalog) CachedGet(_ context.Context, _ frontend.RatingKey) (*frontend.Title, error) {
	s.cachedCalls++
	return s.cached, s.cachedErr
}

func (s *stubStoredArtworkCatalog) Get(_ context.Context, _ frontend.RatingKey) (*frontend.Title, error) {
	s.getCalls++
	return s.get, s.getErr
}

func withPoster() *frontend.Title {
	return &frontend.Title{Key: fightClub.Key, Type: frontend.TypeMovie, Title: "Fight Club", PosterPath: "/pB8BM7pdSp6B6Ih7QZ4DrQ3PmJK.jpg"}
}

func TestRefreshingArtworkCatalogUsesVisibleCachedRowWithArtwork(t *testing.T) {
	stub := &stubStoredArtworkCatalog{cached: withPoster()}
	got, err := (&refreshingArtworkCatalog{Catalog: stub, element: "thumb"}).StoredTitle(context.Background(), fightClub.Key)
	if err != nil || got == nil || got.PosterPath != stub.cached.PosterPath {
		t.Fatalf("StoredTitle = %+v, %v", got, err)
	}
	if stub.cachedCalls != 1 || stub.getCalls != 0 {
		t.Fatalf("cachedCalls=%d getCalls=%d, want 1, 0 (no live refresh)", stub.cachedCalls, stub.getCalls)
	}
}

func TestRefreshingArtworkCatalogFallsBackToGetWithoutArtwork(t *testing.T) {
	bare := &frontend.Title{Key: fightClub.Key, Type: frontend.TypeMovie, Title: "Fight Club"}
	stub := &stubStoredArtworkCatalog{cached: bare, get: withPoster()}
	got, err := (&refreshingArtworkCatalog{Catalog: stub, element: "thumb"}).StoredTitle(context.Background(), fightClub.Key)
	if err != nil || got == nil || got.PosterPath == "" {
		t.Fatalf("StoredTitle = %+v, %v", got, err)
	}
	if stub.cachedCalls != 1 || stub.getCalls != 1 {
		t.Fatalf("cachedCalls=%d getCalls=%d, want 1, 1", stub.cachedCalls, stub.getCalls)
	}
}

// A row the catalogue's gates hide (unreleased, hidden season, adult) is not
// served from the cached read; Get makes the call and refuses it.
func TestRefreshingArtworkCatalogDoesNotAdmitHiddenRows(t *testing.T) {
	stub := &stubStoredArtworkCatalog{cached: withPoster(), cachedErr: frontend.ErrNotFound, getErr: frontend.ErrNotFound}
	got, err := (&refreshingArtworkCatalog{Catalog: stub, element: "thumb"}).StoredTitle(context.Background(), fightClub.Key)
	if !errors.Is(err, frontend.ErrNotFound) || got != nil {
		t.Fatalf("StoredTitle = %+v, %v; want ErrNotFound", got, err)
	}
	if stub.getCalls != 1 {
		t.Fatalf("getCalls = %d, want 1", stub.getCalls)
	}
}

// A search hit with no row is read from memory: neither Get nor the cached
// read may promote it.
func TestRefreshingArtworkCatalogKeepsSearchHitsUnpromoted(t *testing.T) {
	stub := &stubStoredArtworkCatalog{memory: withPoster()}
	got, err := (&refreshingArtworkCatalog{Catalog: stub, element: "thumb"}).StoredTitle(context.Background(), fightClub.Key)
	if err != nil || got == nil {
		t.Fatalf("StoredTitle = %+v, %v", got, err)
	}
	if stub.cachedCalls != 0 || stub.getCalls != 0 {
		t.Fatalf("cachedCalls=%d getCalls=%d, want 0, 0", stub.cachedCalls, stub.getCalls)
	}
}

func TestWithArtworkStampOnlyForIssuedStamp(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	title := fightClub
	issued := f.srv.stampedThumbURL(&title, imageStamp(&title))
	issuedStamp := issued[strings.LastIndexByte(issued, '/')+1:]
	marked := func(ts string) bool {
		ctx := f.srv.withArtworkStamp(context.Background(), &title, "thumb", ts)
		v, _ := ctx.Value(stampedArtworkKey{}).(bool)
		return v
	}
	for _, ts := range []string{"", "1", "1-p3", "not-the-stamp", "123"} {
		if marked(ts) {
			t.Errorf("stamp %q was granted 7-day freshness", ts)
		}
	}
	if !marked(issuedStamp) {
		t.Errorf("issued stamp %q was not granted 7-day freshness", issuedStamp)
	}
	if ctx := f.srv.withArtworkStamp(context.Background(), &title, "art", issuedStamp); ctx.Value(stampedArtworkKey{}) != nil && issuedStamp != imageStamp(&title) {
		t.Error("a thumb stamp was accepted for another element")
	}
}

// immutableImages is an image store that serves one PNG for every URL and
// reports every URL as immutable.
type immutableImages struct{ png []byte }

func (c immutableImages) Get(context.Context, string, time.Time) (*frontend.ArtworkRemoteImage, error) {
	return &frontend.ArtworkRemoteImage{Data: c.png, ContentType: "image/png"}, nil
}
func (immutableImages) RasterFormat(_ context.Context, data []byte, ct, _ string, _ time.Time) ([]byte, string, error) {
	return data, ct, nil
}
func (immutableImages) IsNotFound(error) bool      { return false }
func (immutableImages) IsImmutableURL(string) bool { return true }

// ownerArtworkMissingFile has an owner-artwork version but no image file.
type ownerArtworkMissingFile struct {
	frontend.Artwork
	version string
}

func (a ownerArtworkMissingFile) OwnerArtworkVersion(*frontend.Title, string) string {
	return a.version
}
func (ownerArtworkMissingFile) OwnerArtwork(context.Context, frontend.ArtworkRequest, string) ([]byte, string, error) {
	return nil, "", frontend.ErrNotFound
}

func stampedThumbCacheControl(t *testing.T, f *fixture) string {
	t.Helper()
	title := fightClub
	issued := f.srv.thumbURL(&title)
	rec := f.get(t, issued)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d", issued, rec.Code)
	}
	return rec.Header().Get("Cache-Control")
}

func TestStampedArtworkFreshnessAndOwnerFallback(t *testing.T) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 8, 12))); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		version string // owner-artwork version; "" means the title has none
		want    string
	}{
		{"provider artwork under its own stamp", "", stampedArtworkCacheControl},
		{"owner version but its file is missing", "owner-v1", "private, no-cache"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture()
			defer f.srv.Close()
			f.srv.setImages(immutableImages{png: buf.Bytes()})
			f.srv.mutateHost(func(h *frontend.Host) {
				h.Artwork = ownerArtworkMissingFile{version: tc.version}
			})
			if got := stampedThumbCacheControl(t, f); got != tc.want {
				t.Fatalf("Cache-Control = %q, want %q", got, tc.want)
			}
		})
	}
}

// originalImages serves a cached PNG for every URL except the TMDB original,
// which fails unless larger is set.
type originalImages struct {
	immutableImages
	large []byte
}

func (c originalImages) Get(ctx context.Context, u string, now time.Time) (*frontend.ArtworkRemoteImage, error) {
	if strings.Contains(u, "/t/p/original/") {
		if c.large == nil {
			return nil, errors.New("original unavailable")
		}
		return &frontend.ArtworkRemoteImage{Data: c.large, ContentType: "image/png"}, nil
	}
	return c.immutableImages.Get(ctx, u, now)
}

// When the sharper /original/ fetch fails and the smaller image is served, a
// valid stamped request must revalidate rather than pin the smaller image for
// seven days. With the original available the stamp keeps its 7-day freshness.
func TestStampedArtworkSmallerFallbackRevalidates(t *testing.T) {
	enc := func(w, h int) []byte {
		var buf bytes.Buffer
		if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, w, h))); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	// The selected w500 URL may be backed by a smaller cached rendition.
	small, large := enc(420, 600), enc(1000, 1500)
	cases := []struct {
		name, fit string
		imgs      originalImages
		wantCache string
		wantSize  image.Point
	}{
		{"original fetched for cover", "width=500&height=700&minSize=1&upscale=1", originalImages{immutableImages{png: small}, large}, stampedArtworkCacheControl, image.Pt(500, 750)},
		{"original fetched for fit", "width=500&height=700&minSize=0&upscale=0", originalImages{immutableImages{png: small}, large}, stampedArtworkCacheControl, image.Pt(466, 700)},
		{"original is smaller", "width=500&height=700&minSize=1&upscale=0", originalImages{immutableImages{png: small}, enc(300, 450)}, stampedArtworkCacheControl, image.Pt(420, 600)},
		{"original fetch fails", "width=500&height=700&minSize=1&upscale=1", originalImages{immutableImages{png: small}, nil}, "private, no-cache", image.Pt(500, 714)},
		{"small cover skips original", "width=120&height=180&minSize=1&upscale=1", originalImages{immutableImages{png: small}, nil}, stampedArtworkCacheControl, image.Pt(126, 180)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture()
			defer f.srv.Close()
			f.srv.setImages(tc.imgs)
			title := fightClub
			rec := f.get(t, f.srv.thumbURL(&title)+"?"+tc.fit, "X-Plex-Product", "Plex for Android (TV)")
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d", rec.Code)
			}
			if got := rec.Header().Get("Cache-Control"); got != tc.wantCache {
				t.Fatalf("Cache-Control = %q, want %q", got, tc.wantCache)
			}
			cfg, _, err := image.DecodeConfig(bytes.NewReader(rec.Body.Bytes()))
			if err != nil || image.Pt(cfg.Width, cfg.Height) != tc.wantSize {
				t.Fatalf("image = %d×%d, %v; want %v", cfg.Width, cfg.Height, err, tc.wantSize)
			}
		})
	}
}

func TestStampedThumbResolvesTitleOnce(t *testing.T) {
	for _, wrapped := range []bool{false, true} {
		f := newFixture()
		defer f.srv.Close()
		var buf bytes.Buffer
		if err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, 8, 12))); err != nil {
			t.Fatal(err)
		}
		f.srv.setImages(immutableImages{png: buf.Bytes()})
		title := fightClub
		stub := &stubStoredArtworkCatalog{Catalog: f.catalog, cached: &title, get: &title}
		f.srv.setCatalog(stub)
		target := f.srv.thumbURL(&title)
		if wrapped {
			target = "/photo/:/transcode?url=" + url.QueryEscape(target)
		}
		rec := f.get(t, target)
		if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != stampedArtworkCacheControl {
			t.Fatalf("wrapped=%v: status %d, cache %q", wrapped, rec.Code, rec.Header().Get("Cache-Control"))
		}
		if stub.cachedCalls != 1 || stub.getCalls != 0 {
			t.Fatalf("wrapped=%v: cached calls %d, live calls %d, want 1 and 0", wrapped, stub.cachedCalls, stub.getCalls)
		}
	}
}

func TestMissingRequestedPosterRefreshesPartialCachedTitle(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	cached := fightClub
	cached.PosterPath = ""
	title := fightClub
	stub := &stubStoredArtworkCatalog{Catalog: f.catalog, cached: &cached, get: &title}
	f.srv.setCatalog(stub)
	rec := f.get(t, "/library/metadata/"+title.Key.String()+"/thumb")
	if rec.Code != http.StatusOK || stub.cachedCalls != 1 || stub.getCalls != 1 {
		t.Fatalf("status %d, cached calls %d, live calls %d, want 200, 1, 1", rec.Code, stub.cachedCalls, stub.getCalls)
	}
}
