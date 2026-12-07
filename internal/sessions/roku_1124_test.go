package sessions

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/caps"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/mediaproc"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type roku1124Source struct {
	*infuseTestPlayback
	inputURL string
}

func (s roku1124Source) InputURL(string) string { return s.inputURL }

// DeviceProfile and query structure follow jellyfin-roku 3.2.5's
// source/utils/deviceCapabilities.bs and source/api/Items.bs. The reporter
// supplied capability and rejection logs, so unlogged decoder checks are
// reconstructed. A user-selectable 1 Mbps H.264 bitrate limit reproduces the
// rejection trace. The logs don't include the reporter's codec-level limit.
// The second request has the empty direct list Roku sends when forcing a
// transcode, which triggers Ether's registry defaults.
func TestRoku1124PlaybackInfo(t *testing.T) {
	if testing.Short() {
		t.Skip("requires FFmpeg and ffprobe")
	}
	ffmpeg, ffErr := exec.LookPath("ffmpeg")
	ffprobe, probeErr := exec.LookPath("ffprobe")
	if ffErr != nil || probeErr != nil {
		t.Skip("requires FFmpeg and ffprobe")
	}
	const request = `{
		"AlwaysBurnInSubtitleWhenTranscoding":true,
		"DeviceProfile":{
			"Name":"Official Roku Client",
			"Identification":{"FriendlyName":"Roku Streambar","ModelNumber":"9102EU","Manufacturer":"Roku"},
			"MaxStreamingBitrate":120000000,
			"MaxStaticBitrate":100000000,
			"MusicStreamingTranscodingBitrate":192000,
			"DirectPlayProfiles":DIRECT,
			"ContainerProfiles":[],
			"TranscodingProfiles":[
				{"Type":"Audio","Container":"aac","Protocol":"http","Context":"Streaming","AudioCodec":"aac","MaxAudioChannels":"2"},
				{"Type":"Audio","Container":"aac","Protocol":"http","Context":"Static","AudioCodec":"aac","MaxAudioChannels":"2"},
				{"Type":"Audio","Container":"mp3","Protocol":"http","Context":"Streaming","AudioCodec":"mp3","MaxAudioChannels":"2"},
				{"Type":"Audio","Container":"mp3","Protocol":"http","Context":"Static","AudioCodec":"mp3","MaxAudioChannels":"2"},
				{"Type":"Video","Container":"ts","Protocol":"hls","Context":"Streaming","VideoCodec":"h264,mpeg4 avc","AudioCodec":"AC3,eac3,mp3,flac,pcm","MaxAudioChannels":"2","MinSegments":1,"SegmentLength":6,"BreakOnNonKeyFrames":false},
				{"Type":"Video","Container":"mp4","Protocol":"hls","Context":"Streaming","VideoCodec":"h264,mpeg4 avc","AudioCodec":"AC3,eac3,mp3,alac","MaxAudioChannels":"2","MinSegments":1,"SegmentLength":6,"BreakOnNonKeyFrames":false}
			],
			"CodecProfiles":[
				{"Type":"Video","Codec":"h264","Conditions":[
					{"Condition":"LessThanEqual","Property":"VideoBitDepth","Value":"8","IsRequired":false},
					{"Condition":"EqualsAny","Property":"VideoProfile","Value":"baseline|constrained baseline|constrainedbaseline|main|high","IsRequired":false},
					{"Condition":"EqualsAny","Property":"VideoRangeType","Value":"SDR|DOVIWithSDR","IsRequired":false},
					{"Condition":"NotEquals","Property":"IsAnamorphic","Value":"true","IsRequired":false},
					{"Condition":"LessThanEqual","Property":"VideoLevel","Value":"42","IsRequired":false},
					{"Condition":"LessThanEqual","Property":"VideoBitrate","Value":"1000000","IsRequired":true}
				]},
				{"Type":"Video","Codec":"vp9","Conditions":[{"Condition":"EqualsAny","Property":"VideoRangeType","Value":"SDR|DOVIWithSDR|HDR10|DOVIWithHDR10","IsRequired":false}]},
				{"Type":"VideoAudio","Codec":"aac","Conditions":[{"Condition":"LessThanEqual","Property":"AudioChannels","Value":2,"IsRequired":true},{"Condition":"NotEquals","Property":"AudioProfile","Value":"Main","IsRequired":true}]},
				{"Type":"VideoAudio","Codec":"eac3","Conditions":[{"Condition":"LessThanEqual","Property":"AudioChannels","Value":2,"IsRequired":true}]}
			],
			"SubtitleProfiles":[
				{"Format":"vtt","Method":"External"},{"Format":"srt","Method":"External"},
				{"Format":"ttml","Method":"External"},{"Format":"sub","Method":"External"}
			]
		}
	}`
	const direct = `[
		{"Type":"Video","Container":"mp4,mov,m4v","VideoCodec":"h264,mpeg4 avc,mpeg1,mpeg4","AudioCodec":"mp3,alac,aac,eac3"},
		{"Type":"Video","Container":"mkv,webm","VideoCodec":"h264,mpeg4 avc,vp9,mpeg4","AudioCodec":"mp3,flac,aac"},
		{"Type":"Video","Container":"ts","VideoCodec":"h264,mpeg4 avc,mpeg1,mpeg4","AudioCodec":"mp3,pcm,eac3,aac"},
		{"Type":"Audio","Container":"mp3,flac,aac"}
	]`
	for _, tc := range []struct {
		name, direct, audio     string
		width, height, channels int
		explicit                bool
		codecs                  []string
	}{
		{"Three_Men_and_a_Baby", direct, "eac3", 1920, 1080, 6, true, []string{"h264", "mpeg4 avc", "mpeg1", "mpeg4", "vp9"}},
		{"Clayface", "[]", "aac", 1280, 720, 2, false, []string{"h264", "hevc"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := store.OpenTest(t)
			viewer := &core.Viewer{ID: 1}
			active := func(context.Context, int64) (*core.Viewer, error) { return viewer, nil }
			lookup := func(_ context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
				return &core.Title{Key: key, Type: core.TypeMovie, Title: tc.name}, nil
			}
			events := NewEventBus(nil, active)
			t.Cleanup(events.Close)
			dir := t.TempDir()
			path := filepath.Join(dir, "source.mkv")
			layout := "stereo"
			if tc.channels == 6 {
				layout = "5.1"
			}
			args := []string{"-hide_banner", "-loglevel", "error",
				"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=%dx%d:rate=24000/1001", tc.width, tc.height),
				"-f", "lavfi", "-i", "anullsrc=channel_layout=" + layout + ":sample_rate=48000",
				"-t", "2", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
				"-b:v", "5448k", "-threads", "2", "-c:a", tc.audio, path}
			if out, err := mediaproc.CommandContext(t.Context(), time.Minute, ffmpeg, args...).CombinedOutput(); err != nil {
				t.Fatalf("generate source: %v: %s", err, out)
			}
			input := httptest.NewServer(http.FileServer(http.Dir(dir)))
			t.Cleanup(input.Close)
			transcoder, err := transcode.New(config.Transcode{
				FFmpegPath: ffmpeg, FFprobePath: ffprobe, HWAccel: "none", TempDir: filepath.Join(dir, "hls"),
				FastStart: true, FastStartSegments: 1,
			}, slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = transcoder.Close() })
			inputURL := input.URL + "/source.mkv"
			media, err := transcoder.Probe(t.Context(), inputURL)
			if err != nil {
				t.Fatal(err)
			}
			// The short fixture has the production source's cached bitrate
			// and duration, independent of the generator's rate control.
			media.Duration, media.BitrateKbps = 102*time.Minute+28*time.Second, 6088
			for i := range media.Streams {
				if media.Streams[i].Type == "video" {
					media.Streams[i].BitrateKbps = 5448
				}
			}
			pb := roku1124Source{&infuseTestPlayback{sessions: map[string]*core.PlaySession{}, info: *media, limit: 4}, inputURL}
			var logs strings.Builder
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			broker, err := NewBroker(BrokerDeps{
				Logger: logger, SurfacePolicy: testSessionPolicy, DB: db, Events: events, Playback: pb, Transcoder: transcoder,
				Progress: &fakeProgress{}, ActiveViewer: active, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true },
				BitrateLimit: func(*core.Viewer) int { return 0 }, OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
				Lookup: lookup, MediaLookup: lookup,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { broker.Close(context.Background()) })
			lazy, err := NewLazyStreams(db, broker, "jellyfin", infuseGrant{}, time.Hour, func(*http.Request) bool { return false })
			if err != nil {
				t.Fatal(err)
			}

			quality := config.DefaultQuality()
			quality.Default = "1080p"
			inst := mountMediaBrowser(t, "jellyfin", frontend.Host{
				Log:      logger,
				Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }},
				Sessions: broker, LazyStreams: lazy,
				Capabilities: frontendtest.Capabilities{BuildFunc: func(ctx context.Context, req frontend.CapabilityRequest) (frontend.CapabilityResult, error) {
					c, err := (caps.Builder{}).Build(ctx, req.Device, req.Profile, req.ProtocolInfo, req.UserAgent)
					if c.ExplicitMaxHeight != tc.explicit || c.MaxHeight != 0 || c.HDR10 != tc.explicit || c.DolbyVision {
						t.Fatalf("unexpected declared dimensions/range: height=%d explicit=%t HDR10=%t DolbyVision=%t", c.MaxHeight, c.ExplicitMaxHeight, c.HDR10, c.DolbyVision)
					}
					// Mirror the app's playback floor for an undeclared profile.
					if len(c.VideoCodecs) == 0 {
						defaults := transcode.PlaybackDefaultsForClient(c, nil)
						c.VideoCodecs, c.AudioCodecs, c.Containers, c.MaxHeight = defaults.Video, defaults.Audio, defaults.Containers, defaults.MaxHeight
					}
					c = resolver.ApplyClientRules(quality, c, req.Viewer)
					p := resolver.SelectProfile(quality, c, req.Viewer)
					if !slices.Equal(c.VideoCodecs, tc.codecs) || c.MaxBitrateKbps != 120000 || p.Name != "1080p" || p.MaxHeight != 1080 || p.AllowHDR || (!tc.explicit && c.MaxHeight != 2160) {
						t.Fatalf("unexpected capability selection: codecs=%v height=%d bitrate=%d quality=%+v", c.VideoCodecs, c.MaxHeight, c.MaxBitrateKbps, p)
					}
					return frontend.CapabilityResult{Client: c, Quality: p}, err
				}},
			})
			id := ids.RatingKeyGUID(core.MovieKey(1124))
			user, _ := ids.GUID(ids.User, viewer.ID)
			requestURL := "/jellyfin/Items/" + id + "/PlaybackInfo?UserId=" + user + "&StartTimeTicks=0&IsPlayback=true&AutoOpenLiveStream=true&MaxStreamingBitrate=140000000&MaxStaticBitrate=140000000&MediaSourceId=" + id + "&AudioStreamIndex=1"
			req := httptest.NewRequest(http.MethodPost, requestURL, strings.NewReader(strings.Replace(request, "DIRECT", tc.direct, 1)))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", `MediaBrowser Client="Jellyfin Roku", Device="Roku Streambar", DeviceId="roku-1124", Version="3.2.5", Token="grant"`)
			rec := httptest.NewRecorder()
			inst.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("PlaybackInfo %d %s\n%s", rec.Code, rec.Body, &logs)
			}
			var response struct {
				MediaSources []struct {
					TranscodingURL         string
					TranscodingSubProtocol string
				}
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil || len(response.MediaSources) != 1 {
				t.Fatalf("PlaybackInfo response: %v\n%s", err, rec.Body)
			}
			source := response.MediaSources[0]
			if source.TranscodingSubProtocol != "hls" || !strings.HasPrefix(source.TranscodingURL, "/sessions/media/") || !strings.HasSuffix(source.TranscodingURL, "/master.m3u8") {
				t.Fatalf("expected a Roku-relative HLS URL, got %+v", source)
			}
			fetch := func(path string) string {
				t.Helper()
				rec := httptest.NewRecorder()
				inst.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
				if rec.Code != http.StatusOK {
					t.Fatalf("GET %s returned %d: %s", path, rec.Code, rec.Body)
				}
				return rec.Body.String()
			}
			next := func(from, playlist string) string {
				t.Helper()
				base, err := url.Parse(from)
				if err != nil || !strings.HasPrefix(playlist, "#EXTM3U") {
					t.Fatalf("invalid playlist at %s: %s", from, playlist)
				}
				for _, line := range strings.Split(playlist, "\n") {
					if line != "" && !strings.HasPrefix(line, "#") {
						ref, err := base.Parse(line)
						if err != nil {
							t.Fatal(err)
						}
						return ref.String()
					}
				}
				t.Fatalf("playlist contains no media URI: %s", playlist)
				return ""
			}
			masterURL := "/jellyfin" + source.TranscodingURL
			master := fetch(masterURL)
			mediaURL := next(masterURL, master)
			segment := fetch(next(mediaURL, fetch(mediaURL)))
			// Decode both tracks from the bytes returned by the actual Jellyfin URL.
			decode := mediaproc.CommandContext(t.Context(), time.Minute, ffmpeg,
				"-hide_banner", "-loglevel", "error", "-xerror", "-i", "pipe:0", "-map", "0:v:0", "-map", "0:a:0", "-f", "null", "-")
			decode.Stdin = strings.NewReader(segment)
			if out, err := decode.CombinedOutput(); err != nil {
				t.Fatalf("decode first HLS segment: %v: %s", err, out)
			}
			t.Logf("PlaybackInfo %d, decoded %d first-segment bytes\n%s", rec.Code, len(segment), master)
		})
	}
}
