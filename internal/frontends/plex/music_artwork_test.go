package plex

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/gif"
	"net/http"
	"net/url"
	"testing"

	artworkservice "github.com/braedonsaunders/ether/internal/artwork/service"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type musicCoverFixture struct {
	artworkservice.Source
	gif []byte
}

func (a musicCoverFixture) List(_ context.Context, req frontend.ArtworkRequest) ([]frontend.Image, bool, error) {
	if req.Item != kindMusicAlbum().Key {
		return nil, true, nil
	}
	return []frontend.Image{
		{Kind: frontend.ImagePoster, Path: "broken"},
		{Kind: frontend.ImagePoster, Path: "alternate"},
	}, true, nil
}

func (a musicCoverFixture) Read(_ context.Context, req frontend.ArtworkRequest, img frontend.Image, _ frontend.ArtworkTransform) ([]byte, string, error) {
	if req.Item != kindMusicAlbum().Key || !req.PluginNetwork {
		return nil, "", frontend.ErrNotFound
	}
	if img.Path == "broken" {
		return []byte("GIF89a"), "image/gif", nil
	}
	return a.gif, "application/octet-stream", nil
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
