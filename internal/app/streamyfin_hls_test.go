package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plextv"
)

func TestStreamyfinBitrateCapHLS(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("requires ffmpeg")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("requires ffprobe")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	dir := t.TempDir()
	file := filepath.Join(dir, "media.mkv")
	if out, err := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=size=1920x1080:rate=24", "-f", "lavfi", "-i", "sine=frequency=440", "-t", "12", "-c:v", "libx264", "-preset", "ultrafast", "-b:v", "12M", "-minrate", "12M", "-maxrate", "12M", "-bufsize", "12M", "-x264-params", "nal-hrd=cbr", "-threads", "4", "-c:a", "dca", "-strict", "experimental", file).CombinedOutput(); err != nil {
		t.Fatalf("generate media: %v %s", err, out)
	}
	media, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	uhdFile := filepath.Join(dir, "uhd.mkv")
	if out, err := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "color=size=3840x2160:rate=24", "-i", file, "-t", "12", "-map", "0:v", "-map", "1:a", "-c:v", "libx265", "-preset", "ultrafast", "-pix_fmt", "yuv420p10le", "-x265-params", "pools=2:frame-threads=2:bitrate=24000:vbv-maxrate=24000:vbv-bufsize=24000:strict-cbr=1:hrd=1:filler=1:colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc:log-level=error", "-c:a", "copy", uhdFile).CombinedOutput(); err != nil {
		t.Fatalf("generate UHD media: %v %s", err, out)
	}
	uhd, err := os.ReadFile(uhdFile)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Update(func(c *config.Config) error {
		c.SetupComplete = true
		c.Plex.Token = "test-owner"
		c.Server.DefaultStreamLimit = 8
		c.Transcode.FFmpegPath, c.Transcode.FFprobePath = ffmpeg, ffprobe
		c.Transcode.HWAccel, c.Transcode.MaxTranscodes = "none", 1
		c.Frontends = map[string]config.Frontend{"plex": {Enabled: false}, "jellyfin": {Enabled: true, Settings: map[string]any{"port": float64(0), "discovery": false}}, "vela": {Enabled: false}}
		for i := range c.Quality.Profiles {
			c.Quality.Profiles[i].MinSizeMBPerMin, c.Quality.Profiles[i].MaxSizeMBPerMin = 0, 0
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	a, err := New(ctx, Options{
		DataDir: dir, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		FixtureMedia: &streamyfinFixture{operabilityMedia: operabilityMedia{tmdb: 999, relID: "avc", body: media}, uhd: uhd},
		plextvHTTP:   &http.Client{Transport: fakePlexTVTransport{}},
		diskUsage:    func() (int64, int64, error) { return 1 << 40, 1 << 39, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	title := core.Title{Key: core.MovieKey(999), Type: core.TypeMovie, IDs: core.IDs{TMDB: 999}, Title: "Streamyfin Fixture", Year: 2000, Runtime: 12 * time.Second, Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)}
	if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.ExecContext(ctx, "UPDATE catalog_titles SET detail=1,detail_at=? WHERE key=?", time.Now().Unix(), int64(title.Key)); err != nil {
		t.Fatal(err)
	}
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	guid := ids.RatingKeyGUID(title.Key)
	server := httptest.NewServer(a.Handler())
	defer server.Close()
	a.frontends.start(ctx, server.Listener.Addr())
	defer a.frontends.stop()
	token, err := grants.Issue(ctx, owner.ID, nil, "jellyfin", core.Device{ID: "reno11"})
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
		req.Host = server.Listener.Addr().String()
		req.Header.Set("User-Agent", "okhttp/4.12.0")
		req.Header.Set("Authorization", fmt.Sprintf(`MediaBrowser Client="Streamyfin", Device="Reno11", DeviceId="reno11", Version="0.55.1", Token="%s"`, token))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("%s %s: HTTP %d: %s", method, req.URL.Path, w.Code, w.Body.String())
		}
		return w
	}
	// Streamyfin 0.55.1 sends the cap in the body, takes MediaSources[0],
	// and appends the returned TranscodingUrl to its configured server base.
	// Android mobile uses MPV. This is its non-AV1 profile with subtitle
	// delivery omitted because neither source contains subtitles.
	const profile = `{
		"Name":"1. MPV", "MaxStaticBitrate":999999999, "MaxStreamingBitrate":999999999,
		"CodecProfiles":[
			{"Type":"Video","Codec":"h264,mpeg4,divx,xvid,wmv,vc1,vp8,vp9"},
			{"Type":"Video","Codec":"hevc,h265","Conditions":[{"Condition":"LessThanEqual","Property":"VideoLevel","Value":"153","IsRequired":false},{"Condition":"NotEquals","Property":"VideoRangeType","Value":"DOVI","IsRequired":true}]},
			{"Type":"Audio","Codec":"aac,ac3,eac3,mp3,flac,vorbis,opus,pcm"}
		],
		"DirectPlayProfiles":[
			{"Type":"Video","Container":"mp4,mkv,avi,mov,flv,ts,m2ts,webm,ogv,3gp,hls","VideoCodec":"h264,hevc,mpeg4,divx,xvid,wmv,vc1,vp8,vp9,avi,mpeg,mpeg2video","AudioCodec":"aac,mp3,flac,opus,vorbis,ac3,eac3,dts,truehd,wma"},
			{"Type":"Audio","Container":"mp3,m4a,aac,ogg,flac,wav,webm,mka","AudioCodec":"mp3,aac,flac,vorbis,opus,pcm"}
		],
		"TranscodingProfiles":[
			{"Type":"Video","Context":"Streaming","Protocol":"hls","Container":"ts","VideoCodec":"h264,hevc","AudioCodec":"aac,mp3,ac3,dts","MaxAudioChannels":"6"},
			{"Type":"Audio","Context":"Streaming","Protocol":"http","Container":"mp3","AudioCodec":"mp3","MaxAudioChannels":"2"}
		]
	}`
	var info struct {
		PlaySessionID string
		MediaSources  []struct {
			TranscodingURL       string
			TranscodingContainer string
			MediaStreams         []struct {
				Codec  string
				Height int
			}
		}
	}
	body := fmt.Sprintf(`{"isPlayback":true,"autoOpenLiveStream":true,"audioStreamIndex":0,"subtitleStreamIndex":-1,"startTimeTicks":0,"maxStreamingBitrate":8000000,"mediaSourceId":null,"deviceProfile":%s}`, profile)
	offer := call("POST", "/jellyfin/Items/"+guid+"/PlaybackInfo", body)
	if err := json.Unmarshal(offer.Body.Bytes(), &info); err != nil || info.PlaySessionID == "" || len(info.MediaSources) == 0 || info.MediaSources[0].TranscodingURL == "" {
		t.Fatalf("missing transcode offer: %v %s", err, offer.Body)
	}
	source := info.MediaSources[0]
	if source.TranscodingContainer != "ts" || len(source.MediaStreams) == 0 || source.MediaStreams[0].Codec != "h264" || source.MediaStreams[0].Height != 1080 {
		t.Fatalf("expected the 1080p AVC source with MPEG-TS HLS, got container=%s streams=%v", source.TranscodingContainer, source.MediaStreams)
	}
	if !slices.ContainsFunc(a.playback.Sessions(), func(session *core.PlaySession) bool {
		decision := session.DeliveryDecision
		return session.Key == title.Key && session.Resolution != nil && session.Resolution.Release.ID == "avc" &&
			decision != nil && decision.Kind == core.DecisionTranscode && decision.BitrateKbps > 0 && decision.BitrateKbps <= 8000
	}) {
		t.Fatal("missing AVC transcode capped at 8 Mbps")
	}
	master := "/jellyfin" + strings.Replace(source.TranscodingURL, "SubtitleMethod=Encode", "SubtitleMethod=Hls", 1)
	uris := func(path, tag string) []string {
		t.Helper()
		playlist := call("GET", path, "").Body.String()
		if !strings.HasPrefix(playlist, "#EXTM3U") || !strings.Contains(playlist, tag) {
			t.Fatalf("unexpected playlist: %s", playlist)
		}
		base, err := url.Parse(path)
		if err != nil {
			t.Fatal(err)
		}
		var refs []string
		for _, line := range strings.Split(playlist, "\n") {
			if line = strings.TrimSpace(line); line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			ref, err := base.Parse(line)
			if err != nil {
				t.Fatal(err)
			}
			refs = append(refs, ref.RequestURI())
		}
		return refs
	}
	variants := uris(master, "#EXT-X-STREAM-INF:")
	if len(variants) == 0 {
		t.Fatal("master has no variant")
	}
	segments := uris(variants[0], "#EXTINF:")
	if len(segments) < 2 {
		t.Fatalf("want two initial segments, got %d", len(segments))
	}
	for i, segment := range segments[:2] {
		got := call("GET", segment, "").Body.Bytes()
		if len(got) < 188 || got[0] != 0x47 {
			t.Fatalf("segment %d is not MPEG-TS (%d bytes)", i, len(got))
		}
		t.Logf("segment %d: %d bytes", i, len(got))
	}
}

type streamyfinFixture struct {
	operabilityMedia
	uhd []byte
}

func (m *streamyfinFixture) Search(ctx context.Context, q core.SearchRequest) ([]core.Release, error) {
	releases, err := m.operabilityMedia.Search(ctx, q)
	if err != nil || len(releases) == 0 {
		return releases, err
	}
	releases[0].Name = q.Title + ".2000.1080p.BluRay.H264.DTS"
	releases[0].Size = 24 << 20
	releases[0].Info.Height = 1080
	releases[0].Info.Source = core.SourceBluRay
	releases[0].Info.AudioCodec = "dts"
	releases[0].Info.Container = "mkv"
	uhd := releases[0]
	uhd.ID, uhd.GUID = "uhd", "uhd"
	uhd.Name = q.Title + ".2000.2160p.UHD.BluRay.DV.HDR10.HEVC.DTS"
	uhd.Size = 90 << 20
	uhd.Info.Height, uhd.Info.VideoCodec, uhd.Info.HDR10, uhd.Info.DolbyVision = 2160, "hevc", true, true
	return []core.Release{uhd, releases[0]}, nil
}

func (m *streamyfinFixture) FetchNZB(ctx context.Context, r core.Release) ([]byte, error) {
	if r.ID == "uhd" {
		return m.uhd, nil
	}
	return m.operabilityMedia.FetchNZB(ctx, r)
}

func (m *streamyfinFixture) Open(ctx context.Context, id string, nzb []byte) (core.MediaSource, error) {
	if id == "uhd" {
		return &operabilitySource{id: id, body: nzb}, nil
	}
	return m.operabilityMedia.Open(ctx, id, nzb)
}
