package mediabrowser

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

// base is a field, not an embedding: embedding frontendtest.Sessions would
// hide its Sessions method behind a field of the same name.
type tileSessions struct {
	base        frontendtest.Sessions
	offer       bool
	coldRuntime time.Duration
	failed      bool
}

func (s tileSessions) Markers(ctx context.Context, a frontend.SessionAccess, id string) (frontend.SessionMarkers, error) {
	return s.base.Markers(ctx, a, id)
}

func (t tileSessions) Plan(c context.Context, r frontend.PlanRequest) (frontend.PlayPlan, error) {
	return t.base.Plan(c, r)
}
func (t tileSessions) Open(c context.Context, r frontend.OpenRequest) (frontend.Session, error) {
	return t.base.Open(c, r)
}
func (t tileSessions) StartStream(c context.Context, a frontend.SessionAccess, id string, r frontend.StreamRequest) (string, error) {
	return t.base.StartStream(c, a, id, r)
}
func (t tileSessions) SubtitleURL(c context.Context, a frontend.SessionAccess, id string, index int, format string) (string, error) {
	return t.base.SubtitleURL(c, a, id, index, format)
}
func (t tileSessions) ServeMedia(w http.ResponseWriter, r *http.Request) { t.base.ServeMedia(w, r) }
func (t tileSessions) Report(c context.Context, a frontend.SessionAccess, id string, line frontend.Timeline) error {
	return t.base.Report(c, a, id, line)
}
func (t tileSessions) KeepAlive(c context.Context, a frontend.SessionAccess, id string) error {
	return t.base.KeepAlive(c, a, id)
}
func (t tileSessions) Stop(c context.Context, a frontend.SessionAccess, id string) error {
	return t.base.Stop(c, a, id)
}
func (t tileSessions) Command(c context.Context, actor *core.Viewer, id string, cmd frontend.Command) error {
	return t.base.Command(c, actor, id, cmd)
}
func (t tileSessions) UpdateCapabilities(c context.Context, a frontend.SessionAccess, v frontend.SessionCapabilities) error {
	return t.base.UpdateCapabilities(c, a, v)
}
func (t tileSessions) Capabilities(c context.Context, a frontend.SessionAccess) (frontend.SessionCapabilities, error) {
	return t.base.Capabilities(c, a)
}
func (t tileSessions) Sessions(c context.Context, a frontend.SessionAccess) ([]frontend.Session, error) {
	return t.base.Sessions(c, a)
}
func (t tileSessions) Recover(c context.Context, id, url string, at time.Duration) error {
	return t.base.Recover(c, id, url, at)
}
func (t tileSessions) TranscodeFor(c context.Context, id string) (core.HLSSession, bool) {
	return t.base.TranscodeFor(c, id)
}
func (t tileSessions) Events(c context.Context, s frontend.EventScope) (<-chan frontend.Event, error) {
	return t.base.Events(c, s)
}
func (t tileSessions) TrickplayAvailable(id string) bool     { return t.base.TrickplayAvailable(id) }
func (t tileSessions) TrickplayBIF(id string) ([]byte, bool) { return t.base.TrickplayBIF(id) }
func (t tileSessions) TrickplayFrame(id string, at time.Duration) ([]byte, bool) {
	return t.base.TrickplayFrame(id, at)
}
func (t tileSessions) CancelTrickplay(id string) { t.base.CancelTrickplay(id) }

func (t tileSessions) TrickplayOffer(context.Context, frontend.SessionAccess, core.RatingKey) (frontend.TrickplayOffer, bool) {
	if !t.offer {
		return frontend.TrickplayOffer{}, false
	}
	if t.coldRuntime > 0 {
		offer, ok := frontend.DescribeTrickplay(t.coldRuntime, 10*time.Second, 320)
		offer.Failed = t.failed
		return offer, ok && !t.failed
	}
	return frontend.TrickplayOffer{Width: 320, Height: 180, Columns: 10, Rows: 10, Count: 4, Interval: 10e9, Bandwidth: 8000}, true
}

func (t tileSessions) TrickplaySheet(context.Context, frontend.SessionAccess, core.RatingKey, int) ([]byte, error) {
	if t.coldRuntime > 0 {
		return nil, frontend.ErrNotAvailable
	}
	return []byte{0xff, 0xd8, 0xff, 0xd9}, nil
}

