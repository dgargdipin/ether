package plex

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"net/http"
	"net/url"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
)

type testCloudAvatars struct {
	frontend.SurfaceIdentity
	fetch func(string) ([]byte, string, error)
}

func (a testCloudAvatars) FetchPlexCloudAvatar(_ context.Context, thumb string) ([]byte, string, error) {
	return a.fetch(thumb)
}

func TestPlexWebAvatarPhotoFilters(t *testing.T) {
	avatar := image.NewRGBA(image.Rect(0, 0, 120, 120))
	draw.Draw(avatar, avatar.Bounds(), image.NewUniform(color.RGBA{R: 236, G: 160, B: 160, A: 255}), image.Point{}, draw.Src)
	draw.Draw(avatar, image.Rect(52, 30, 68, 90), image.White, image.Point{}, draw.Src)
	var source bytes.Buffer
	if err := png.Encode(&source, avatar); err != nil {
		t.Fatal(err)
	}
	const thumb = "https://plex.tv/users/1234567890abcdef/avatar?c=123&size=120"
	const origin = "https://app.plex.tv"
	f := newFixture(func(d *testServerDeps) {
		d.Host.Identity = testCloudAvatars{d.Host.Identity, func(got string) ([]byte, string, error) {
			if got != thumb {
				t.Errorf("avatar source = %q, want %q", got, thumb)
			}
			return source.Bytes(), "image/png", nil
		}}
	})
	defer f.srv.Close()

	path := "/photo/:/transcode?width=120&height=120&minSize=1&url=" +
		url.QueryEscape(thumb) + "&X-Plex-Token=" + url.QueryEscape(ownerToken)
	for _, tc := range []struct {
		name, filters        string
		centerMin, centerMax uint32
	}{
		{"plain", "", 250, 255},
		{"opacity only", "&opacity=50&background=000000", 124, 130},
		{"switcher background", "&blur=20&opacity=50&background=000000", 87, 101},
		{"plain after filtering", "", 250, 255},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := f.get(t, path+tc.filters, "Origin", origin)
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != origin {
				t.Errorf("avatar CORS origin = %q, want %q", got, origin)
			}
			if got := rec.Header().Get("Content-Type"); got != "image/jpeg" {
				t.Errorf("avatar content type = %q, want image/jpeg", got)
			}
			img, kind, err := image.Decode(rec.Body)
			if rec.Code != http.StatusOK || kind != "jpeg" || err != nil || img.Bounds().Size() != image.Pt(120, 120) {
				t.Fatalf("avatar response: HTTP %d, format %q, decode %v", rec.Code, kind, err)
			}
			_, green, _, _ := img.At(60, 60).RGBA()
			if green >>= 8; green < tc.centerMin || green > tc.centerMax {
				t.Errorf("center green = %d, want %d–%d", green, tc.centerMin, tc.centerMax)
			}
		})
	}
}
