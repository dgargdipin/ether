package plex

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/HugoSmits86/nativewebp"

	"github.com/braedonsaunders/ether/internal/artwork"
	artworkservice "github.com/braedonsaunders/ether/internal/artwork/service"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type musicCoverFixture struct {
	artworkservice.Source
	gif  []byte
	webp []byte
}

func (a musicCoverFixture) List(_ context.Context, req frontend.ArtworkRequest) ([]frontend.Image, bool, error) {
	switch req.Item {
	case kindMusicAlbum().Key:
		return []frontend.Image{
			{Kind: frontend.ImagePoster, Path: "broken"},
			{Kind: frontend.ImagePoster, Path: "alternate"},
		}, true, nil
	case kindMusicArtist().Key:
		if len(a.webp) == 0 {
			return nil, true, nil
		}
		return []frontend.Image{
			{Kind: frontend.ImagePoster, Path: "webp-cover"},
		}, true, nil
	default:
		return nil, true, nil
	}
}

func (a musicCoverFixture) Read(_ context.Context, req frontend.ArtworkRequest, img frontend.Image, _ frontend.ArtworkTransform) ([]byte, string, error) {
	if !req.PluginNetwork {
		return nil, "", frontend.ErrNotFound
	}
	switch {
	case req.Item == kindMusicAlbum().Key && img.Path == "broken":
		return []byte("GIF89a"), "image/gif", nil
	case req.Item == kindMusicAlbum().Key && img.Path == "alternate":
		return a.gif, "application/octet-stream", nil
	case req.Item == kindMusicArtist().Key && img.Path == "webp-cover":
		return a.webp, "image/webp", nil
	default:
		return nil, "", frontend.ErrNotFound
	}
}

func TestPlexMusicPhotoUsesDecodableAlternateEvenWhenItAlreadyFits(t *testing.T) {
	var cover bytes.Buffer
	if err := gif.Encode(&cover, image.NewPaletted(image.Rect(0, 0, 8, 8), color.Palette{color.RGBA{R: 200, A: 255}}), nil); err != nil {
		t.Fatal(err)
	}
	f := newFixture(func(d *testServerDeps) {
		d.Experience = newKindExperience()
		d.Host.Artwork = musicCoverFixture{gif: cover.Bytes()}
	})
	t.Cleanup(func() { _ = f.srv.Close() })
	for _, client := range []struct{ product, innerOrigin, format, want string }{
		{"Plex for Android (TV)", "https://previous-connection.invalid", "png", "png"},
		{"Plex for Android (Mobile)", "", "", "jpeg"},
		{"Plex for iOS", "http://127.0.0.1:32400", "", "jpeg"},
	} {
		t.Run(client.product, func(t *testing.T) {
			inner := client.innerOrigin + "/library/metadata/" + kindMusicAlbum().Key.String() + "/thumb/1?unused=x%26y"
			q := url.Values{"url": {inner}, "width": {"32"}, "height": {"32"}, "minSize": {"1"}, "upscale": {"0"}}
			if client.format != "" {
				q.Set("format", client.format)
			}
			rec := f.get(t, "/photo/:/transcode?"+q.Encode(), "X-Plex-Product", client.product)
			cfg, format, err := image.DecodeConfig(bytes.NewReader(rec.Body.Bytes()))
			if rec.Code != http.StatusOK || err != nil || format != client.want || cfg.Width != 8 || cfg.Height != 8 || rec.Header().Get("Content-Type") != "image/"+client.want {
				t.Fatalf("status=%d content-type=%s format=%s size=%dx%d decode=%v", rec.Code, rec.Header().Get("Content-Type"), format, cfg.Width, cfg.Height, err)
			}
		})
	}
}

