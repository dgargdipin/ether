package sessions

import (
	"bytes"
	"context"
	"encoding/json"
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
	"github.com/braedonsaunders/ether/internal/frontends/mediabrowser"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type qualityFixturePlayback struct {
	*consumerHLSPlayback
	info core.MediaInfo
}

func (p *qualityFixturePlayback) PrepareSurface(ctx context.Context, v *core.User, k core.RatingKey, c core.ClientCaps, release string, exact bool) (*core.PlaySession, error) {
	ps, err := p.consumerHLSPlayback.PrepareSurface(ctx, v, k, c, release, exact)
	if err == nil {
		ps.Info = p.info
	}
	return ps, err
}

type qualityFixtureTranscoder struct {
	*fakeMediaTranscoder
	starts []core.Decision
}

func (*qualityFixtureTranscoder) Decide(info core.MediaInfo, client core.ClientCaps, opts core.DecideOptions) core.Decision {
	return transcode.Decide(info, client, opts, transcode.Policy{})
}

func (t *qualityFixtureTranscoder) StartHLS(ctx context.Context, req core.HLSRequest) (core.HLSSession, error) {
	t.starts = append(t.starts, req.Decision)
	session, err := t.fakeMediaTranscoder.StartHLS(ctx, req)
	if err == nil && req.Protocol == core.ProtocolHTTP {
		session, _ = t.Session(req.SessionID)
	}
	return session, err
}

func (t *qualityFixtureTranscoder) Session(id string) (core.HLSSession, bool) {
	session, ok := t.sessions[id]
	if !ok {
		return nil, false
	}
	if session.protocol == core.ProtocolHTTP {
		return &androidHTTPSession{*session}, true
	}
	return session, true
}

func TestInfuseCappedPlaybackInfoDelivery(t *testing.T) {
	for _, front := range []frontend.Frontend{mediabrowser.Jellyfin{MachineID: "test"}, mediabrowser.Emby{MachineID: "test"}} {
		for _, tc := range []struct {
			name, product, query, body, profile, playlistQuery, streamQuery string
			width, height, bitrate, maxHeight                               int
			direct, copyVideo, get, surround, masterAlias, streamDirect     bool
		}{
			{name: "fits", query: "?MaxStreamingBitrate=6000000", width: 1920, height: 698, bitrate: 2600, copyVideo: true},
			{name: "capped GET", query: "?MaxStreamingBitrate=6000000", width: 1920, height: 698, bitrate: 2600, copyVideo: true, get: true},
			{name: "over bitrate", query: "?MaxStreamingBitrate=6000000", width: 1920, height: 698, bitrate: 9000},
			{name: "1080p preset with bitrate only", query: "?MaxStreamingBitrate=6000000", width: 3840, height: 2160, bitrate: 2600, maxHeight: 1080},
			{name: "body height", body: `"MaxStreamingBitrate":"8000000","MaxHeight":"1080",`, width: 3840, height: 2160, bitrate: 2600, maxHeight: 1080},
			{name: "query width", query: "?MaxStreamingBitrate=8000000&maxWidth=1920", width: 3840, height: 2160, bitrate: 2600, maxHeight: 1080},
			{name: "playlist dimensions", query: "?MaxStreamingBitrate=7000000", playlistQuery: "&MaxWidth=1920&MaxHeight=1080", width: 3840, height: 2160, bitrate: 2600, maxHeight: 1080},
			{name: "original", width: 1920, height: 1080, bitrate: 2600, direct: true},
			{name: "720p preset with bitrate only", query: "?MaxStreamingBitrate=4000000", width: 1920, height: 1080, bitrate: 2600, maxHeight: 720, surround: true},
			{name: "720p preset with profile bitrate only", profile: `"MaxStreamingBitrate":4000000,`, width: 1920, height: 1080, bitrate: 2600, maxHeight: 720},
			{name: "3 Mbps 720p pick scales a low-bitrate 1080p release", profile: `"MaxStreamingBitrate":3000000,`, width: 1920, height: 1072, bitrate: 2200, maxHeight: 720},
			{name: "720p preset survives a generic width and height", query: "?MaxStreamingBitrate=3000000&Width=1920&Height=1080", width: 1920, height: 1080, bitrate: 2200, maxHeight: 720, get: true},
			{name: "720p preset fills the axis missing from explicit size", query: "?MaxStreamingBitrate=3000000&MaxWidth=1920", width: 1920, height: 1080, bitrate: 2200, maxHeight: 720},
			{name: "720p rejects a wide cropped release", query: "?MaxStreamingBitrate=3000000", width: 1920, height: 700, bitrate: 2200, maxHeight: 466},
			{name: "size-only request", body: `"MaxWidth":"1280","MaxHeight":"720",`, width: 1920, height: 1080, bitrate: 2200, maxHeight: 720},
			{name: "480p preset", body: `"MaxStreamingBitrate":"1500000",`, width: 1920, height: 1080, bitrate: 2600, maxHeight: 480},
			{name: "360p preset", query: "?MaxStreamingBitrate=400000", width: 1920, height: 1080, bitrate: 2600, maxHeight: 360},
			{name: "Original overrides a previous profile preset", query: "?MaxStreamingBitrate=200000000", profile: `"MaxStreamingBitrate":3000000,`, width: 1920, height: 1080, bitrate: 6000, direct: true},
			{name: "720p preset fits", query: "?MaxStreamingBitrate=4000000", width: 1280, height: 720, bitrate: 2600, copyVideo: true},
			{name: "explicit size supersedes preset", query: "?MaxStreamingBitrate=4000000&MaxWidth=1920&MaxHeight=1080", width: 1920, height: 1080, bitrate: 2600, copyVideo: true},
			{name: "display hint with a bitrate that fits", product: "Neutral Player", query: "?MaxStreamingBitrate=4000000&MaxHeight=1080", width: 3840, height: 2160, bitrate: 2600, direct: true},
			{name: "display hint bounds a bitrate-driven encode", product: "Neutral Player", query: "?MaxStreamingBitrate=6000000&MaxHeight=720", width: 3840, height: 2160, bitrate: 9000, maxHeight: 720},
			{name: "profile display hint preserves direct play", product: "Neutral Player", profile: `"MaxHeight":"720","MaxStreamingBitrate":200000000,`, width: 1920, height: 1080, bitrate: 2600, direct: true},
			{name: "explicit HLS conversion dimensions", product: "Neutral Player", masterAlias: true, streamQuery: "&Static=false&MaxHeight=720", width: 1920, height: 1080, bitrate: 2600, maxHeight: 720},
			{name: "HLS display hint preserves video copy", product: "Neutral Player", masterAlias: true, streamQuery: "&MaxHeight=720", width: 1920, height: 1080, bitrate: 2600, maxHeight: 1080, copyVideo: true},
			{name: "progressive display hint preserves direct file", product: "Neutral Player", streamQuery: "&Static=false&MaxWidth=1280", width: 1920, height: 1080, bitrate: 2600, streamDirect: true},
			{name: "progressive conversion disables video copy", product: "Neutral Player", streamQuery: "&Static=false&AllowVideoStreamCopy=false&MaxWidth=1280", width: 1920, height: 1080, bitrate: 2600, maxHeight: 720},
			{name: "other client with bitrate only", product: "Neutral Player", query: "?MaxStreamingBitrate=4000000", width: 1920, height: 1080, bitrate: 2600, direct: true},
		} {
			t.Run(string(front.Describe().ID)+"/"+tc.name, func(t *testing.T) {
				ctx := t.Context()
				protocol := front.Describe().ID
				active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
				lookup := func(_ context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
					return &core.Title{Key: k, Type: "movie"}, nil
				}
				pb := &qualityFixturePlayback{
					consumerHLSPlayback: &consumerHLSPlayback{
						fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 2},
						source:       &revisionSource{Reader: bytes.NewReader(make([]byte, 100)), id: "local:neutral", name: "sample.mp4", size: 100},
					},
					info: core.MediaInfo{Container: "mp4", Duration: time.Minute, BitrateKbps: tc.bitrate, Streams: []core.StreamInfo{
						{Type: "video", Codec: "hevc", Width: tc.width, Height: tc.height, BitrateKbps: tc.bitrate - 128},
						{Type: "audio", Codec: "aac", Index: 1, Channels: 2, BitrateKbps: 128},
					}},
				}
				if tc.surround {
					pb.info.Streams[0].BitDepth = 10
					pb.info.Streams[0].BitrateKbps = tc.bitrate - 384
					pb.info.Streams[1].Codec = "eac3"
					pb.info.Streams[1].Channels = 6
					pb.info.Streams[1].BitrateKbps = 384
				}
				encoder := &qualityFixtureTranscoder{fakeMediaTranscoder: &fakeMediaTranscoder{sessions: map[string]*fakeMediaSession{}}}
				bus := NewEventBus(nil, active)
				defer bus.Close()
				broker, err := NewBroker(BrokerDeps{
					SurfacePolicy: testSessionPolicy, Lookup: lookup, MediaLookup: lookup,
					Events: bus, Playback: pb, Transcoder: encoder, ActiveViewer: active, Progress: &fakeProgress{},
					CanPlay: func(*core.Viewer, bool, time.Time) bool { return true }, BitrateLimit: func(*core.Viewer) int { return 0 },
					OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
				})
				if err != nil {
					t.Fatal(err)
				}
				defer broker.Close(context.Background())
				inst, err := front.Mount(ctx, frontend.Host{
					Sessions: BindSurface(broker, protocol),
					Identity: frontendtest.Identity{ResolveFunc: func(ctx context.Context, _ string) (*core.Viewer, error) { return active(ctx, 1) }},
					Capabilities: frontendtest.Capabilities{BuildFunc: func(ctx context.Context, req frontend.CapabilityRequest) (frontend.CapabilityResult, error) {
						client, err := (caps.Builder{}).Build(ctx, req.Device, req.Profile, nil, req.UserAgent)
						return frontend.CapabilityResult{Client: client}, err
					}},
				})
				if err != nil {
					t.Fatal(err)
				}
				defer inst.Close(context.Background())
				product := tc.product
				if product == "" {
					product = "Infuse-Direct"
				}
				do := func(method, path, body string) *httptest.ResponseRecorder {
					t.Helper()
					req := httptest.NewRequest(method, path, strings.NewReader(body))
					req.Header.Set("Authorization", `MediaBrowser Client="`+product+`", Device="Tablet", DeviceId="neutral-device", Version="8.5.12", Token="fixture"`)
					w := httptest.NewRecorder()
					inst.Handler().ServeHTTP(w, req)
					return w
				}
				item := ids.RatingKeyGUID(core.MovieKey(5))
				profile := tc.profile
				if profile == "" {
					profile = `"MaxStreamingBitrate":200000000,`
				}
				transcodingProfile := `{"Type":"Video","Context":"Streaming","Protocol":"hls","Container":"ts","VideoCodec":"hevc,h264","AudioCodec":"aac"}`
				if tc.streamQuery != "" && !tc.masterAlias {
					transcodingProfile = `{"Type":"Video","Context":"Streaming","Protocol":"http","Container":"mkv","VideoCodec":"hevc,h264","AudioCodec":"aac"}`
				}
				body := `{"IsPlayback":true,` + tc.body + `"DeviceProfile":{` + profile + `"MaxStaticBitrate":200000000,
					"DirectPlayProfiles":[{"Type":"Video","Container":"mp4","VideoCodec":"hevc","AudioCodec":"aac"}],
					"TranscodingProfiles":[` + transcodingProfile + `]}}`
				method := http.MethodPost
				if tc.get {
					method, body = http.MethodGet, ""
				}
				w := do(method, "/Items/"+item+"/PlaybackInfo"+tc.query, body)
				var result struct {
					PlaySessionID string `json:"PlaySessionId"`
					MediaSources  []struct {
						SupportsDirectPlay     bool
						SupportsDirectStream   bool
						SupportsTranscoding    bool
						TranscodingURL         string `json:"TranscodingUrl"`
						TranscodingSubProtocol string
					}
				}
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil || len(result.MediaSources) != 1 {
					t.Fatalf("PlaybackInfo %d %s", w.Code, w.Body.String())
				}
				source := result.MediaSources[0]
				if tc.streamQuery != "" {
					name, container := "stream", transcode.ContainerMatroska
					if tc.masterAlias {
						name, container = "master.m3u8", transcode.ContainerMPEGTS
					}
					w = do(http.MethodGet, "/Videos/"+item+"/"+name+"?PlaySessionId="+result.PlaySessionID+tc.streamQuery, "")
					if tc.streamDirect {
						if w.Code != http.StatusOK || len(encoder.starts) != 0 {
							t.Fatalf("expected original file, got status %d, starts %v", w.Code, encoder.starts)
						}
						return
					}
					if w.Code != http.StatusOK || len(encoder.starts) != 1 {
						t.Fatalf("%s: status %d, starts %v", name, w.Code, encoder.starts)
					}
					d := encoder.starts[0]
					if d.VideoCopy != tc.copyVideo || d.MaxHeight != tc.maxHeight || d.Container != container {
						t.Fatalf("unexpected %s decision %+v", name, d)
					}
					return
				}
				if tc.direct {
					if !source.SupportsDirectPlay || source.TranscodingURL != "" || len(encoder.starts) != 0 {
						t.Fatalf("expected original playback, got %+v and %v", source, encoder.starts)
					}
					if tc.name == "Original overrides a previous profile preset" {
						w = do(http.MethodGet, "/Videos/"+item+"/stream.mp4?Static=true&PlaySessionId="+result.PlaySessionID, "")
						if w.Code != http.StatusOK || len(encoder.starts) != 0 {
							t.Fatalf("Original stream alias: status %d, encoders %v", w.Code, encoder.starts)
						}
					}
					return
				}
				if source.SupportsDirectPlay || source.SupportsDirectStream || !source.SupportsTranscoding ||
					source.TranscodingSubProtocol != "hls" || !strings.Contains(source.TranscodingURL, "/master.m3u8?") {
					t.Fatalf("expected scoped HLS conversion, got %+v", source)
				}
				hls := "/" + strings.TrimPrefix(source.TranscodingURL, "/")
				if tc.playlistQuery != "" && (len(encoder.starts) != 1 || !encoder.starts[0].VideoCopy || encoder.starts[0].Container != transcode.ContainerMPEGTS) {
					t.Fatalf("expected a TS video copy before the HLS client supplies dimensions, got %v", encoder.starts)
				}
				for range 2 {
					w = do(http.MethodGet, hls+tc.playlistQuery, "")
					if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "#EXTM3U") {
						t.Fatalf("master playlist %d %s", w.Code, w.Body.String())
					}
				}
				wantStarts := 1
				if tc.playlistQuery != "" {
					wantStarts = 2
				}
				if len(encoder.starts) != wantStarts {
					t.Fatalf("started %d outputs, want %d", len(encoder.starts), wantStarts)
				}
				decision := encoder.starts[len(encoder.starts)-1]
				if decision.VideoCopy != tc.copyVideo || (tc.maxHeight > 0 && (decision.MaxHeight <= 0 || decision.MaxHeight > tc.maxHeight)) {
					t.Fatalf("unexpected encoder decision %+v", decision)
				}
				if tc.surround && (decision.AudioCopy || decision.AudioCodec != "aac") {
					t.Fatalf("expected a converted surround track, got %+v", decision)
				}
				if !tc.get && decision.Container != transcode.ContainerMPEGTS {
					t.Fatalf("expected the POST profile's TS container, got %+v", decision)
				}
			})
		}
	}
}
