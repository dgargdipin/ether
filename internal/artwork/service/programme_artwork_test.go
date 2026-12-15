package service

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/safefetch"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestProgrammeArtworkUsesConfiguredGuideOrigin(t *testing.T) {
	now := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/list.m3u":
			_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:-1 tvg-id=\"news\" tvg-logo=\"icon.png\",News\nhttps://example.invalid/live.m3u8\n")
		case "/guide.xml":
			_, _ = fmt.Fprintf(w, `<tv><channel id="news"><display-name>News</display-name></channel>
<programme channel="news" start="20261019120000 +0000" stop="20261019130000 +0000"><title>Headlines</title><icon src="http://%s/icon.png"/></programme>
<programme channel="news" start="20261019130000 +0000" stop="20261019140000 +0000"><title>Weather</title><icon src="https://%s/icon.png"/></programme></tv>`, r.Host, r.Host)
		case "/icon.png":
			w.Header().Set("Content-Type", "image/png")
			_ = png.Encode(w, image.NewRGBA(image.Rect(0, 0, 2, 2)))
		default:
			http.NotFound(w, r)
		}
	}))
	defer provider.Close()

	ctx := t.Context()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tv, err := livetv.New(livetv.Options{DB: db, Now: func() time.Time { return now }, HTTPClient: provider.Client(), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer tv.Close()
	_, err = tv.ImportSource(ctx, livetv.Source{
		ID: "news", Name: "News provider", GuideURL: provider.URL + "/guide.xml",
		PlaylistURL: strings.Replace(provider.URL, "127.0.0.1", "localhost", 1) + "/list.m3u",
	})
	if err != nil {
		t.Fatal(err)
	}

	var logs bytes.Buffer
	images := artwork.NewImages(artwork.ImagesOptions{HTTPClient: provider.Client(), Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	defer images.Close()
	source := Source{LiveTV: tv, URLImages: images}
	viewer := &core.User{ID: 1, IsOwner: true}
	programmes, err := tv.Guide(ctx, viewer, now, now.Add(2*time.Hour))
	if err != nil || len(programmes) != 2 {
		t.Fatalf("Guide() = %d programmes, %v", len(programmes), err)
	}
	read := func(p livetv.Programme) ([]byte, string, error) {
		t.Helper()
		req := frontend.ArtworkRequest{Viewer: viewer, Channel: p.ChannelID, Programme: p.ID}
		refs, _, err := source.List(ctx, req)
		if err != nil || len(refs) != 1 {
			t.Fatalf("List() = %v, %v", refs, err)
		}
		return source.Read(ctx, req, refs[0], frontend.ArtworkTransform{})
	}
	data, ct, err := read(programmes[0])
	if err != nil || ct != "image/png" || len(data) == 0 {
		t.Fatalf("provider icon = %d bytes, %q, %v", len(data), ct, err)
	}
	if _, _, err := read(programmes[1]); err == nil || !strings.Contains(logs.String(), `source="News provider"`) ||
		!strings.Contains(logs.String(), "blocked by network safety policy") {
		t.Fatalf("other scheme = %v, logs = %s", err, &logs)
	}
	if _, _, err := images.GetUntrustedURL(ctx, provider.URL+"/icon.png"); !errors.Is(err, safefetch.ErrBlocked) {
		t.Fatalf("public-only read of cached provider icon = %v", err)
	}
}