func TestPlexDirectMusicCoverNormalizesForMobileAndTV(t *testing.T) {
	var gifCover, webpCover bytes.Buffer
	if err := gif.Encode(&gifCover, image.NewPaletted(image.Rect(0, 0, 8, 8), color.Palette{color.RGBA{R: 180, G: 90, B: 40, A: 255}}), nil); err != nil {
		t.Fatal(err)
	}
	src := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for y := range 8 {
		for x := range 8 {
			src.SetRGBA(x, y, color.RGBA{R: 40, G: 120, B: 200, A: 255})
		}
	}
	if err := nativewebp.Encode(&webpCover, src, &nativewebp.Options{CompressionLevel: nativewebp.BestSpeed}); err != nil {
		t.Fatal(err)
	}
	f := newFixture(func(d *testServerDeps) {
		d.Experience = newKindExperience()
		d.Host.Artwork = musicCoverFixture{gif: gifCover.Bytes(), webp: webpCover.Bytes()}
	})
	t.Cleanup(func() { _ = f.srv.Close() })

	cases := []struct {
		name    string
		product string
		path    string
		want    string
	}{
		{
			name:    "android tv direct gif alternate",
			product: "Plex for Android (TV)",
			path:    "/library/metadata/" + kindMusicAlbum().Key.String() + "/thumb/1",
			want:    "jpeg",
		},
		{
			name:    "android mobile direct gif alternate",
			product: "Plex for Android (Mobile)",
			path:    "/library/metadata/" + kindMusicAlbum().Key.String() + "/thumb/1",
			want:    "jpeg",
		},
		{
			name:    "ios direct gif alternate",
			product: "Plex for iOS",
			path:    "/library/metadata/" + kindMusicAlbum().Key.String() + "/thumb/1",
			want:    "jpeg",
		},
		{
			name:    "android tv direct webp",
			product: "Plex for Android (TV)",
			path:    "/library/metadata/" + kindMusicArtist().Key.String() + "/thumb/1",
			want:    "jpeg",
		},
		{
			name:    "android mobile direct webp",
			product: "Plex for Android (Mobile)",
			path:    "/library/metadata/" + kindMusicArtist().Key.String() + "/thumb/1",
			want:    "jpeg",
		},
		{
			name:    "fire tv direct webp",
			product: "Plex for Amazon FireTV",
			path:    "/library/metadata/" + kindMusicArtist().Key.String() + "/thumb/1",
			want:    "jpeg",
		},
		{
			name:    "apple tv direct webp",
			product: "Plex for Apple TV",
			path:    "/library/metadata/" + kindMusicArtist().Key.String() + "/thumb/1",
			want:    "jpeg",
		},
		{
			name:    "plexamp direct gif alternate",
			product: "Plexamp",
			path:    "/library/metadata/" + kindMusicAlbum().Key.String() + "/thumb/1",
			want:    "jpeg",
		},
		{
			name:    "roku direct webp",
			product: "Plex for Roku",
			path:    "/library/metadata/" + kindMusicArtist().Key.String() + "/thumb/1",
			want:    "jpeg",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := f.get(t, tc.path, "X-Plex-Product", tc.product)
			cfg, format, err := image.DecodeConfig(bytes.NewReader(rec.Body.Bytes()))
			if rec.Code != http.StatusOK || err != nil || format != tc.want || cfg.Width != 8 || cfg.Height != 8 || rec.Header().Get("Content-Type") != "image/"+tc.want {
				t.Fatalf("status=%d content-type=%s format=%s size=%dx%d decode=%v", rec.Code, rec.Header().Get("Content-Type"), format, cfg.Width, cfg.Height, err)
			}
		})
	}
}

type musicArtFixture struct {
	artworkservice.Source
	png      []byte
	readReqs []frontend.ArtworkRequest
}

func (a *musicArtFixture) List(_ context.Context, req frontend.ArtworkRequest) ([]frontend.Image, bool, error) {
	if req.Item != kindMusicArtist().Key {
		return nil, true, nil
	}
	return []frontend.Image{
		{Kind: frontend.ImageBackdrop, Path: "artist-backdrop"},
	}, true, nil
}

func (a *musicArtFixture) Read(_ context.Context, req frontend.ArtworkRequest, img frontend.Image, _ frontend.ArtworkTransform) ([]byte, string, error) {
	a.readReqs = append(a.readReqs, req)
	if req.Item != kindMusicArtist().Key || img.Kind != frontend.ImageBackdrop || !req.PluginNetwork {
		return nil, "", frontend.ErrNotFound
	}
	return a.png, "image/png", nil
}

