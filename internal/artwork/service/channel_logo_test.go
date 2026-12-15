package service

import (
	"context"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/safefetch"
)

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
