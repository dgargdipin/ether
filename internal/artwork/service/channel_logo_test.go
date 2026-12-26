package service

import (
	"context"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/safefetch"
	"github.com/braedonsaunders/ether/internal/store"
)

type channelPageTV map[string]livetv.Channel

func (f channelPageTV) PermittedChannels(_ context.Context, _ *core.User, ids []string) (map[string]livetv.Channel, error) {
	out := make(map[string]livetv.Channel, len(ids))
	for _, id := range ids {
		if channel, ok := f[id]; ok {
			out[id] = channel
		}
	}
	return out, nil
}

func TestChannelArtworkPageBatchesMetadataForAuthorizedLogos(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	db := store.OpenTest(t)
	q := NewMetadataQueue(ctx, db, func(_ context.Context, id int64) (*core.User, error) {
		return &core.User{ID: id}, nil
	}, func(context.Context, frontend.ArtworkRequest, frontend.Image, frontend.ArtworkTransform) ([]byte, string, error) {
		t.Error("listing tried to fetch image bytes")
		return nil, "", core.ErrNotAvailable
	})
	t.Cleanup(func() {
		cancel()
		q.Wait()
	})
	channels := make(channelPageTV)
	ids := make([]string, 0, 22)
	for n := range 20 {
		id := strconv.Itoa(n)
		ids = append(ids, id)
		channels[id] = livetv.Channel{ID: id, Name: "News " + id}
	}
	first := channels[ids[0]]
	hidden := livetv.Channel{ID: "hidden", Name: "Hidden"}
	ids = append(ids, first.ID, hidden.ID)
	source := Source{LiveTV: channels, Metadata: q.Get}
	source.BindMetadata(q)
	viewer := &core.User{ID: 1}
	seed := func(channel livetv.Channel, blur string) frontend.Image {
		t.Helper()
		img := source.ChannelImage(viewer, channel)
		req := frontend.ArtworkRequest{Viewer: viewer, Channel: channel.ID}
		_, err := db.ExecContext(ctx, `INSERT INTO artwork_image_metadata(image_key,width,height,blurhash,thumbhash,used_at) VALUES(?,?,?,?,?,?)`,
			artworkMetadataKey(req, img), 8, 6, blur, "thumb", time.Now().Unix())
		if err != nil {
			t.Fatal(err)
		}
		return img
	}
	firstImage := seed(first, "first")
	seed(hidden, "hidden")
	read := func(viewer *core.User, wantQueries, wantRows int64) map[string][]frontend.Image {
		t.Helper()
		readCtx, stats := store.WithQueryStats(ctx)
		prepared, err := source.PrepareChannelArtwork(readCtx, viewer, ids)
		if err != nil {
			t.Fatal(err)
		}
		page := source.ListChannelPage(prepared, viewer, core.Device{}, ids)
		if stats.Queries() != wantQueries || stats.Rows() != wantRows || stats.Writes() != 0 {
			t.Fatalf("metadata reads=%d rows=%d writes=%d, want %d reads and %d rows", stats.Queries(), stats.Rows(), stats.Writes(), wantQueries, wantRows)
		}
		return page
	}
	page := read(viewer, 1, 1)
	if len(page) != 20 || page[hidden.ID] != nil {
		t.Fatalf("expected all 20 permitted channels and no hidden channel, got %d channels", len(page))
	}
	if got := page[first.ID]; len(got) != 1 || got[0].Tag != firstImage.Tag || got[0].BlurHash != "first" || got[0].ThumbHash != "thumb" || got[0].Width != 8 || got[0].Height != 6 {
		t.Fatalf("stored metadata missing from first logo: %+v", got)
	}
	if got := page[ids[1]]; len(got) != 1 || got[0].Tag == "" || got[0].BlurHash != "" {
		t.Fatalf("missing metadata should still return a logo: %+v", got)
	}
	other := read(&core.User{ID: 2}, 1, 0)
	if got := other[first.ID]; len(got) != 1 || got[0].Tag == firstImage.Tag || got[0].BlurHash != "" {
		t.Fatalf("another viewer inherited the first viewer's artwork: %+v", got)
	}
	first.Logo = "https://example.invalid/updated.png"
	channels[first.ID] = first
	updatedImage := seed(first, "updated")
	delete(channels, ids[1])
	updated := read(viewer, 1, 1)
	if got := updated[first.ID]; len(got) != 1 || got[0].Tag != updatedImage.Tag || got[0].Tag == firstImage.Tag || got[0].BlurHash != "updated" {
		t.Fatalf("changed logo retained old metadata: %+v", got)
	}
	if updated[ids[1]] != nil {
		t.Fatal("channel was still returned after its permission was removed")
	}

	// A larger page still uses bounded reads and returns the last channel.
	for n := 20; n < 130; n++ {
		id := strconv.Itoa(n)
		ids = append(ids, id)
		channels[id] = livetv.Channel{ID: id, Name: "News " + id}
	}
	if got := read(viewer, 2, 0); len(got) != 129 || len(got["129"]) != 1 {
		t.Fatalf("expected all 129 permitted channels across both batches, got %d", len(got))
	}
}

type channelLogoTV struct {
	channel   livetv.Channel
	origin    string
	guideLogo string
}

func (f channelLogoTV) PermittedChannels(_ context.Context, _ *core.User, ids []string) (map[string]livetv.Channel, error) {
	out := make(map[string]livetv.Channel, len(ids))
	for _, id := range ids {
		if id == f.channel.ID {
			out[id] = f.channel
		}
	}
	return out, nil
}

func (f channelLogoTV) ChannelLogoContext(ctx context.Context, _ livetv.Channel, rawURL string, _ bool) context.Context {
	return safefetch.WithTrustedOriginFor(ctx, f.origin, rawURL)
}

func (f channelLogoTV) GuideChannelLogo(_ context.Context, _ livetv.Channel) string {
	return f.guideLogo
}

func TestChannelLogoReadUsesSourceBoundContext(t *testing.T) {
	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.Header().Set("Content-Type", "image/png")
		_ = png.Encode(w, image.NewRGBA(image.Rect(0, 0, 2, 2)))
	}))
	defer srv.Close()

	channel := livetv.Channel{ID: "private", Name: "Private", Logo: srv.URL + "/logo.png"}
	images := artwork.NewImages(artwork.ImagesOptions{HTTPClient: srv.Client()})
	defer images.Close()
	source := Source{LiveTV: channelLogoTV{channel: channel, origin: srv.URL}, URLImages: images}
	viewer := &core.User{ID: 1}
	request := frontend.ArtworkRequest{Viewer: viewer, Channel: channel.ID}
	logo := source.ChannelImage(viewer, channel)

	data, contentType, err := source.Read(context.Background(), request, logo, frontend.ArtworkTransform{})
	if err != nil || len(data) == 0 || contentType != "image/png" {
		t.Fatalf("Read() = %d bytes, %q, %v", len(data), contentType, err)
	}
	guideOnly := livetv.Channel{ID: channel.ID, Name: channel.Name, GuideID: "xmltv"}
	source.LiveTV = channelLogoTV{channel: guideOnly, origin: srv.URL, guideLogo: srv.URL + "/guide.png"}
	data, contentType, err = source.Read(context.Background(), request, source.ChannelImage(viewer, guideOnly), frontend.ArtworkTransform{})
	if err != nil || len(data) == 0 || contentType != "image/png" {
		t.Fatalf("guide logo Read() = %d bytes, %q, %v", len(data), contentType, err)
	}
	if requests != 2 {
		t.Fatalf("private source requests = %d, want 2", requests)
	}

}