func TestPlexPluginMusicArtPassesPluginNetwork(t *testing.T) {
	var backdrop bytes.Buffer
	if err := png.Encode(&backdrop, image.NewRGBA(image.Rect(0, 0, 16, 9))); err != nil {
		t.Fatal(err)
	}
	art := &musicArtFixture{png: backdrop.Bytes()}
	f := newFixture(func(d *testServerDeps) {
		d.Experience = newKindExperience()
		d.Host.Artwork = art
	})
	t.Cleanup(func() { _ = f.srv.Close() })

	artistKey := kindMusicArtist().Key.String()
	for _, tc := range []struct {
		name    string
		product string
		path    string
	}{
		{
			name:    "direct art",
			product: "Plex for Android (TV)",
			path:    "/library/metadata/" + artistKey + "/art/1",
		},
		{
			name:    "direct background",
			product: "Plex for Android (Mobile)",
			path:    "/library/metadata/" + artistKey + "/background/1",
		},
		{
			name:    "transcoded art",
			product: "Plex for Android (TV)",
			path:    "/photo/:/transcode?" + url.Values{"url": {"/library/metadata/" + artistKey + "/art/1"}, "width": {"32"}, "height": {"18"}}.Encode(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(art.readReqs)
			rec := f.get(t, tc.path, "X-Plex-Product", tc.product)
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d, want 200", rec.Code)
			}
			if len(art.readReqs) <= before {
				t.Fatalf("expected Artwork.Read to be called")
			}
			last := art.readReqs[len(art.readReqs)-1]
			if !last.PluginNetwork {
				t.Fatalf("Artwork.Read PluginNetwork = false, want true")
			}
		})
	}
}

type musicAlbumFallbackExperience struct {
	*kindExperience
	items    map[core.RatingKey]core.Title
	children map[core.RatingKey][]core.Title
}

func (e *musicAlbumFallbackExperience) Item(_ context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
	if t, ok := e.items[req.Key]; ok {
		return frontend.ItemDetail{Title: t}, nil
	}
	return frontend.ItemDetail{}, core.ErrNotFound
}

func (e *musicAlbumFallbackExperience) Children(_ context.Context, _ *frontend.Viewer, _ frontend.Device, key core.RatingKey, _ frontend.ItemQuery) (core.Page, error) {
	if kids, ok := e.children[key]; ok {
		return core.Page{Items: kids, Total: len(kids)}, nil
	}
	return core.Page{}, nil
}

