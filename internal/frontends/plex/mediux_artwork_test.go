package plex

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/artwork"
	artworkservice "github.com/braedonsaunders/ether/internal/artwork/service"
	_ "github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/discovery"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/mediux"
	"github.com/braedonsaunders/ether/internal/overlays"
)

func TestMediUXEffectivePosterOrderAcrossDirectAndSignedArtwork(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	ctx := t.Context()
	db := discoveryDB(t)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	title := breakingBad
	title.PosterPath = "/remote.jpg"
	title.Released = title.AddedAt
	f.catalog.titles[title.Key] = title
	red := roundOnePNG(t, color.NRGBA{R: 220, A: 255})
	blue := roundOnePNG(t, color.NRGBA{B: 220, A: 255})
	posterFolder := filepath.Join(dir, title.Title)
	if err := os.Mkdir(posterFolder, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(posterFolder, "poster.png"), red, 0o600); err != nil {
		t.Fatal(err)
	}
	var settings config.Posters
	source := artworkservice.Source{Catalog: f.catalog, Visibility: f.srv.visibility(), Assets: &artwork.LocalAssets{},
		AssetFolder: func() string { return dir }, OrderedPosters: func() bool { return len(settings.Order) != 0 }}
	images := artwork.NewImages(artwork.ImagesOptions{Posters: func() config.Posters { return settings },
		OtherPoster: func(ctx context.Context, id string, title *core.Title, path string, _ int) ([]byte, string, error) {
			switch id {
			case "owner":
				return source.ReadTitleOwnerArtwork(ctx, title, frontend.ImagePoster)
			case "tmdb", "registered":
				return blue, "image/png", nil
			default:
				return nil, "", core.ErrNotFound
			}
		}})
	defer images.Close()
	ov := overlays.New(db, overlays.Options{
		Images: images, OwnerArtwork: source.ReadTitleOwnerArtwork, OwnerArtworkVersion: source.OwnerArtworkVersionContext,
		SkipTitleLayers: func(context.Context, *core.Title, string) bool { return true },
	})
	defer ov.Close()
	if err := ov.SaveSettings(ctx, overlays.Settings{Enabled: true, Vignette: overlays.VignetteDark}); err != nil {
		t.Fatal(err)
	}
	source.Discovery = (&discovery.Features{Overlays: ov}).Frontend()
	f.srv.setDiscovery(source.Discovery)
	f.srv.mutateHost(func(host *frontend.Host) { host.Artwork = &source })

	for _, tc := range []struct {
		name  string
		order []string
		owner bool
	}{
		{"default owner first", nil, true},
		{"explicit owner first", []string{"owner", "tmdb"}, true},
		{"explicit TMDB first", []string{"tmdb", "owner"}, false},
		{"registered source first", []string{"registered", "owner", "tmdb"}, false},
		{"fallback to owner", []string{"missing", "owner", "tmdb"}, true},
		{"owner omitted", []string{"tmdb"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings.Order = tc.order
			studio, _, err := ov.Poster(ctx, &ownerUser, &title, "")
			if err != nil {
				t.Fatal(err)
			}
			checkRoundOneBase(t, studio, tc.owner, "Studio")
			if got := bytes.Equal(studio, red); got != tc.owner {
				t.Fatalf("the owner-only skip rule affected a different source: owner=%t raw=%t", tc.owner, got)
			}
			direct := "/library/metadata/" + title.Key.String() + "/thumb"
			for _, path := range []string{direct, "/photo/:/transcode?url=" + urlEsc(direct) + "&width=120&height=180"} {
				rec := f.get(t, path)
				if rec.Code != http.StatusOK {
					t.Fatalf("%s: got %d", path, rec.Code)
				}
				checkRoundOneBase(t, rec.Body.Bytes(), tc.owner, path)
			}
			for _, landscape := range []bool{false, true} {
				src := source
				src.LandscapeThumb = landscape
				listCtx := frontend.WithArtworkKinds(ctx, map[string]bool{frontend.ImagePoster: true})
				req := frontend.ArtworkRequest{Viewer: &ownerUser, Item: title.Key}
				choices, _, err := src.List(listCtx, req)
				if err != nil || len(choices) == 0 {
					t.Fatalf("signed poster landscape=%t: %v, %v", landscape, choices, err)
				}
				data, _, err := src.Read(listCtx, req, choices[0], frontend.ArtworkTransform{})
				if err != nil {
					t.Fatal(err)
				}
				checkRoundOneBase(t, data, tc.owner, "signed artwork")
			}
		})
	}
}

