package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	artworkservice "github.com/braedonsaunders/ether/internal/artwork/service"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/mediux"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
)

type mediuxSettingsTransport struct {
	poster      []byte
	movieID     int64
	calls       atomic.Int32
	imageCalls  atomic.Int32
	replacement atomic.Bool
	block       atomic.Bool
	started     chan struct{}
}

const mediuxSettingsReplacementID = "01939ed5-056e-7804-9199-2f2bd6380ffe"

func (f *mediuxSettingsTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	f.calls.Add(1)
	header := make(http.Header)
	var body io.Reader
	switch r.URL.Host + r.URL.Path {
	case mediux.APIHost + "/movie-set/" + routeSweepMediUXSetID:
		if f.block.Load() {
			close(f.started)
			<-r.Context().Done()
			return nil, r.Context().Err()
		}
		header.Set("Content-Type", "application/json")
		imageID := routeSweepMediUXPosterID
		if f.replacement.Load() {
			imageID = mediuxSettingsReplacementID
		}
		body = strings.NewReader(fmt.Sprintf(`{"data":{"kind":"movieSet",%s,"movie":{"id":%d,"title":"Local test movie","poster":{"id":%q,"extension":"jpg","language":"en"}}}}`,
			routeSweepMediUXHeader, f.movieID, imageID))
	case mediux.ImageHost + "/assets/original/" + routeSweepMediUXPosterID + ".jpg",
		mediux.ImageHost + "/assets/original/" + mediuxSettingsReplacementID + ".jpg":
		f.imageCalls.Add(1)
		header.Set("Content-Type", "image/jpeg")
		body = bytes.NewReader(f.poster)
	default:
		return nil, fmt.Errorf("unexpected MediUX request to %s", r.URL)
	}
	return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(body)}, nil
}

