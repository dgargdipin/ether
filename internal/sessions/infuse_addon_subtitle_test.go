package sessions

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/caps"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/store"
)

// A Stremio add-on lists an SRT file beside its stream. Infuse ignores the
// External DeliveryUrl PlaybackInfo gives and reads the stock Jellyfin path
// /Videos/{id}/{source}/Subtitles/{index}/0/Stream.srt without a
// PlaySessionId. That read must reach the session PlaybackInfo opened for this
// item on this device and answer the file; another device gets nothing.
func TestInfuseReadsAddonSidecarWithoutPlaySessionID(t *testing.T) {
	const body = "1\n00:00:00,000 --> 00:00:06,400\nHello there\n"
	media := core.MediaInfo{
		Container: "mp4", Duration: 3 * time.Minute, BitrateKbps: 2_000,
		Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080},
			{Index: 1, Type: "audio", Codec: "aac", Channels: 2},
			{Index: 2, Type: "subtitle", Codec: "srt", Language: "en", External: true, ExternalURL: "ether-subtitle:addon-stream-test"},
		},
	}
	ctx := context.Background()
	db := store.OpenTest(t)
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	events := NewEventBus(nil, active)
	defer events.Close()
	lookup := func(_ context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
		return &core.Title{Key: key, Type: core.TypeMovie, Title: "Example"}, nil
	}
	pb := &infuseTestPlayback{sessions: map[string]*core.PlaySession{}, liveness: map[string]core.SessionLivenessState{}, info: media, limit: 2}
	opened := 0
	broker, err := NewBroker(BrokerDeps{
		SurfacePolicy: testSessionPolicy, DB: db, Events: events, Playback: pb, Transcoder: &trackingHLSTranscoder{},
		Progress: &fakeProgress{}, ActiveViewer: active,
		CanPlay:      func(*core.Viewer, bool, time.Time) bool { return true },
		BitrateLimit: func(*core.Viewer) int { return 0 },
		OnTimeline:   func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		Lookup:       lookup, MediaLookup: lookup,
		OpenSubtitle: func(id, format string) (io.ReadCloser, string, error) {
			if id != "ether-subtitle:addon-stream-test" {
				return nil, "", core.ErrNotFound
			}
			opened++
			return io.NopCloser(strings.NewReader(body)), "srt", nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Close(ctx)
	viewer := &frontend.Viewer{ID: 1}
	inst := mountMediaBrowser(t, "jellyfin", frontend.Host{
		Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }},
		Sessions: broker,
		Capabilities: frontendtest.Capabilities{BuildFunc: func(ctx context.Context, req frontend.CapabilityRequest) (frontend.CapabilityResult, error) {
			c, err := (caps.Builder{}).Build(ctx, req.Device, req.Profile, req.ProtocolInfo, req.UserAgent)
			return frontend.CapabilityResult{Client: c}, err
		}},
	})
	guid := ids.RatingKeyGUID(core.MovieKey(900))
	auth := `MediaBrowser Client="Infuse-Direct", Device="Mac", DeviceId="mac-infuse", Version="8.5.10", Token="grant"`
	profile := `{"IsPlayback":true,"DeviceProfile":{"DirectPlayProfiles":[{"Type":"Video","Container":"mkv","VideoCodec":"h264","AudioCodec":"aac"}],"TranscodingProfiles":[{"Container":"ts","Type":"Video","VideoCodec":"h264","AudioCodec":"aac","Protocol":"hls","Context":"Streaming"}],"SubtitleProfiles":[{"Format":"srt","Method":"External"},{"Format":"ass","Method":"External"}]}}`
	req := httptest.NewRequest(http.MethodPost, "/jellyfin/Items/"+guid+"/PlaybackInfo", strings.NewReader(profile))
	req.Header.Set("Authorization", auth)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	inst.Handler().ServeHTTP(rec, req)
	var info struct {
		PlaySessionId string
		MediaSources  []struct {
			Id           string
			MediaStreams []map[string]any
		}
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &info) != nil || len(info.MediaSources) != 1 || info.PlaySessionId == "" {
		t.Fatalf("PlaybackInfo %d %s", rec.Code, rec.Body.String())
	}
	var sub map[string]any
	for _, s := range info.MediaSources[0].MediaStreams {
		if s["Type"] == "Subtitle" && s["Index"] == float64(2) {
			sub = s
		}
	}
	if sub == nil || sub["IsExternal"] != true || sub["DeliveryMethod"] != "External" {
		t.Fatalf("subtitle stream %v in %s", sub, rec.Body.String())
	}

	get := func(path, auth string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	path := "/jellyfin/Videos/" + guid + "/" + info.MediaSources[0].Id + "/Subtitles/2/0/Stream.srt?api_key=grant"
	w := get(path, auth)
	if w.Code != http.StatusTemporaryRedirect {
		t.Fatalf("session-less subtitle read %d %s", w.Code, w.Body.String())
	}
	location := w.Header().Get("Location")
	if !strings.HasPrefix(location, "/jellyfin/sessions/media/") || strings.Contains(location, "grant") {
		t.Fatalf("redirect %q", location)
	}
	file := get(location, "")
	if file.Code != 200 || !strings.Contains(file.Body.String(), "Hello there") || opened == 0 {
		t.Fatalf("subtitle file %d %q opened=%d", file.Code, file.Body.String(), opened)
	}

	// Another device of the same viewer has no session of this item.
	other := `MediaBrowser Client="Infuse-Direct", Device="Mac", DeviceId="another-device", Version="8.5.10", Token="grant"`
	if w := get(path, other); w.Code == http.StatusTemporaryRedirect || w.Code == 200 {
		t.Fatalf("other device %d %s", w.Code, w.Header().Get("Location"))
	}
	// A wrong explicit session is still refused.
	if w := get(path+"&PlaySessionId=not-a-session", auth); w.Code != http.StatusNotFound {
		t.Fatalf("wrong session %d", w.Code)
	}
}