func TestMediUXCollectionVersionWorksThroughPhotoTranscode(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	ctx := t.Context()
	db := discoveryDB(t)
	key := core.CollectionKey(81)
	col := core.Collection{Key: key, Type: core.TypeMovie, Title: "Imported art"}
	f.cols.cols[key] = col
	source := artworkservice.Source{ManualArtworkDB: db, Collections: f.cols, Visibility: f.srv.visibility()}
	f.srv.mutateHost(func(host *frontend.Host) { host.Artwork = &source })
	data := roundOnePNG(t, color.NRGBA{R: 220, A: 255})
	ref := mediux.Ref{Kind: mediux.Collection, ID: 18}
	asset := artworkservice.MediUXPreviewAsset{ID: "cover", Key: key, Source: mediux.Asset{
		Set: ref, Kind: mediux.CollectionPoster, Art: mediux.Art{ID: "cover"},
	}}
	preview, err := source.SaveMediUXPreview(ctx, ownerUser.ID, artworkservice.MediUXPreview{Set: mediux.Set{Ref: ref}, Target: key})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := source.ApplyMediUX(ctx, ownerUser.ID, preview, []artworkservice.MediUXImage{
		{Asset: asset, Data: data, Type: "image/png"},
	}, "cover", false, true); err != nil {
		t.Fatal(err)
	}
	md := f.srv.collectionMetadata(&col, ctx)
	if !metadataImageRe.MatchString(md.Thumb) {
		t.Fatalf("collection thumb incompatible with the photo transcoder: %q", md.Thumb)
	}
	rec := f.get(t, "/photo/:/transcode?url="+urlEsc(md.Thumb)+"&width=120&height=180")
	if rec.Code != http.StatusOK {
		t.Fatalf("collection photo transcode failed: status %d", rec.Code)
	}
	checkRoundOneBase(t, rec.Body.Bytes(), true, "collection cover")
}

func roundOnePNG(t *testing.T, fill color.NRGBA) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 32, 48))
	draw.Draw(img, img.Bounds(), image.NewUniform(fill), image.Point{}, draw.Src)
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func checkRoundOneBase(t *testing.T, data []byte, owner bool, route string) {
	t.Helper()
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("%s: %v", route, err)
	}
	bounds := img.Bounds()
	r, _, b, _ := img.At(bounds.Dx()/2, bounds.Dy()/4).RGBA()
	if (r > b) != owner || r == b {
		t.Fatalf("%s: incorrect poster base, owner=%t red=%d blue=%d", route, owner, r, b)
	}
}

func TestMediUXAssetOnlyChildArtworkChangesPlexAndSignedVersions(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	ctx := t.Context()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	show := breakingBad
	show.PosterPath = ""
	show.Released = show.AddedAt
	f.catalog.titles[show.Key] = show
	season, episode := bbS1, bbE1
	season.PosterPath, season.StillPath = "", ""
	episode.PosterPath, episode.StillPath = "", ""
	f.catalog.titles[season.Key], f.catalog.titles[episode.Key] = season, episode
	source := artworkservice.Source{Catalog: f.catalog, Visibility: f.srv.visibility(),
		Assets: &artwork.LocalAssets{}, AssetFolder: func() string { return dir }}
	ov := overlays.New(discoveryDB(t), overlays.Options{Images: &discoveryImageSource{},
		OwnerArtworkVersion: source.OwnerArtworkVersionContext, OwnerArtwork: source.ReadTitleOwnerArtwork})
	defer ov.Close()
	if err := ov.SaveSettings(ctx, overlays.Settings{Enabled: true, Vignette: overlays.VignetteDark}); err != nil {
		t.Fatal(err)
	}
	source.Discovery = (&discovery.Features{Overlays: ov}).Frontend()
	f.srv.setDiscovery(source.Discovery)
	f.srv.mutateHost(func(host *frontend.Host) { host.Artwork = &source })
	vela := source
	vela.LandscapeThumb = true
	folder := filepath.Join(dir, show.Title)
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		title core.Title
		file  string
		kinds []string
	}{
		{season, "Season01.png", []string{frontend.ImagePoster}},
		{episode, "S01E01.png", []string{frontend.ImageThumb, frontend.ImageStill}},
	} {
		path := filepath.Join(folder, tc.file)
		pngBytes := roundOnePNG(t, color.NRGBA{R: 220, A: 255})
		if err := os.WriteFile(path, pngBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		tile := func() (string, []frontend.Image) {
			t.Helper()
			pr := &Request{User: &ownerUser}
			md := f.srv.metadata(ctx, pr, &tc.title, renderOpts{})
			want := make(map[string]bool)
			for _, kind := range tc.kinds {
				want[kind] = true
			}
			listCtx := frontend.WithArtworkKinds(ctx, want)
			req := frontend.ArtworkRequest{Viewer: &ownerUser, Item: tc.title.Key}
			images, _, err := vela.List(listCtx, req)
			if md.Thumb == "" || err != nil || len(images) != len(want) {
				t.Fatalf("asset-only metadata: thumb=%q images=%v err=%v", md.Thumb, images, err)
			}
			var first []byte
			for _, img := range images {
				data, _, err := vela.Read(listCtx, req, img, frontend.ArtworkTransform{})
				if err != nil {
					t.Fatal(err)
				}
				if first != nil && !bytes.Equal(first, data) {
					t.Fatal("landscape thumb and still did not render the same card")
				}
				first = data
			}
			return md.Thumb, images
		}
		oldThumb, oldImages := tile()
		bump := time.Now().Add(time.Second)
		if err := os.Chtimes(path, bump, bump); err != nil {
			t.Fatal(err)
		}
		newThumb, newImages := tile()
		if oldThumb == newThumb {
			t.Fatalf("%s retained its Plex URL after a file revision", tc.file)
		}
		for i := range oldImages {
			if oldImages[i].Tag == newImages[i].Tag {
				t.Fatalf("%s retained its %s reference after a file revision", tc.file, oldImages[i].Kind)
			}
		}
	}
}