func solidPNGBytes(t *testing.T, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for y := range 8 {
		for x := range 8 {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func decodedPixelColor(t *testing.T, body []byte) color.RGBA {
	t.Helper()
	img, _, err := image.Decode(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("decode image: %v", err)
	}
	r, g, b, a := img.At(4, 4).RGBA()
	return color.RGBA{R: uint8(r >> 8), G: uint8(g >> 8), B: uint8(b >> 8), A: uint8(a >> 8)}
}

func TestPlexMusicAlbumWithoutOwnPosterEmitsOwnThumbURL(t *testing.T) {
	srv := newTestServer(testServerDeps{Experience: newKindExperience()})
	artistKey := kindMusicArtist().Key.String()
	albumKey := kindMusicAlbum().Key.String()
	wantPrefix := "/library/metadata/" + albumKey + "/thumb/"

	// 1. Album listed under artist's children keeps its own thumb URL instead
	// of short-circuiting to the artist's thumb.
	albums := decodeMetadata(t, serveKindRoute(t, srv, srv.handleChildren, "/library/metadata/"+artistKey+"/children", map[string]string{"key": artistKey}, &ownerUser).Body.Bytes())
	if len(albums) != 1 {
		t.Fatalf("albums = %d, want 1", len(albums))
	}
	thumb, _ := albums[0]["thumb"].(string)
	if !strings.HasPrefix(thumb, wantPrefix) {
		t.Fatalf("album child thumb = %q, want prefix %q (must not point to artist %s)", thumb, wantPrefix, artistKey)
	}

	// 2. Album detail metadata emits its own thumb and coverPoster.
	detail := decodeMetadata(t, serveKindRoute(t, srv, srv.handleMetadata, "/library/metadata/"+albumKey, map[string]string{"key": albumKey}, &ownerUser).Body.Bytes())
	if len(detail) != 1 {
		t.Fatalf("album detail = %d, want 1", len(detail))
	}
	if got, _ := detail[0]["thumb"].(string); !strings.HasPrefix(got, wantPrefix) {
		t.Fatalf("album detail thumb = %q, want prefix %q", got, wantPrefix)
	}
	imgs, _ := detail[0]["Image"].([]any)
	coverPoster := ""
	for _, raw := range imgs {
		m, _ := raw.(map[string]any)
		if m["type"] == "coverPoster" {
			coverPoster, _ = m["url"].(string)
		}
	}
	if !strings.HasPrefix(coverPoster, wantPrefix) {
		t.Fatalf("album coverPoster = %q, want prefix %q", coverPoster, wantPrefix)
	}

	// 3. Album children container header carries the album's own thumb.
	var container struct {
		MediaContainer struct {
			Thumb string `json:"thumb"`
		} `json:"MediaContainer"`
	}
	rec := serveKindRoute(t, srv, srv.handleChildren, "/library/metadata/"+albumKey+"/children", map[string]string{"key": albumKey}, &ownerUser)
	if err := json.Unmarshal(rec.Body.Bytes(), &container); err != nil {
		t.Fatalf("decode album children container: %v", err)
	}
	if !strings.HasPrefix(container.MediaContainer.Thumb, wantPrefix) {
		t.Fatalf("album children container thumb = %q, want prefix %q", container.MediaContainer.Thumb, wantPrefix)
	}
}

func TestPlexMusicAlbumArtworkFallbackOrder(t *testing.T) {
	const (
		rgWithCover = "11111111-2222-3333-4444-555555555555"
		rgMissing   = "22222222-2222-3333-4444-555555555555"
		ownURL      = "https://covers.example.test/album-own.png"
		brokenURL   = "https://covers.example.test/album-broken.png"
		trackURL    = "https://covers.example.test/track-art.png"
		artistURL   = "https://covers.example.test/artist-art.png"
		caaGoodURL  = "https://coverartarchive.org/release-group/" + rgWithCover + "/front-500"
	)

	ownColor := color.RGBA{R: 220, G: 30, B: 30, A: 255}
	caaColor := color.RGBA{R: 30, G: 200, B: 60, A: 255}
	trackColor := color.RGBA{R: 40, G: 80, B: 230, A: 255}
	artistColor := color.RGBA{R: 220, G: 180, B: 30, A: 255}

	pngByURL := map[string][]byte{
		ownURL:     solidPNGBytes(t, ownColor),
		caaGoodURL: solidPNGBytes(t, caaColor),
		trackURL:   solidPNGBytes(t, trackColor),
		artistURL:  solidPNGBytes(t, artistColor),
	}

	artist := core.Title{
		Key:        core.PluginKey(500),
		LibraryID:  7,
		Type:       core.TypeShow,
		Title:      "Fallback Artist",
		KindLevel:  "artist",
		MediaClass: core.MediaClassMusic,
		MediaRole:  core.MediaRoleArtist,
		PosterPath: artistURL,
	}
	albumOwn := core.Title{
		Key:              core.PluginKey(501),
		LibraryID:        7,
		Type:             core.TypeSeason,
		Title:            "Album Own Cover",
		ShowKey:          artist.Key,
		KindLevel:        "album",
		MediaClass:       core.MediaClassMusic,
		MediaRole:        core.MediaRoleAlbum,
		PosterPath:       ownURL,
		ReleaseGroupMBID: rgWithCover,
	}
	albumCAA := core.Title{
		Key:              core.PluginKey(502),
		LibraryID:        7,
		Type:             core.TypeSeason,
		Title:            "Album Release Group Cover",
		ShowKey:          artist.Key,
		KindLevel:        "album",
		MediaClass:       core.MediaClassMusic,
		MediaRole:        core.MediaRoleAlbum,
		ReleaseGroupMBID: rgWithCover,
	}
	albumBrokenOwnCAA := core.Title{
		Key:              core.PluginKey(503),
		LibraryID:        7,
		Type:             core.TypeSeason,
		Title:            "Album Broken Own Falls Back To CAA",
		ShowKey:          artist.Key,
		KindLevel:        "album",
		MediaClass:       core.MediaClassMusic,
		MediaRole:        core.MediaRoleAlbum,
		PosterPath:       brokenURL,
		ReleaseGroupMBID: rgWithCover,
	}
	albumTrack := core.Title{
		Key:              core.PluginKey(504),
		LibraryID:        7,
		Type:             core.TypeSeason,
		Title:            "Album Track Art Fallback",
		ShowKey:          artist.Key,
		KindLevel:        "album",
		MediaClass:       core.MediaClassMusic,
		MediaRole:        core.MediaRoleAlbum,
		ReleaseGroupMBID: rgMissing,
	}
	albumArtist := core.Title{
		Key:        core.PluginKey(505),
		LibraryID:  7,
		Type:       core.TypeSeason,
		Title:      "Album Artist Art Fallback",
		ShowKey:    artist.Key,
		KindLevel:  "album",
		MediaClass: core.MediaClassMusic,
		MediaRole:  core.MediaRoleAlbum,
	}
	trackWithArt := core.Title{
		Key:        core.PluginKey(601),
		LibraryID:  7,
		Type:       core.TypeEpisode,
		Title:      "Track With Art",
		ParentKey:  albumTrack.Key,
		ShowKey:    artist.Key,
		KindLevel:  "track",
		MediaClass: core.MediaClassMusic,
		MediaRole:  core.MediaRoleTrack,
		PosterPath: trackURL,
	}
	trackNoArt := core.Title{
		Key:        core.PluginKey(602),
		LibraryID:  7,
		Type:       core.TypeEpisode,
		Title:      "Track Without Art",
		ParentKey:  albumArtist.Key,
		ShowKey:    artist.Key,
		KindLevel:  "track",
		MediaClass: core.MediaClassMusic,
		MediaRole:  core.MediaRoleTrack,
	}

	exp := &musicAlbumFallbackExperience{
		kindExperience: newKindExperience(),
		items: map[core.RatingKey]core.Title{
			artist.Key:            artist,
			albumOwn.Key:          albumOwn,
			albumCAA.Key:          albumCAA,
			albumBrokenOwnCAA.Key: albumBrokenOwnCAA,
			albumTrack.Key:        albumTrack,
			albumArtist.Key:       albumArtist,
			trackWithArt.Key:      trackWithArt,
			trackNoArt.Key:        trackNoArt,
		},
		children: map[core.RatingKey][]core.Title{
			albumCAA.Key:    {trackWithArt},
			albumTrack.Key:  {trackNoArt, trackWithArt},
			albumArtist.Key: {trackNoArt},
		},
	}

	art := artworkservice.Source{
		PluginItem: func(_ context.Context, _ *core.User, _ core.Device, k core.RatingKey) (*core.Title, []frontend.Image, error) {
			item, ok := exp.items[k]
			if !ok {
				return nil, nil, core.ErrNotFound
			}
			var imgs []frontend.Image
			if item.PosterPath != "" {
				imgs = append(imgs, frontend.Image{Kind: frontend.ImagePoster, Path: item.PosterPath})
			}
			return &item, imgs, nil
		},
		PluginArtworkURL: func(_ context.Context, lib core.LibraryID, rawURL string) ([]byte, string, error) {
			if lib != 7 {
				return nil, "", core.ErrNotFound
			}
			if data, ok := pngByURL[rawURL]; ok {
				return data, "image/png", nil
			}
			return nil, "", core.ErrNotFound
		},
	}

	f := newFixture(func(d *testServerDeps) {
		d.Experience = exp
		d.Host.Artwork = art
	})
	t.Cleanup(func() { _ = f.srv.Close() })

	cases := []struct {
		name      string
		album     core.Title
		wantColor color.RGBA
	}{
		{name: "own cover wins over CAA/track/artist", album: albumOwn, wantColor: ownColor},
		{name: "release-group CAA wins over track/artist", album: albumCAA, wantColor: caaColor},
		{name: "broken own cover falls back to release-group CAA", album: albumBrokenOwnCAA, wantColor: caaColor},
		{name: "missing CAA falls back to child track cover over artist", album: albumTrack, wantColor: trackColor},
		{name: "no CAA and no track art falls back to artist cover", album: albumArtist, wantColor: artistColor},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			directPath := "/library/metadata/" + tc.album.Key.String() + "/thumb/1"
			transcodePath := "/photo/:/transcode?" + url.Values{
				"url":     {directPath},
				"width":   {"32"},
				"height":  {"32"},
				"minSize": {"1"},
				"format":  {"png"},
			}.Encode()

			for _, req := range []struct {
				label   string
				product string
				path    string
			}{
				{label: "plex web transcode", product: "Plex Web", path: transcodePath},
				{label: "android tv direct", product: "Plex for Android (TV)", path: directPath},
				{label: "ios transcode", product: "Plex for iOS", path: transcodePath},
			} {
				rec := f.get(t, req.path, "X-Plex-Product", req.product)
				if rec.Code != http.StatusOK {
					t.Fatalf("%s (%s): status=%d, want 200", req.label, req.product, rec.Code)
				}
				got := decodedPixelColor(t, rec.Body.Bytes())
				// Allow small JPEG quantization tolerance on Android TV direct JPEG normalization.
				dr := int(got.R) - int(tc.wantColor.R)
				dg := int(got.G) - int(tc.wantColor.G)
				db := int(got.B) - int(tc.wantColor.B)
				if dr < -15 || dr > 15 || dg < -15 || dg > 15 || db < -15 || db > 15 {
					t.Fatalf("%s (%s): pixel=%+v, want near %+v", req.label, req.product, got, tc.wantColor)
				}
			}
		})
	}
}

func TestPlexMusicArtistPrefersTopAlbumCoverBeforeSquarePlaceholder(t *testing.T) {
	const (
		topAlbumURL = "https://covers.example.test/top-album.png"
		lowAlbumURL = "https://covers.example.test/low-album.png"
	)
	topColor := color.RGBA{R: 210, G: 40, B: 40, A: 255}
	lowColor := color.RGBA{R: 40, G: 80, B: 220, A: 255}
	pngByURL := map[string][]byte{
		topAlbumURL: solidPNGBytes(t, topColor),
		lowAlbumURL: solidPNGBytes(t, lowColor),
	}

	artistWithAlbums := core.Title{
		Key:        core.PluginKey(701),
		LibraryID:  7,
		Type:       core.TypeShow,
		Title:      "Artist With Albums",
		Year:       2026,
		KindLevel:  "artist",
		MediaClass: core.MediaClassMusic,
		MediaRole:  core.MediaRoleArtist,
	}
	albumLow := core.Title{
		Key:        core.PluginKey(702),
		LibraryID:  7,
		Type:       core.TypeSeason,
		Title:      "Early Demo",
		ShowKey:    artistWithAlbums.Key,
		KindLevel:  "album",
		MediaClass: core.MediaClassMusic,
		MediaRole:  core.MediaRoleAlbum,
		Popularity: 10,
		PosterPath: lowAlbumURL,
	}
	albumTop := core.Title{
		Key:        core.PluginKey(703),
		LibraryID:  7,
		Type:       core.TypeSeason,
		Title:      "Breakout LP",
		ShowKey:    artistWithAlbums.Key,
		KindLevel:  "album",
		MediaClass: core.MediaClassMusic,
		MediaRole:  core.MediaRoleAlbum,
		Popularity: 95,
		PosterPath: topAlbumURL,
	}
	artistNoArt := core.Title{
		Key:        core.PluginKey(704),
		LibraryID:  7,
		Type:       core.TypeShow,
		Title:      "Nameless Echo",
		Year:       2026,
		KindLevel:  "artist",
		MediaClass: core.MediaClassMusic,
		MediaRole:  core.MediaRoleArtist,
	}
	albumNoArt := core.Title{
		Key:        core.PluginKey(705),
		LibraryID:  7,
		Type:       core.TypeSeason,
		Title:      "Blank Sleeve",
		Year:       2025,
		ShowKey:    artistNoArt.Key,
		KindLevel:  "album",
		MediaClass: core.MediaClassMusic,
		MediaRole:  core.MediaRoleAlbum,
	}

	exp := &musicAlbumFallbackExperience{
		kindExperience: newKindExperience(),
		items: map[core.RatingKey]core.Title{
			artistWithAlbums.Key: artistWithAlbums,
			albumLow.Key:         albumLow,
			albumTop.Key:         albumTop,
			artistNoArt.Key:      artistNoArt,
			albumNoArt.Key:       albumNoArt,
		},
		children: map[core.RatingKey][]core.Title{
			artistWithAlbums.Key: {albumLow, albumTop},
			artistNoArt.Key:      {albumNoArt},
		},
	}

	renderer := artwork.NewRenderer(nil, "", nil)
	art := artworkservice.Source{
		Generated: renderer,
		PluginItem: func(_ context.Context, _ *core.User, _ core.Device, k core.RatingKey) (*core.Title, []frontend.Image, error) {
			item, ok := exp.items[k]
			if !ok {
				return nil, nil, core.ErrNotFound
			}
			var imgs []frontend.Image
			if item.PosterPath != "" {
				imgs = append(imgs, frontend.Image{Kind: frontend.ImagePoster, Path: item.PosterPath})
			}
			return &item, imgs, nil
		},
		PluginArtworkURL: func(_ context.Context, lib core.LibraryID, rawURL string) ([]byte, string, error) {
			if lib != 7 {
				return nil, "", core.ErrNotFound
			}
			if data, ok := pngByURL[rawURL]; ok {
				return data, "image/png", nil
			}
			return nil, "", core.ErrNotFound
		},
	}

	f := newFixture(func(d *testServerDeps) {
		d.Experience = exp
		d.Host.Artwork = art
	})
	f.srv.setGeneratedPosters(renderer)
	t.Cleanup(func() { _ = f.srv.Close() })

	// 1. Artist without own art serves their top album's real cover instead of a generated placeholder.
	rec := f.get(t, "/library/metadata/"+artistWithAlbums.Key.String()+"/thumb/1", "X-Plex-Product", "Plex Web")
	if rec.Code != http.StatusOK {
		t.Fatalf("artist with top album cover: status=%d, want 200", rec.Code)
	}
	got := decodedPixelColor(t, rec.Body.Bytes())
	if dr, dg, db := int(got.R)-int(topColor.R), int(got.G)-int(topColor.G), int(got.B)-int(topColor.B); dr < -15 || dr > 15 || dg < -15 || dg > 15 || db < -15 || db > 15 {
		t.Fatalf("artist cover pixel=%+v, want top album cover near %+v (not placeholder or lower-ranked album)", got, topColor)
	}

	// 2. Artist with no real art anywhere falls back to a square ARTIST placeholder.
	rec = f.get(t, "/library/metadata/"+artistNoArt.Key.String()+"/thumb/1", "X-Plex-Product", "Plex Web")
	if rec.Code != http.StatusOK {
		t.Fatalf("artist without any art: status=%d, want 200 square placeholder", rec.Code)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(rec.Body.Bytes()))
	if err != nil || format != "jpeg" || cfg.Width <= 0 || cfg.Width != cfg.Height {
		t.Fatalf("artist placeholder: format=%q size=%dx%d err=%v, want square JPEG", format, cfg.Width, cfg.Height, err)
	}

	// 3. Album with no real art anywhere falls back to a square ALBUM placeholder.
	rec = f.get(t, "/library/metadata/"+albumNoArt.Key.String()+"/thumb/1", "X-Plex-Product", "Plex Web")
	if rec.Code != http.StatusOK {
		t.Fatalf("album without any art: status=%d, want 200 square placeholder", rec.Code)
	}
	cfg, format, err = image.DecodeConfig(bytes.NewReader(rec.Body.Bytes()))
	if err != nil || format != "jpeg" || cfg.Width <= 0 || cfg.Width != cfg.Height {
		t.Fatalf("album placeholder: format=%q size=%dx%d err=%v, want square JPEG", format, cfg.Width, cfg.Height, err)
	}
}

func TestPlexMusicSectionMetaIncludesArtistsAlbumsTracksPicker(t *testing.T) {
	f := newFixture(func(d *testServerDeps) {
		d.Experience = newKindExperience()
	})
	t.Cleanup(func() { _ = f.srv.Close() })

	type metaTypeRow struct {
		Key    string `json:"key"`
		Type   string `json:"type"`
		Title  string `json:"title"`
		Active bool   `json:"active"`
		Filter []struct {
			Key string `json:"key"`
		} `json:"Filter"`
		Sort []struct {
			Key               string `json:"key"`
			FirstCharacterKey string `json:"firstCharacterKey"`
		} `json:"Sort"`
	}

	assertTypes := func(t *testing.T, rows []metaTypeRow, wantActive string) {
		t.Helper()
		want := []struct{ typ, title, num string }{
			{"artist", "Artists", "8"},
			{"album", "Albums", "9"},
			{"track", "Tracks", "10"},
		}
		if len(rows) != len(want) {
			t.Fatalf("Meta.Type count = %d, want %d: %+v", len(rows), len(want), rows)
		}
		for i, w := range want {
			r := rows[i]
			wantKey := "/library/sections/7/all?type=" + w.num
			if r.Type != w.typ || r.Title != w.title || r.Key != wantKey {
				t.Fatalf("Type[%d] = (%q, %q, %q), want (%q, %q, %q)", i, r.Type, r.Title, r.Key, w.typ, w.title, wantKey)
			}
			if r.Active != (w.typ == wantActive) {
				t.Fatalf("Type[%d] (%s) Active = %v, want %v", i, r.Type, r.Active, w.typ == wantActive)
			}
			if len(r.Filter) == 0 || !strings.HasSuffix(r.Filter[0].Key, "?type="+w.num) {
				t.Fatalf("Type[%d] (%s) Filter[0].Key = %v, want ?type=%s suffix", i, r.Type, r.Filter, w.num)
			}
			if len(r.Sort) == 0 || r.Sort[0].FirstCharacterKey != "/library/sections/7/firstCharacter?type="+w.num {
				t.Fatalf("Type[%d] (%s) FirstCharacterKey = %q, want ?type=%s", i, r.Type, r.Sort[0].FirstCharacterKey, w.num)
			}
		}
	}

	// 1. /library/sections/7?includeDetails=1 exposes Artists/Albums/Tracks at the root.
	rec := f.get(t, "/library/sections/7?includeDetails=1&includeAdvanced=1", jsonAccept...)
	if rec.Code != http.StatusOK {
		t.Fatalf("includeDetails status=%d", rec.Code)
	}
	var details struct {
		MediaContainer struct {
			Type []metaTypeRow `json:"Type"`
		} `json:"MediaContainer"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &details); err != nil {
		t.Fatal(err)
	}
	assertTypes(t, details.MediaContainer.Type, "artist")

	// 2. /library/sections/7/all?type={8,9,10}&includeMeta=1 exposes all three types with the requested type active.
	for _, tc := range []struct{ param, active string }{
		{"8", "artist"},
		{"9", "album"},
		{"10", "track"},
	} {
		rec = f.get(t, "/library/sections/7/all?type="+tc.param+"&includeMeta=1", jsonAccept...)
		if rec.Code != http.StatusOK {
			t.Fatalf("all?type=%s status=%d", tc.param, rec.Code)
		}
		var browse struct {
			MediaContainer struct {
				Meta *struct {
					Type []metaTypeRow `json:"Type"`
				} `json:"Meta"`
			} `json:"MediaContainer"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &browse); err != nil {
			t.Fatal(err)
		}
		if browse.MediaContainer.Meta == nil {
			t.Fatalf("all?type=%s missing Meta", tc.param)
		}
		assertTypes(t, browse.MediaContainer.Meta.Type, tc.active)
	}
}
