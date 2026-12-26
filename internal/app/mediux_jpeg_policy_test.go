package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/mediux"
	"github.com/braedonsaunders/ether/internal/plextv"
)

const mediuxJPEGAliasID = "a1b2c3d4-1122-4455-8899-abcdef123456"

type mediuxJPEGPolicyFixture struct {
	mu        sync.Mutex
	enabled   bool
	requests  []string
	posterPNG []byte
	copyJPEG  []byte
}

func (f *mediuxJPEGPolicyFixture) RoundTrip(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := req.URL.Host + req.URL.Path
	if tag := req.Header.Get("If-None-Match"); tag != "" {
		path += " " + tag
	}
	f.requests = append(f.requests, path)
	header := make(http.Header)
	status := http.StatusOK
	var body io.Reader = strings.NewReader("")
	switch req.URL.Host + req.URL.Path {
	case mediux.APIHost + "/config":
		tag := fmt.Sprintf(`"jpg-%t"`, f.enabled)
		header.Set("ETag", tag)
		if req.Header.Get("If-None-Match") == tag {
			status = http.StatusNotModified
		} else {
			body = strings.NewReader(fmt.Sprintf(`{"data":{"images":{"areas":{"assets":{"jpg":%t}}}}}`, f.enabled))
		}
	case mediux.APIHost + "/movie-set/" + routeSweepMediUXSetID:
		body = strings.NewReader(fmt.Sprintf(`{"data":{"kind":"movieSet",%s,"movie":{"id":6094,"poster":{"id":%q,"extension":"png"},"backdrop":{"id":%q,"extension":"avif"}}}}`,
			routeSweepMediUXHeader, mediuxJPEGAliasID, routeSweepMediUXPosterID))
	case mediux.ImageHost + "/assets/original/" + mediuxJPEGAliasID + ".png":
		body = bytes.NewReader(f.posterPNG)
	case mediux.ImageHost + "/assets/original/" + routeSweepMediUXPosterID + ".avif":
		body = bytes.NewReader(routeSweepMediUXPoster)
	case mediux.ImageHost + "/assets/jpg/" + mediuxJPEGAliasID + ".jpg":
		if !f.enabled {
			return nil, fmt.Errorf("JPG copy requested with the flag off: %s", req.URL)
		}
		status = http.StatusNotFound
	case mediux.ImageHost + "/assets/jpg/" + routeSweepMediUXPosterID + ".jpg":
		if !f.enabled {
			return nil, fmt.Errorf("JPG copy requested with the flag off: %s", req.URL)
		}
		body = bytes.NewReader(f.copyJPEG)
	default:
		return nil, fmt.Errorf("unexpected Mediux request: %s", req.URL)
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(body)}, nil
}

