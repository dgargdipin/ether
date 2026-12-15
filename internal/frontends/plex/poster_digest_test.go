package plex

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/artwork"
	artworkservice "github.com/braedonsaunders/ether/internal/artwork/service"
	"github.com/braedonsaunders/ether/internal/core"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
	"github.com/braedonsaunders/ether/internal/store"
)

// Posters served from the shared image store reuse the store's digests on
// warm requests; the ETag must still be the hash of the bytes sent, stay the
// same across requests, differ between posters and answer revalidation. Both
// with a plain disk cache and with the artwork vault production uses.
func TestStoredPosterETagFromDigest(t *testing.T) {
	t.Run("disk", func(t *testing.T) {
		testStoredPosterETagFromDigest(t, true, func(o artwork.ImagesOptions) artwork.ImagesOptions {
			o.Dir = t.TempDir()
			return o
		})
	})
	t.Run("vault", func(t *testing.T) {
		db := store.OpenTest(t)
		// InvalidateTMDB does not reach artwork the vault keeps, so the
		// replacement check runs on the disk cache only.
		testStoredPosterETagFromDigest(t, false, func(o artwork.ImagesOptions) artwork.ImagesOptions {
			o.Database, o.PackDir, o.Node = db, t.TempDir(), "test"
			return o
		})
	})
}

func testStoredPosterETagFromDigest(t *testing.T, replace bool, with func(artwork.ImagesOptions) artwork.ImagesOptions) {
	poster := func(i int) []byte {
		img := image.NewRGBA(image.Rect(0, 0, 200, 300))
		for y := 0; y < 300; y++ {
			for x := 0; x < 200; x++ {
				img.SetRGBA(x, y, color.RGBA{R: uint8(x + i*90), G: uint8(y), B: uint8(i * 120), A: 255})
			}
		}
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, img, nil); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	var mu sync.Mutex
	sources := map[string][]byte{"/a1.jpg": poster(0), "/b2.jpg": poster(1)}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		data, ok := sources["/"+path.Base(r.URL.Path)]
		mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write(data)
	}))
	defer upstream.Close()
	imageURL := func(p, size string) string { return upstream.URL + "/t/p/" + size + p }
	images := artwork.NewImages(with(artwork.ImagesOptions{HTTPClient: upstream.Client(), ImageURL: imageURL}))
	defer images.Close()
	f := newFixture(func(d *testServerDeps) { setDepsHTTPClient(d, upstream.Client()) })
	defer f.srv.Close()
	f.srv.setImageURL(imageURL)
	f.srv.setImages(artworkservice.NewBackedRemoteCache(images))
	hdr := []string{"X-Plex-Product", "Plex for Android (Mobile)", "X-Plex-Platform", "Android"}
	seen := map[string]string{}
	targets := map[string]string{}
	for i, name := range []string{"/a1.jpg", "/b2.jpg"} {
		title := fightClub
		title.Key = core.MovieKey(int64(920000 + i))
		title.PosterPath = name
		f.catalog.titles[title.Key] = title
		target := "/photo/:/transcode?width=150&height=225&minSize=1&upscale=1&format=jpeg&url=" + url.QueryEscape("/library/metadata/"+title.Key.String()+"/thumb/1")
		targets[name] = target
		var first string
		for round := range 3 { // cold, then warm twice
			rec := f.get(t, target, hdr...)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s round %d: status %d", name, round, rec.Code)
			}
			etag := rec.Header().Get("ETag")
			if want := kitimages.ETag(rec.Body.Bytes(), rec.Header().Get("Content-Type")); etag != want {
				t.Fatalf("%s round %d: ETag %s, the body hashes to %s", name, round, etag, want)
			}
			if round == 0 {
				first = etag
			} else if etag != first {
				t.Fatalf("%s round %d: ETag changed from %s to %s", name, round, first, etag)
			}
		}
		rec := f.get(t, target, append(append([]string{}, hdr...), "If-None-Match", first)...)
		if rec.Code != http.StatusNotModified {
			t.Fatalf("%s revalidation: status %d", name, rec.Code)
		}
		if other, dup := seen[first]; dup {
			t.Fatalf("%s and %s share ETag %s", other, name, first)
		}
		seen[first] = name
	}
	if !replace {
		return
	}

	// New artwork under the same path: the old validator gets the new bytes
	// with their own ETag, which then revalidates.
	var oldTag string
	for tag, name := range seen {
		if name == "/a1.jpg" {
			oldTag = tag
		}
	}
	mu.Lock()
	sources["/a1.jpg"] = poster(2)
	mu.Unlock()
	images.InvalidateTMDB([]string{"/a1.jpg"})
	rec := f.get(t, targets["/a1.jpg"], append(append([]string{}, hdr...), "If-None-Match", oldTag)...)
	newTag := rec.Header().Get("ETag")
	if rec.Code != http.StatusOK || newTag == oldTag || newTag != kitimages.ETag(rec.Body.Bytes(), rec.Header().Get("Content-Type")) {
		t.Fatalf("replaced poster with the old validator: status %d, ETag %s (old %s)", rec.Code, newTag, oldTag)
	}
	if rec := f.get(t, targets["/a1.jpg"], append(append([]string{}, hdr...), "If-None-Match", newTag)...); rec.Code != http.StatusNotModified {
		t.Fatalf("replaced poster with the new validator: status %d", rec.Code)
	}
}
