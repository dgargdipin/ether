package app

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/artwork"
	artworkservice "github.com/braedonsaunders/ether/internal/artwork/service"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/state"
)

type disabledArtworkTransport struct{ png []byte }

func (transport disabledArtworkTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"image/png"}}, Body: io.NopCloser(bytes.NewReader(transport.png))}, nil
}

func TestPlexDisabledLocalOwnerArtworkAndStateWithoutServer(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Update(func(c *config.Config) error {
		c.Plex.Token = ""
		c.Frontends = map[string]config.Frontend{"plex": {Enabled: false}}
		c.Transcode.FFmpegPath = "/not-installed/ffmpeg"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	a, err := New(ctx, Options{DataDir: dir, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if _, mounted := a.frontends.registry.Instance("plex"); mounted || a.frontends.plex.HasRetainedServer() || a.plexMetaClose != nil {
		t.Fatal("disabled Plex was constructed")
	}
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	id, err := local.CreateOwner(ctx, "local-owner", "offline-test-password")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	viewer, err := a.users.ActiveUser(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	title := core.Title{Key: core.MovieKey(999), Type: core.TypeMovie, IDs: core.IDs{TMDB: 999}, Title: "Local artwork", PosterPath: "/test.jpg", Released: time.Unix(1, 0)}
	if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
		t.Fatal(err)
	}
	source := *a.artwork
	source.Variants = nil
	source.Metadata = nil
	source.Palettes = nil
	poster := makeTestPNG(t, 24, 36)
	source.Images = artworkservice.NewBackedRemoteCache(artwork.NewImages(artwork.ImagesOptions{
		MemoryBytes: 1024,
		HTTPClient:  &http.Client{Transport: disabledArtworkTransport{png: poster}},
		ImageURL:    source.ImageURL,
	}))
	req := frontend.ArtworkRequest{Viewer: viewer, Item: title.Key}
	images, complete, err := source.List(ctx, req)
	if err != nil || !complete || len(images) == 0 {
		t.Fatalf("local owner artwork: %+v %v %v", images, complete, err)
	}
	data, _, err := source.Read(ctx, req, images[0], frontend.ArtworkTransform{})
	if err != nil || !bytes.Equal(data, poster) {
		t.Fatalf("read: %d bytes, %v", len(data), err)
	}
	eventCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	events, err := a.sessionEvents.Subscribe(eventCtx, frontend.EventScope{Viewer: viewer, Protocol: "silo"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.state.Scrobble(state.WithOrigin(ctx, state.Origin{Surface: "jellyfin"}), id, title.Key); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"UserDataChanged", "WatchStateChanged"} {
		select {
		case ev := <-events:
			if ev.Type != want {
				t.Fatalf("event %s want %s", ev.Type, want)
			}
		case <-time.After(time.Second):
			t.Fatalf("missing %s without Plex", want)
		}
	}
	if _, mounted := a.frontends.registry.Instance("plex"); mounted || a.frontends.plex.HasRetainedServer() {
		t.Fatal("artwork or state constructed Plex")
	}
	if err := a.cfg.Update(func(c *config.Config) error { c.Server.MachineIdentifier = "late-mount-identity"; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := a.frontends.control.Toggle(ctx, "plex", true); err != nil {
		t.Fatal(err)
	}
	inst, ok := a.frontends.registry.Instance("plex")
	if !ok || !a.frontends.plex.HasRetainedServer() {
		t.Fatal("enable did not construct adapter")
	}
	handler := inst.Handler()
	root := httptest.NewRecorder()
	handler.ServeHTTP(root, httptest.NewRequest("GET", "/identity", nil))
	if root.Code != 200 || !strings.Contains(root.Body.String(), "late-mount-identity") {
		t.Fatalf("first mount ignored current identity: %d %s", root.Code, root.Body.String())
	}
	if err := a.frontends.control.Toggle(ctx, "plex", false); err != nil {
		t.Fatal(err)
	}
	if !a.frontends.plex.HasRetainedServer() {
		t.Fatal("unmount lost retained server")
	}
	disabled := httptest.NewRecorder()
	a.Handler().ServeHTTP(disabled, httptest.NewRequest("GET", "/identity", nil))
	if disabled.Code != 404 {
		t.Fatal("disabled route still dispatched")
	}
	if err := a.frontends.control.Toggle(ctx, "plex", true); err != nil {
		t.Fatal(err)
	}
	if inst2, ok := a.frontends.registry.Instance("plex"); !ok || inst2.Handler() != handler {
		t.Fatal("remount constructed a second server")
	}
	if err := a.frontends.control.Toggle(ctx, "plex", false); err != nil {
		t.Fatal(err)
	}
	a.frontends.close()
	if _, err := a.frontends.registry.Mount(ctx, "plex"); err == nil {
		t.Fatal("closed runtime remounted retained server")
	}
}