func TestJellyfinTrickplayRouteUsesBorrowedTiles(t *testing.T) {
	viewer := &frontend.Viewer{ID: 1}
	key := core.RatingKey(5)
	host := frontend.Host{
		Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }},
		Experience: frontendtest.Experience{ItemFunc: func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
			return frontend.ItemDetail{Title: frontend.Title{Key: key, Type: "movie", Title: "Buck Bunny"}, Tracks: []frontend.StreamInfo{{Type: "video", Width: 3840, Height: 2160}}}, nil
		}},
		Sessions: tileSessions{offer: true},
	}
	inst, err := mount(context.Background(), host, "test", "jellyfin")
	if err != nil {
		t.Fatal(err)
	}
	id := ids.RatingKeyGUID(key)
	detail := httptest.NewRequest(http.MethodGet, "/Items/"+id, nil)
	detail.Header.Set("X-Emby-Token", "grant")
	dw := httptest.NewRecorder()
	inst.Handler().ServeHTTP(dw, detail)
	if dw.Code != 200 || !strings.Contains(dw.Body.String(), `"Trickplay":{"`+id+`":{"320":`) || !strings.Contains(dw.Body.String(), `"TileWidth":10`) || !strings.Contains(dw.Body.String(), `"Interval":10000`) {
		t.Fatal(dw.Code, dw.Body.String())
	}
	// The combined browse shell must preserve the playback dimensions while
	// the final attachment replaces the detail DTO's empty trickplay shell.
	for _, field := range []string{`"Width":3840`, `"Height":2160`, `"IsHD":true`, `"ChannelId":null`} {
		if !strings.Contains(dw.Body.String(), field) {
			t.Fatalf("combined detail missing %s: %s", field, dw.Body.String())
		}
	}
	sheet := httptest.NewRequest(http.MethodGet, "/Videos/"+id+"/Trickplay/320/0.jpg", nil)
	sheet.Header.Set("X-Emby-Token", "grant")
	sw := httptest.NewRecorder()
	inst.Handler().ServeHTTP(sw, sheet)
	if sw.Code != 200 || sw.Header().Get("Content-Type") != "image/jpeg" || sw.Body.Len() == 0 {
		t.Fatal(sw.Code, sw.Header(), sw.Body.Bytes())
	}
	etag := sw.Header().Get("ETag")
	if etag == "" || sw.Header().Get("Cache-Control") == "" {
		t.Fatalf("sheet lacks validators: %v", sw.Header())
	}
	again := httptest.NewRequest(http.MethodGet, "/Videos/"+id+"/Trickplay/320/0.jpg", nil)
	again.Header.Set("X-Emby-Token", "grant")
	again.Header.Set("If-None-Match", etag)
	aw := httptest.NewRecorder()
	inst.Handler().ServeHTTP(aw, again)
	if aw.Code != http.StatusNotModified || aw.Body.Len() != 0 {
		t.Fatalf("revalidation = %d with %d body bytes", aw.Code, aw.Body.Len())
	}
	wrong := httptest.NewRequest(http.MethodGet, "/Videos/"+id+"/Trickplay/160/0.jpg", nil)
	wrong.Header.Set("X-Emby-Token", "grant")
	ww := httptest.NewRecorder()
	inst.Handler().ServeHTTP(ww, wrong)
	if ww.Code != 404 {
		t.Fatal(ww.Code)
	}
}

type trickplayArtwork struct {
	frontendtest.Artwork
	jpeg []byte
}

func (a trickplayArtwork) List(context.Context, frontend.ArtworkRequest) ([]frontend.Image, bool, error) {
	return []frontend.Image{{Kind: frontend.ImageBackdrop}}, true, nil
}

func (a trickplayArtwork) Read(context.Context, frontend.ArtworkRequest, frontend.Image, frontend.ArtworkTransform) ([]byte, string, error) {
	return a.jpeg, "image/jpeg", nil
}

type findroidTiles struct{ *tileSessions }

func (s findroidTiles) TrickplayOffer(ctx context.Context, access frontend.SessionAccess, key core.RatingKey) (frontend.TrickplayOffer, bool) {
	offer, ok := s.tileSessions.TrickplayOffer(ctx, access, key)
	return frontend.FindroidSheetOffer(offer), ok
}