func TestMediUXIntegrationPausesRemoteWorkAndRetainsArtwork(t *testing.T) {
	if dsn, ok := store.NewTestPostgresTarget(t); ok {
		t.Setenv(config.DatabaseURLEnv, dsn)
	}
	var jpg bytes.Buffer
	if err := jpeg.Encode(&jpg, image.NewRGBA(image.Rect(0, 0, 2, 2)), nil); err != nil {
		t.Fatal(err)
	}
	transport := &mediuxSettingsTransport{poster: jpg.Bytes(), movieID: 91342, started: make(chan struct{})}
	a := setupTestAppConfigured(t, true, Options{fixtureMediUXTransport: transport}, func(cfg *config.Config) {
		cfg.Catalog.TMDBDisabled = true
	})
	ctx := t.Context()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	key := core.MovieKey(transport.movieID)
	title := core.Title{Key: key, Type: core.TypeMovie, Title: "Local test movie", IDs: core.IDs{TMDB: transport.movieID}, Released: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)}
	if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
		t.Fatal(err)
	}

	serve := func(reqCtx context.Context, method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/ether/api"+path, strings.NewReader(body)).WithContext(reqCtx)
		req.RemoteAddr = "127.0.0.1:1000"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Ether-Admin-Token", "test-owner")
		req.Header.Set("X-Ether-Request", "1")
		out := httptest.NewRecorder()
		a.Handler().ServeHTTP(out, req)
		return out
	}
	request := func(method, path, body string, status int) []byte {
		t.Helper()
		out := serve(ctx, method, path, body)
		if out.Code != status {
			t.Fatalf("%s %s = %d, want %d: %s", method, path, out.Code, status, out.Body)
		}
		return out.Body.Bytes()
	}
	assertSection := func(raw []byte, disabled bool) {
		t.Helper()
		var doc struct {
			Section string
			Value   struct{ Disabled *bool }
		}
		if err := json.Unmarshal(raw, &doc); err != nil || doc.Section != "mediux" || doc.Value.Disabled == nil || *doc.Value.Disabled != disabled {
			t.Fatalf("want MediUX disabled=%t, got %s (decode %v)", disabled, raw, err)
		}
	}
	toggle := func(disabled bool) {
		t.Helper()
		assertSection(request(http.MethodPut, "/config/mediux", fmt.Sprintf(`{"disabled":%t}`, disabled), http.StatusOK), disabled)
	}
	assertSection(request(http.MethodGet, "/config/mediux", "", http.StatusOK), false)
	var cfg struct {
		Config struct{ MediUX struct{ Disabled *bool } }
	}
	if err := json.Unmarshal(request(http.MethodGet, "/config", "", http.StatusOK), &cfg); err != nil || cfg.Config.MediUX.Disabled == nil || *cfg.Config.MediUX.Disabled {
		t.Fatalf("MediUX must default on: %+v, %v", cfg.Config.MediUX, err)
	}

	const root = "/artwork/mediux"
	previewBody := fmt.Sprintf(`{"input":%q,"setType":"movie","targetKey":%q}`, routeSweepMediUXSetID, key.String())
	var preview struct {
		PreviewID string
		Assets    []struct{ ID string }
	}
	if err := json.Unmarshal(request(http.MethodPost, root+"/preview", previewBody, http.StatusOK), &preview); err != nil || preview.PreviewID == "" || len(preview.Assets) != 1 {
		t.Fatalf("preview = %+v, %v", preview, err)
	}
	applyBody := fmt.Sprintf(`{"previewId":%q,"assetIds":[%q],"autoSync":true}`, preview.PreviewID, preview.Assets[0].ID)
	if raw := request(http.MethodPost, root+"/apply", applyBody, http.StatusOK); !bytes.Contains(raw, []byte(`"autoSync":false`)) {
		t.Fatalf("legacy apply can still enable automatic sync: %s", raw)
	}
	appPath := root + "/applications/" + preview.PreviewID
	var due int64
	if err := a.db.QueryRowContext(ctx, `SELECT next_sync FROM artwork_mediux_application WHERE id=?`, preview.PreviewID).Scan(&due); err != nil || due != 0 {
		t.Fatalf("manual apply scheduled a check: %d, %v", due, err)
	}
	if _, err := a.db.ExecContext(ctx, `UPDATE artwork_mediux_application SET next_sync=1 WHERE id=?`, preview.PreviewID); err != nil {
		t.Fatal(err)
	}
	toggle(true)
	assertSection(request(http.MethodGet, "/config/mediux", "", http.StatusOK), true)
	var legacy struct{ Config map[string]json.RawMessage }
	if err := json.Unmarshal(request(http.MethodGet, "/config", "", http.StatusOK), &legacy); err != nil {
		t.Fatal(err)
	}
	delete(legacy.Config, "mediux")
	legacyBody, err := json.Marshal(legacy.Config)
	if err != nil {
		t.Fatal(err)
	}
	request(http.MethodPut, "/config", string(legacyBody), http.StatusOK)
	assertSection(request(http.MethodGet, "/config/mediux", "", http.StatusOK), true)
	calls := transport.calls.Load()
	if err := a.db.QueryRowContext(ctx, `SELECT next_sync FROM artwork_mediux_application WHERE id=?`, preview.PreviewID).Scan(&due); err != nil || due != 1 {
		t.Fatalf("legacy schedule was claimed: %d, %v", due, err)
	}
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, root + "/sets?targetKey=" + key.String(), ""},
		{http.MethodPost, root + "/preview", previewBody},
		{http.MethodPost, root + "/apply", applyBody},
		{http.MethodPost, appPath + "/sync", ""},
		{http.MethodGet, root + "/previews/" + preview.PreviewID + "/images/" + preview.Assets[0].ID, ""},
		{http.MethodGet, root + "/thumbnails/movie/" + routeSweepMediUXSetID, ""},
	} {
		if raw := request(tc.method, tc.path, tc.body, http.StatusConflict); !bytes.Contains(raw, []byte(`"code":"disabled"`)) {
			t.Fatalf("%s %s did not report disabled: %s", tc.method, tc.path, raw)
		}
	}
	if transport.calls.Load() != calls {
		t.Fatal("disabled operation contacted MediUX")
	}
	assertPoster := func() {
		t.Helper()
		stored, err := a.catalog.CachedGet(ctx, key)
		if err != nil || stored == nil {
			t.Fatalf("read fixture title: %v", err)
		}
		data, ct, err := a.artwork.ReadTitleOwnerArtwork(ctx, stored, frontend.ImagePoster)
		if err != nil || ct != "image/jpeg" || !bytes.Equal(data, jpg.Bytes()) {
			t.Fatalf("applied poster changed: type %s, %d bytes, %v", ct, len(data), err)
		}
	}
	assertPoster()
	posterPath := "/catalog/title/" + key.String() + "/manual-artwork/poster"
	response := serve(ctx, http.MethodGet, posterPath, "")
	if response.Code != http.StatusOK || !bytes.Equal(response.Body.Bytes(), jpg.Bytes()) ||
		response.Header().Get("X-Ether-Mediux-Artwork") != "1" ||
		response.Header().Get("X-Ether-Mediux-Creator") != "sexten" ||
		response.Header().Get("X-Ether-Mediux-Creator-URL") != "https://api.mediux.io/users/sexten" ||
		response.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("applied poster response: %d %v", response.Code, response.Header())
	}
	if raw := request(http.MethodGet, root+"/applications?targetKey="+key.String(), "", http.StatusOK); !bytes.Contains(raw, []byte(`"autoSync":false`)) {
		t.Fatalf("application still offers automatic sync: %s", raw)
	}

	toggle(false)
	if raw := request(http.MethodPost, appPath+"/sync", "", http.StatusOK); !bytes.Contains(raw, []byte(`"preview":null`)) ||
		!bytes.Contains(raw, []byte(`"changed":0`)) {
		t.Fatalf("unchanged set returned an update: %s", raw)
	}
	transport.block.Store(true)
	jobCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	done := make(chan struct{})
	result := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		defer close(done)
		result <- serve(jobCtx, http.MethodPost, appPath+"/sync", "")
	}()
	t.Cleanup(func() { cancel(); <-done })
	select {
	case <-transport.started:
	case <-jobCtx.Done():
		t.Fatal("explicit check never contacted MediUX")
	}
	toggle(true)
	select {
	case <-done:
		if out := <-result; out.Code != http.StatusConflict || !bytes.Contains(out.Body.Bytes(), []byte(`"code":"disabled"`)) {
			t.Fatalf("disabled in-flight check: %d %s", out.Code, out.Body)
		}
	case <-jobCtx.Done():
		t.Fatal("turning MediUX off did not cancel the active provider request")
	}
	transport.block.Store(false)
	transport.replacement.Store(true)
	toggle(false)
	images := transport.imageCalls.Load()
	var update struct {
		Changed         int
		ChangedAssetIDs []string
		Preview         struct {
			PreviewID string
			Assets    []struct{ ID string }
		}
	}
	raw := request(http.MethodPost, appPath+"/sync", "", http.StatusOK)
	if err := json.Unmarshal(raw, &update); err != nil || update.Changed != 1 || len(update.ChangedAssetIDs) != 1 ||
		update.Preview.PreviewID == "" || len(update.Preview.Assets) != 1 || update.ChangedAssetIDs[0] != update.Preview.Assets[0].ID {
		t.Fatalf("update did not return an actionable preview: %s (%v)", raw, err)
	}
	if transport.imageCalls.Load() != images {
		t.Fatal("checking for updates downloaded artwork")
	}
	assertPoster()
	toggle(true)
	// Older records may identify the active bytes without a verified creator.
	var assetPayload []byte
	if err := a.db.QueryRowContext(ctx, `SELECT payload FROM artwork_mediux_asset WHERE application=? AND asset=?`, preview.PreviewID, preview.Assets[0].ID).Scan(&assetPayload); err != nil {
		t.Fatal(err)
	}
	var legacyAsset artworkservice.MediUXPreviewAsset
	if err := json.Unmarshal(assetPayload, &legacyAsset); err != nil {
		t.Fatal(err)
	}
	legacyAsset.Source.Creator = nil
	legacyAsset.Source.Set = mediux.Ref{}
	assetPayload, err = json.Marshal(legacyAsset)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.ExecContext(ctx, `UPDATE artwork_mediux_asset SET payload=? WHERE application=? AND asset=?`, string(assetPayload), preview.PreviewID, preview.Assets[0].ID); err != nil {
		t.Fatal(err)
	}
	response = serve(ctx, http.MethodGet, posterPath, "")
	if response.Code != http.StatusOK || !bytes.Equal(response.Body.Bytes(), jpg.Bytes()) ||
		response.Header().Get("X-Ether-Mediux-Artwork") != "1" || response.Header().Get("X-Ether-Mediux-Creator") != "" {
		t.Fatalf("uncredited Mediux poster response: %d %v", response.Code, response.Header())
	}
	request(http.MethodPatch, appPath, `{"skipTitleOverlays":true}`, http.StatusOK)
	request(http.MethodPost, appPath+"/revert", `{}`, http.StatusOK)
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.artwork.Upload(ctx, frontend.ArtworkRequest{Viewer: owner, Item: key}, frontend.ImagePoster, jpg.Bytes(), "image/jpeg"); err != nil {
		t.Fatal(err)
	}
	response = serve(ctx, http.MethodGet, posterPath, "")
	if response.Code != http.StatusOK || !bytes.Equal(response.Body.Bytes(), jpg.Bytes()) ||
		response.Header().Get("X-Ether-Mediux-Artwork") != "" ||
		response.Header().Get("X-Ether-Mediux-Creator") != "" || response.Header().Get("X-Ether-Mediux-Creator-URL") != "" {
		t.Fatalf("separate upload inherited attribution: %d %v", response.Code, response.Header())
	}
}
