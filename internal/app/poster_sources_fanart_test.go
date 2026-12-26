package app

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/fanart"
	"github.com/braedonsaunders/ether/internal/overlays"
	"github.com/braedonsaunders/ether/internal/safefetch"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestFanartUsesExistingPosterOrderAndFallback(t *testing.T) {
	t.Setenv(fanart.APIKeyEnv, "")
	db, err := store.OpenMemory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	settings := config.Catalog{FanartKey: "test-personal-key"}
	cat, err := catalog.New(db, nil, settings, nil, catalog.WithStartupContext(t.Context()))
	if err != nil {
		t.Fatal(err)
	}
	var requestsMu sync.Mutex
	var requests []string
	poster := image.NewRGBA(image.Rect(0, 0, 200, 300))
	poster.SetRGBA(0, 0, color.RGBA{R: 250, A: 255})
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, poster, nil); err != nil {
		t.Fatal(err)
	}
	encodeSolid := func(fill color.RGBA) []byte {
		t.Helper()
		img := image.NewRGBA(poster.Bounds())
		draw.Draw(img, img.Bounds(), image.NewUniform(fill), image.Point{}, draw.Src)
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, img, nil); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	const chosen = "/fanart/movies/603/movieposter/chosen.jpg"
	pinned := encodeSolid(color.RGBA{G: 240, A: 255})
	uploaded := encodeSolid(color.RGBA{B: 240, A: 255})
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestsMu.Lock()
		requests = append(requests, r.URL.Path)
		requestsMu.Unlock()
		switch r.URL.Path {
		case "/movies/603":
			if r.Header.Get("client-key") != "test-personal-key" {
				t.Error("missing personal key")
			}
			_, _ = fmt.Fprintf(w, `{"movieposter":[{"url":"https://assets.fanart.tv/fanart/movies/603/movieposter/matrix.jpg","lang":"en","likes":"10"},{"url":"https://assets.fanart.tv%s","lang":"en","likes":"1"}]}`, chosen)
		case "/fanart/movies/603/movieposter/matrix.jpg", "/tmdb.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(encoded.Bytes())
		case chosen:
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(pinned)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	// Exercise the guarded image store with the fixture certificate and bytes.
	client := *upstream.Client()
	transport := client.Transport.(*http.Transport).Clone()
	transport.TLSClientConfig.ServerName = "example.com"
	client.Transport = transport
	guard := &safefetch.Guard{
		LookupIP: func(_ context.Context, host string) ([]netip.Addr, error) {
			if host != "assets.fanart.tv" {
				return nil, fmt.Errorf("unexpected image host %q", host)
			}
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		},
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, upstream.Listener.Addr().String())
		},
	}
	// Fanart APIs use the normal public TLS client. The HTTP fixture transport
	// server below isolates that API from the TLS exercise for artwork.
	api := httptest.NewServer(upstream.Config.Handler)
	defer api.Close()
	cat.MetadataSources().Register(fanart.NewCatalogSource(func() config.Catalog { return settings }, fanart.WithBaseURL(api.URL)))
	a := &App{catalog: cat}
	order := []string{"tmdb", "fanart"}
	hasUpload := false
	a.images = artwork.NewImages(artwork.ImagesOptions{
		HTTPClient: &client,
		Guard:      guard,
		Posters:    func() config.Posters { return config.Posters{Order: order} },
		OtherPoster: func(ctx context.Context, source string, title *core.Title, path string, width int) ([]byte, string, error) {
			if source == "owner" && hasUpload {
				return uploaded, "image/jpeg", nil
			}
			return a.readRegisteredPoster(ctx, source, title, path, width)
		},
		ImageURL: func(path, _ string) string { return upstream.URL + path },
	})
	t.Cleanup(a.images.Close)

	assertSource := func(id int64, want string) {
		t.Helper()
		title := &core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, IDs: core.IDs{TMDB: id}}
		result, err := a.images.GetPosterForStudio(t.Context(), title, "/tmdb.jpg", "", 200, nil)
		if err != nil || result.Source != want || !bytes.Equal(result.Data, encoded.Bytes()) {
			t.Fatalf("poster for %d = %q (%d bytes), %v, want %q", id, result.Source, len(result.Data), err, want)
		}
	}
	assertSource(603, "tmdb")
	order = []string{"fanart", "tmdb"}
	assertSource(603, "fanart")
	assertSource(604, "tmdb")
	settings.FanartDisabled = true
	assertSource(605, "tmdb")

	requestsMu.Lock()
	gotRequests := slices.Clone(requests)
	requestsMu.Unlock()
	wantRequests := []string{"/tmdb.jpg", "/movies/603", "/fanart/movies/603/movieposter/matrix.jpg", "/movies/604"}
	if !slices.Equal(gotRequests, wantRequests) {
		t.Fatalf("upstream requests = %v, want %v", gotRequests, wantRequests)
	}

	settings.FanartDisabled = false
	studio := overlays.New(db, overlays.Options{Images: a.images})
	t.Cleanup(studio.Close)
	ctx := t.Context()
	if err := studio.SaveSettings(ctx, overlays.Settings{Enabled: true, Details: true}); err != nil {
		t.Fatal(err)
	}
	title := &core.Title{Key: core.MovieKey(603), Type: core.TypeMovie, IDs: core.IDs{TMDB: 603}, PosterPath: "/tmdb.jpg", Year: 1999}
	if err := studio.SaveArtwork(ctx, title.Key, overlays.Artwork{PinnedPoster: "https://assets.fanart.tv" + chosen}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		order      []string
		hasUpload  bool
		wantUpload bool
	}{
		{name: "TMDB first", order: []string{"tmdb", "fanart"}},
		{name: "Fanart first", order: []string{"fanart", "tmdb"}},
		{name: "owner first", order: []string{"owner", "fanart", "tmdb"}, hasUpload: true, wantUpload: true},
		{name: "owner follows catalogue", order: []string{"tmdb", "owner", "fanart"}, hasUpload: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			order, hasUpload = tc.order, tc.hasUpload
			data, _, err := studio.Poster(ctx, &core.User{ID: 1, IsOwner: true}, title, "en")
			if err != nil {
				t.Fatal(err)
			}
			render, err := jpeg.Decode(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			r, g, b, _ := render.At(render.Bounds().Dx()/2, render.Bounds().Dy()/2).RGBA()
			if r > 8000 || tc.wantUpload && (b < 45000 || g > 8000) || !tc.wantUpload && (g < 45000 || b > 8000) {
				t.Fatalf("rendered center RGB = (%d, %d, %d), want upload=%t", r, g, b, tc.wantUpload)
			}
		})
	}
}
