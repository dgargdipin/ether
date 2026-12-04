package sessions

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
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

// textRenditionHLSSession is an HLS session that tees the text tracks its
// request names, as transcode.Session does.
type textRenditionHLSSession struct {
	*fakeHLSSession
	tracks []int
}

func (s *textRenditionHLSSession) HasTextSubtitle(index int) bool {
	return slices.Contains(s.tracks, index)
}
func (s *textRenditionHLSSession) ServeTextSubtitlePlaylist(w http.ResponseWriter, _ *http.Request, index int) {
	_, _ = fmt.Fprintf(w, "playlist-%d", index)
}
func (s *textRenditionHLSSession) ServeTextSubtitleSegment(w http.ResponseWriter, _ *http.Request, index, n int) {
	_, _ = fmt.Fprintf(w, "cues-%d-%d", index, n)
}

type textRenditionTranscoder struct {
	*trackingHLSTranscoder
	started []core.HLSRequest
}

func (t *textRenditionTranscoder) StartHLS(ctx context.Context, req core.HLSRequest) (core.HLSSession, error) {
	hs, err := t.trackingHLSTranscoder.StartHLS(ctx, req)
	if err != nil {
		return nil, err
	}
	wrapped := &textRenditionHLSSession{fakeHLSSession: hs.(*fakeHLSSession), tracks: append([]int(nil), req.TextSubtitleStreams...)}
	t.trackingHLSTranscoder.mu.Lock()
	t.trackingHLSTranscoder.sessions[req.SessionID] = wrapped
	t.started = append(t.started, req)
	t.trackingHLSTranscoder.mu.Unlock()
	return wrapped, nil
}

// What a Jellyfin client that lists ASS as External next to WebVTT by "Hls"
// receives for an anime MKV it cannot direct play. PlaybackInfo offers text
// sidecars only as WebVTT, never the ASS file, so the External ASS profile
// cannot get styled ASS from Ether. Its ASS track is therefore delivered
// like its SubRip track: as a WebVTT rendition of the HLS stream that rides
// the encoder's input read. Leaving it out of the renditions handed the
// client a WebVTT sidecar that has to read the whole track first.
func TestPlaybackInfoExternalASSClientGetsHLSRenditions(t *testing.T) {
	var profile map[string]any
	if err := json.Unmarshal([]byte(swiftfinAVPlayerProfile), &profile); err != nil {
		t.Fatal(err)
	}
	profile["SubtitleProfiles"] = []map[string]string{
		{"Format": "ass", "Method": "External"}, {"Format": "ssa", "Method": "External"},
		{"Format": "pgssub", "Method": "Encode"}, {"Format": "vtt", "Method": "Hls"},
	}
	body, err := json.Marshal(map[string]any{
		"IsPlayback": true, "EnableDirectPlay": true, "EnableDirectStream": true, "EnableTranscoding": true,
		"AudioStreamIndex": 1, "SubtitleStreamIndex": 3, "DeviceProfile": profile,
	})
	if err != nil {
		t.Fatal(err)
	}
	no := false
	media := core.MediaInfo{Container: "mkv", Duration: 24 * time.Minute, BitrateKbps: 8000, Streams: []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "hevc", Profile: "Main 10", Level: 120, BitDepth: 10, PixelFormat: "yuv420p10le", Width: 1920, Height: 1080, FrameRate: 23.976, DolbyVisionConfigurationPresent: &no, HDR10Plus: &no},
		{Index: 1, Type: "audio", Codec: "eac3", Channels: 6, SampleRate: 48000, Language: "jpn", Default: true},
		{Index: 2, Type: "subtitle", Codec: "subrip", Language: "eng", Title: "Signs"},
		{Index: 3, Type: "subtitle", Codec: "ass", Language: "eng", Title: "Full Subtitles"},
	}}

	ctx := context.Background()
	db := store.OpenTest(t)
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	events := NewEventBus(nil, active)
	defer events.Close()
	lookup := func(_ context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
		return &core.Title{Key: key, Type: core.TypeEpisode, Title: "Episode 1"}, nil
	}
	pb := &infuseTestPlayback{sessions: map[string]*core.PlaySession{}, liveness: map[string]core.SessionLivenessState{}, info: media, limit: 2}
	tc := &textRenditionTranscoder{trackingHLSTranscoder: &trackingHLSTranscoder{}}
	broker, err := NewBroker(BrokerDeps{
		SurfacePolicy: testSessionPolicy,
		DB:            db,
		Events:        events,
		Playback:      pb,
		Transcoder:    tc,
		Progress:      &fakeProgress{},
		ActiveViewer:  active,
		CanPlay:       func(*core.Viewer, bool, time.Time) bool { return true },
		BitrateLimit:  func(*core.Viewer) int { return 0 },
		OnTimeline:    func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		Lookup:        lookup,
		MediaLookup:   lookup,
		ExtractSubtitle: func(_ context.Context, _ string, _ int, _ string, w io.Writer) error {
			_, err := io.WriteString(w, "WEBVTT\n")
			return err
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Close(ctx)
	lazy, err := NewLazyStreams(db, broker, "jellyfin", infuseGrant{}, time.Hour, func(*http.Request) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	viewer := &frontend.Viewer{ID: 1}
	inst := mountMediaBrowser(t, "jellyfin", frontend.Host{
		Identity:    frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }},
		Sessions:    broker,
		LazyStreams: lazy,
		Capabilities: frontendtest.Capabilities{BuildFunc: func(ctx context.Context, req frontend.CapabilityRequest) (frontend.CapabilityResult, error) {
			c, err := (caps.Builder{}).Build(ctx, req.Device, req.Profile, req.ProtocolInfo, req.UserAgent)
			return frontend.CapabilityResult{Client: c}, err
		}},
	})
	guid := ids.RatingKeyGUID(core.EpisodeKey(801, 1, 1))
	req := httptest.NewRequest(http.MethodPost, "/jellyfin/Items/"+guid+"/PlaybackInfo", strings.NewReader(string(body)))
	req.Header.Set("Authorization", `MediaBrowser Client="Swiftfin tvOS", Device="Apple TV", DeviceId="appletv", Version="1.7.1", Token="grant"`)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	inst.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PlaybackInfo %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		MediaSources []struct {
			TranscodingUrl string
			MediaStreams   []map[string]any
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || len(resp.MediaSources) != 1 {
		t.Fatalf("decode %v body=%s", err, rec.Body.String())
	}
	source := resp.MediaSources[0]
	if source.TranscodingUrl == "" {
		t.Fatalf("expected an HLS stream for an MKV AVPlayer cannot open: %s", rec.Body.String())
	}
	streams := map[float64]map[string]any{}
	for _, s := range source.MediaStreams {
		if s["Type"] == "Subtitle" {
			streams[s["Index"].(float64)] = s
		}
	}
	for _, index := range []float64{2, 3} {
		s := streams[index]
		if s == nil || s["DeliveryMethod"] != "Hls" || s["DeliveryUrl"] != nil || s["IsTextSubtitleStream"] != true {
			t.Errorf("subtitle %.0f: %v, want an Hls rendition without a sidecar URL", index, s)
		}
	}
	tc.trackingHLSTranscoder.mu.Lock()
	defer tc.trackingHLSTranscoder.mu.Unlock()
	for _, started := range tc.started {
		if !slices.Contains(started.TextSubtitleStreams, 3) {
			t.Errorf("HLS session tees text tracks %v, want the ASS track 3 among them", started.TextSubtitleStreams)
		}
	}
	t.Logf("HLS starts during PlaybackInfo: %d", len(tc.started))
}