func TestMediUXManualJPEGPolicyFallsBackToVerifiedOriginals(t *testing.T) {
	var pngBytes, jpegBytes bytes.Buffer
	im := image.NewRGBA(image.Rect(0, 0, 4, 6))
	if err := png.Encode(&pngBytes, im); err != nil {
		t.Fatal(err)
	}
	if err := jpeg.Encode(&jpegBytes, im, nil); err != nil {
		t.Fatal(err)
	}
	fixture := &mediuxJPEGPolicyFixture{posterPNG: pngBytes.Bytes(), copyJPEG: jpegBytes.Bytes()}
	a := setupTestAppConfigured(t, true, Options{fixtureMediUXTransport: fixture}, func(cfg *config.Config) {
		cfg.Catalog.TMDBDisabled = true
	})
	ctx := t.Context()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	key := core.MovieKey(6094)
	title := core.Title{Key: key, Type: core.TypeMovie, Title: "Artwork fixture", IDs: core.IDs{TMDB: 6094},
		Released: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)}
	if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
		t.Fatal(err)
	}
	const root = "/ether/api/artwork/mediux"
	request := func(method, path, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
		req.RemoteAddr = "127.0.0.1:1000"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Ether-Admin-Token", "test-owner")
		req.Header.Set("X-Ether-Request", "1")
		out := httptest.NewRecorder()
		a.Handler().ServeHTTP(out, req)
		if out.Code != status {
			t.Fatalf("%s %s: %d %s, want %d", method, path, out.Code, out.Body, status)
		}
		return out
	}
	type previewWire struct {
		PreviewID string
		Assets    []struct{ ID, Kind, FullURL string }
	}
	preview := func(input string) previewWire {
		t.Helper()
		var p previewWire
		body := fmt.Sprintf(`{"input":%q,"setType":"movie","targetKey":%q}`, input, key.String())
		out := request(http.MethodPost, root+"/preview", body, http.StatusOK)
		if err := json.Unmarshal(out.Body.Bytes(), &p); err != nil || p.PreviewID == "" || len(p.Assets) == 0 {
			t.Fatalf("preview = %s (%v)", out.Body, err)
		}
		return p
	}
	const alias = "https://img.mediux.io/assets/jpg/" + mediuxJPEGAliasID + ".jpg"
	yaml := "metadata:\n  movie-6094-set-" + routeSweepMediUXSetID + ":\n    run_definition: movie\n    match: {mapping_id: 6094}\n    url_poster: " + alias
	p := preview(yaml)
	fullPNG := request(http.MethodGet, p.Assets[0].FullURL, "", http.StatusOK)
	if !bytes.Equal(fullPNG.Body.Bytes(), pngBytes.Bytes()) || fullPNG.Header().Get("Content-Type") != "image/png" {
		t.Fatal("explicit YAML alias did not use its verified original PNG")
	}
	apply := func(id, asset string, status int) *httptest.ResponseRecorder {
		t.Helper()
		return request(http.MethodPost, root+"/apply", fmt.Sprintf(`{"previewId":%q,"assetIds":[%q]}`, id, asset), status)
	}
	apply(p.PreviewID, p.Assets[0].ID, http.StatusOK)
	stored, err := a.catalog.StoredTitle(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if art, ct, err := a.artwork.ReadTitleOwnerArtwork(ctx, stored, frontend.ImagePoster); err != nil ||
		ct != "image/png" || !bytes.Equal(art, pngBytes.Bytes()) {
		t.Fatalf("applied YAML original = %d %s (%v)", len(art), ct, err)
	}

	native := preview(routeSweepMediUXSetID)
	if len(native.Assets) < 2 || native.Assets[1].Kind != "backdrop" {
		t.Fatalf("native preview assets = %+v", native.Assets)
	}
	avif := native.Assets[1]
	fullAVIF := request(http.MethodGet, avif.FullURL, "", http.StatusOK)
	if !bytes.Equal(fullAVIF.Body.Bytes(), routeSweepMediUXPoster) || fullAVIF.Header().Get("Content-Type") != "image/avif" {
		t.Fatal("explicit full preview did not return the bounded native AVIF")
	}
	if out := apply(native.PreviewID, avif.ID, http.StatusUnprocessableEntity); !bytes.Contains(out.Body.Bytes(), []byte(`"unsupported_image"`)) {
		t.Fatalf("AVIF apply should report its unsupported format: %s", out.Body)
	}

	fixture.mu.Lock()
	fixture.enabled = true
	fixture.mu.Unlock()
	copyMissing := request(http.MethodGet, p.Assets[0].FullURL, "", http.StatusOK)
	if !bytes.Equal(copyMissing.Body.Bytes(), pngBytes.Bytes()) {
		t.Fatal("missing authorized JPG copy did not fall back to the original")
	}
	apply(native.PreviewID, avif.ID, http.StatusOK)
	stored, err = a.catalog.StoredTitle(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if data, ct, err := a.artwork.ReadTitleOwnerArtwork(ctx, stored, frontend.ImageBackdrop); err != nil ||
		ct != "image/jpeg" || !bytes.Equal(data, jpegBytes.Bytes()) {
		t.Fatalf("applied authorized JPG copy = %d %s (%v)", len(data), ct, err)
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	want := []string{
		mediux.APIHost + "/movie-set/" + routeSweepMediUXSetID,
		mediux.APIHost + "/config",
		mediux.ImageHost + "/assets/original/" + mediuxJPEGAliasID + ".png",
		mediux.APIHost + `/config "jpg-false"`,
		mediux.APIHost + "/movie-set/" + routeSweepMediUXSetID,
		mediux.APIHost + `/config "jpg-false"`,
		mediux.ImageHost + "/assets/original/" + routeSweepMediUXPosterID + ".avif",
		mediux.APIHost + `/config "jpg-false"`,
		mediux.APIHost + `/config "jpg-false"`,
		mediux.ImageHost + "/assets/jpg/" + mediuxJPEGAliasID + ".jpg",
		mediux.APIHost + `/config "jpg-true"`,
		mediux.ImageHost + "/assets/jpg/" + routeSweepMediUXPosterID + ".jpg",
	}
	if !slices.Equal(fixture.requests, want) {
		t.Fatalf("provider requests = %q, want %q", fixture.requests, want)
	}
}
