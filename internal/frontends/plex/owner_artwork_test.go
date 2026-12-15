package plex

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	artworkservice "github.com/braedonsaunders/ether/internal/artwork/service"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type versionedOwnerArtwork struct {
	frontend.Artwork
	version string
}

func (a *versionedOwnerArtwork) OwnerArtworkVersion(*frontend.Title, string) string { return a.version }

func TestOwnerArtworkVersionsMetadataURLs(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	artwork := &versionedOwnerArtwork{version: "first"}
	f.srv.mutateHost(func(h *frontend.Host) { h.Artwork = artwork })
	title := fightClub
	firstThumb := f.srv.thumbURL(&title)
	firstArt := f.srv.artURL(&title)
	artwork.version = "replacement"
	if firstThumb == f.srv.thumbURL(&title) || firstArt == f.srv.artURL(&title) {
		t.Fatal("replacement did not change image URLs")
	}
	title.PosterPath = ""
	title.StillPath = ""
	title.BackdropPath = ""
	if f.srv.thumbURL(&title) == "" || f.srv.artURL(&title) == "" {
		t.Fatal("owner artwork missing when upstream paths are empty")
	}
}

type leakyOwnerArtwork struct {
	frontend.Artwork
}

func (leakyOwnerArtwork) OwnerArtwork(context.Context, frontend.ArtworkRequest, string) ([]byte, string, error) {
	return []byte("owner poster"), "image/jpeg", nil
}

// Owner artwork is judged like a Movies title, so a plugin item must pass the
// plugin library's own checks first: an item from a library that is not
// published to Plex, or not allowed for this viewer, has no image here.
func TestOwnerArtworkOfAHiddenPluginItemIsNotServed(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	f.srv.mutateHost(func(h *frontend.Host) { h.Artwork = leakyOwnerArtwork{} })
	key := core.PluginKey(4242).String()
	for _, path := range []string{
		"/library/metadata/" + key + "/thumb",
		"/library/metadata/" + key + "/art",
		"/photo/:/transcode?url=" + urlEsc("/library/metadata/"+key+"/thumb") + "&width=200&height=300",
	} {
		rec := f.get(t, path)
		if rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), "owner poster") {
			t.Fatalf("%s served a hidden plugin item's owner artwork: %d %q", path, rec.Code, rec.Body.String())
		}
	}
}

func TestOwnerArtworkRawUploadContentTypeDetection(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	f.srv.mutateHost(func(h *frontend.Host) {
		h.Artwork = &artworkservice.Source{
			OwnerDir:   t.TempDir(),
			Catalog:    f.catalog,
			Visibility: f.srv.visibility(),
			Now:        f.srv.now,
		}
	})

	encodeJPEG := func(c color.RGBA) []byte {
		img := image.NewRGBA(image.Rect(0, 0, 4, 6))
		img.SetRGBA(0, 0, c)
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, img, nil); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	posterJPEG := encodeJPEG(color.RGBA{R: 200, G: 40, B: 60, A: 255})
	artJPEG := encodeJPEG(color.RGBA{R: 30, G: 120, B: 210, A: 255})
	key := fightClub.Key.String()

	cases := []struct {
		name        string
		method      string
		leaf        string
		token       string
		contentType string
		setCT       bool
		body        []byte
		want        int
	}{
		{name: "poster jpeg without header", method: http.MethodPost, leaf: "posters", token: ownerToken, body: posterJPEG, want: http.StatusOK},
		{name: "backdrop jpeg without header", method: http.MethodPost, leaf: "arts", token: ownerToken, body: artJPEG, want: http.StatusOK},
		{name: "singular poster put with octet-stream", method: http.MethodPut, leaf: "poster", token: ownerToken, contentType: "application/octet-stream", setCT: true, body: posterJPEG, want: http.StatusOK},
		{name: "singular art put without header", method: http.MethodPut, leaf: "art", token: ownerToken, body: artJPEG, want: http.StatusOK},
		{name: "non-image bytes without header", method: http.MethodPost, leaf: "posters", token: ownerToken, body: []byte("not an image"), want: http.StatusBadRequest},
		{name: "backdrop non-image bytes without header", method: http.MethodPost, leaf: "arts", token: ownerToken, body: []byte("not an image"), want: http.StatusBadRequest},
		{name: "jpeg with mismatched image/png header", method: http.MethodPost, leaf: "posters", token: ownerToken, contentType: "image/png", setCT: true, body: posterJPEG, want: http.StatusBadRequest},
		{name: "backdrop jpeg with mismatched text/plain header", method: http.MethodPost, leaf: "arts", token: ownerToken, contentType: "text/plain", setCT: true, body: artJPEG, want: http.StatusBadRequest},
		{name: "non-owner jpeg without header", method: http.MethodPost, leaf: "posters", token: friendToken, body: posterJPEG, want: http.StatusForbidden},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "/library/metadata/"+key+"/"+tc.leaf, bytes.NewReader(tc.body))
			req.RemoteAddr = "192.168.1.50:51000"
			req.Header.Set("X-Plex-Token", tc.token)
			req.Header.Set("X-Plex-Client-Identifier", "posterflow")
			if tc.setCT {
				req.Header.Set("Content-Type", tc.contentType)
			}
			rec := httptest.NewRecorder()
			f.srv.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("%s /library/metadata/%s/%s status = %d, want %d (body=%q)", tc.method, key, tc.leaf, rec.Code, tc.want, rec.Body.String())
			}
		})
	}

	if thumb := f.get(t, "/library/metadata/"+key+"/thumb"); thumb.Code != http.StatusOK || !bytes.Equal(thumb.Body.Bytes(), posterJPEG) {
		t.Fatalf("uploaded poster mismatch: status=%d len=%d want=%d", thumb.Code, thumb.Body.Len(), len(posterJPEG))
	}
	if art := f.get(t, "/library/metadata/"+key+"/art"); art.Code != http.StatusOK || !bytes.Equal(art.Body.Bytes(), artJPEG) {
		t.Fatalf("uploaded art mismatch: status=%d len=%d want=%d", art.Code, art.Body.Len(), len(artJPEG))
	}
}