func (findroidTiles) SourceTrickplay(context.Context, *core.PlaySession, bool, *time.Duration) bool {
	return true
}

func TestFindroidColdTrickplayPrefetch(t *testing.T) {
	const key = core.RatingKey(5)
	still := image.NewRGBA(image.Rect(0, 0, 320, 180))
	draw.Draw(still, still.Bounds(), image.NewUniform(color.RGBA{R: 192, A: 255}), image.Point{}, draw.Src)
	var jpegStill bytes.Buffer
	if err := jpeg.Encode(&jpegStill, still, nil); err != nil {
		t.Fatal(err)
	}
	sessions := &tileSessions{}
	host := frontend.Host{
		Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return &frontend.Viewer{ID: 1}, nil }},
		Experience: frontendtest.Experience{ItemFunc: func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
			return frontend.ItemDetail{Title: frontend.Title{Key: key, Type: "movie", Title: "Sicario", Runtime: 122 * time.Minute}}, nil
		}},
		Sessions: findroidTiles{sessions},
		Artwork:  trickplayArtwork{jpeg: jpegStill.Bytes()},
	}
	inst, err := mount(t.Context(), host, "test", "jellyfin")
	if err != nil {
		t.Fatal(err)
	}
	request := func(path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/jellyfin"+path, nil)
		r.Header.Set("Authorization", `MediaBrowser Client="Findroid", Device="TX1", DeviceId="tx1", Version="1.2.0", Token="grant"`)
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	id := ids.RatingKeyGUID(key)
	detail := request("/Items/" + id)
	var dto struct {
		Trickplay map[string]map[string]struct{ ThumbnailCount, Width, Height, TileWidth, TileHeight, Interval int }
	}
	if err := json.Unmarshal(detail.Body.Bytes(), &dto); detail.Code != http.StatusOK || err != nil {
		t.Fatalf("detail status = %d, decode error = %v", detail.Code, err)
	}
	offer := dto.Trickplay[id]["320"]
	if offer.ThumbnailCount != 732 || offer.Width != 320 || offer.Height != 180 || offer.TileWidth != 10 || offer.TileHeight != 10 || offer.Interval != 10000 {
		t.Fatalf("catalog offer = %+v", offer)
	}
	// The selected lab release is shorter than the pre-play catalog offer.
	sessions.offer = true
	sessions.coldRuntime = 7280342 * time.Millisecond
	per := offer.TileWidth * offer.TileHeight
	extra := (offer.ThumbnailCount + per - 1) / per
	pending := request(fmt.Sprintf("/Videos/%s/Trickplay/320/5.jpg", id))
	if pending.Code != http.StatusServiceUnavailable || pending.Header().Get("Retry-After") != "1" ||
		pending.Header().Get("Cache-Control") != "no-store" || pending.Header().Get("Content-Type") == "image/jpeg" {
		t.Fatalf("pending sheet status = %d, headers = %v", pending.Code, pending.Header())
	}
	sessions.failed = true
	for _, index := range []int{3849 / (10 * per), 5081 / (10 * per), extra - 2, extra - 1, extra, extra + 1} {
		w := request(fmt.Sprintf("/Videos/%s/Trickplay/320/%d.jpg", id, index))
		if index > extra {
			if w.Code != http.StatusNotFound {
				t.Fatalf("out-of-range sheet status = %d", w.Code)
			}
			break
		}
		if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Type") != "image/jpeg" {
			t.Fatalf("sheet %d status = %d, headers = %v", index, w.Code, w.Header())
		}
		// Decode the complete grid Findroid crops after prefetch.
		img, err := jpeg.Decode(w.Body)
		if err != nil || img.Bounds().Size() != image.Pt(offer.Width*offer.TileWidth, offer.Height*offer.TileHeight) {
			t.Fatalf("far sheet geometry: %v, %v", img, err)
		}
		red, green, blue, _ := img.At(img.Bounds().Dx()-160, img.Bounds().Dy()-90).RGBA()
		if red <= green || red <= blue {
			t.Fatal("far thumbnail is missing the artwork fallback")
		}
	}
}
