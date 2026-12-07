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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func TestPausedHLSResumesThroughFrontendRoutes(t *testing.T) {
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
	file := filepath.Join(dir, "media.mp4")
	if out, err := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=12", "-f", "lavfi", "-i", "sine=frequency=440", "-t", "65", "-c:v", "libx264", "-threads", "2", "-c:a", "aac", "-movflags", "+faststart", file).CombinedOutput(); err != nil {
		t.Fatalf("generate media: %v %s", err, out)
	}
	media, err := os.ReadFile(file)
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
		c.Transcode.PauseReleaseMinutes = 1
		c.Frontends = map[string]config.Frontend{"plex": {Enabled: true}, "jellyfin": {Enabled: true, Settings: map[string]any{"port": float64(0), "discovery": false}}, "vela": {Enabled: true}}
		for i := range c.Quality.Profiles {
			c.Quality.Profiles[i].MinSizeMBPerMin, c.Quality.Profiles[i].MaxSizeMBPerMin = 0, 0
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var jump atomic.Int64
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tc, err := transcode.New(cfg.Read().Transcode, logger, transcode.WithClock(func() time.Time {
		return time.Now().Add(time.Duration(jump.Load()))
	}), transcode.WithIdleTimeout(8*time.Second), transcode.WithBuffering(12*time.Second, 6*time.Second, time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	defer tc.Close()
	a, err := New(ctx, Options{
		DataDir: dir, Logger: logger, FixtureMedia: &operabilityMedia{tmdb: 999, relID: "pause-fixture", body: media},
		FixtureTranscoder: tc, plextvHTTP: &http.Client{Transport: fakePlexTVTransport{}},
		diskUsage: func() (int64, int64, error) { return 1 << 40, 1 << 39, nil },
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
	title := core.Title{Key: core.MovieKey(999), Type: core.TypeMovie, IDs: core.IDs{TMDB: 999}, Title: "Pause Fixture", Year: 2000, Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)}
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
	plex := http.Header{"X-Plex-Token": {"test-owner"}, "X-Plex-Client-Identifier": {"pause-plex"}, "X-Plex-Session-Identifier": {"pause-player"}}
	type play struct {
		manifest string
		header   http.Header
		report   func(string)
	}
	for _, protocol := range []string{"plex", "jellyfin", "vela"} {
		t.Run(protocol, func(t *testing.T) {
			call := func(method, path, body string, header http.Header) *httptest.ResponseRecorder {
				t.Helper()
				req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
				req.Host = server.Listener.Addr().String()
				for k, values := range header {
					for _, v := range values {
						req.Header.Add(k, v)
					}
				}
				if body != "" {
					req.Header.Set("Content-Type", "application/json")
				}
				w := httptest.NewRecorder()
				a.Handler().ServeHTTP(w, req)
				if w.Code >= 300 {
					t.Fatalf("%s %s HTTP %d: %s", method, req.URL.Path, w.Code, w.Body.String())
				}
				return w
			}
			var playback play
			switch protocol {
			case "plex":
				session := "pause-test"
				query := "?path=/library/metadata/" + title.Key.String() + "&session=" + session + "&directPlay=0&directStream=0&protocol=hls"
				call("GET", "/video/:/transcode/universal/decision"+query, "", plex)
				playback = play{"/video/:/transcode/universal/start.m3u8" + query, plex, func(state string) {
					call("GET", "/:/timeline?ratingKey="+title.Key.String()+"&key=/library/metadata/"+title.Key.String()+"&state="+state+"&time=44000&duration=65000&session="+session, "", plex)
				}}
			case "jellyfin":
				token, err := grants.Issue(ctx, owner.ID, nil, protocol, core.Device{ID: "pause-jellyfin"})
				if err != nil {
					t.Fatal(err)
				}
				header := http.Header{"Authorization": {fmt.Sprintf(`MediaBrowser Client="TV", DeviceId="pause-jellyfin", Token="%s"`, token)}}
				var plan struct {
					PlaySessionID string
					MediaSources  []struct{ TranscodingURL string }
				}
				rec := call("POST", "/jellyfin/Items/"+guid+"/PlaybackInfo", `{"IsPlayback":true,"EnableDirectPlay":false,"EnableDirectStream":false,"EnableTranscoding":true}`, header)
				if err := json.Unmarshal(rec.Body.Bytes(), &plan); err != nil || len(plan.MediaSources) == 0 || plan.MediaSources[0].TranscodingURL == "" {
					t.Fatalf("missing Jellyfin HLS: %s", rec.Body)
				}
				// Like Jellyfin, TranscodingUrl is relative to the server base.
				playback = play{"/jellyfin" + plan.MediaSources[0].TranscodingURL, header, func(state string) {
					call("POST", "/jellyfin/Sessions/Playing/Progress", fmt.Sprintf(`{"ItemId":%q,"PlaySessionId":%q,"PositionTicks":440000000,"IsPaused":%t}`, guid, plan.PlaySessionID, state == "paused"), header)
				}}
			case "vela":
				token, err := grants.Issue(ctx, owner.ID, nil, protocol, core.Device{ID: "pause-vela"})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := grants.IssueRefresh(ctx, protocol, token, core.Device{ID: "pause-vela"}); err != nil {
					t.Fatal(err)
				}
				header := http.Header{"Authorization": {"Bearer " + token}, "X-Vela-Device-Id": {"pause-vela"}}
				var plan struct {
					SessionID string
					Paths     []struct{ URL, Transport string }
				}
				rec := call("POST", "/vela/v0/playback", fmt.Sprintf(`{"idempotencyKey":"pause-start","titleId":%q,"client":{"device":{"id":"pause-vela"},"maxWidth":160,"maxHeight":120,"videoCodecs":["h264"],"audioCodecs":["aac"],"hls":true}}`, guid), header)
				if err := json.Unmarshal(rec.Body.Bytes(), &plan); err != nil || len(plan.Paths) == 0 || plan.Paths[0].Transport != "hls" || plan.Paths[0].URL == "" {
					t.Fatalf("missing Vela HLS: %s", rec.Body)
				}
				playback = play{plan.Paths[0].URL, header, func(state string) {
					command := "pause"
					if state == "playing" {
						command = "resume"
					}
					call("POST", "/vela/v0/sessions/"+plan.SessionID+"/commands", fmt.Sprintf(`{"idempotencyKey":%q,"kind":%q,"sourceGeneration":1,"seekGeneration":1}`, command, command), header)
				}}
			}
			var segments []string
			for depth, playlist := 0, playback.manifest; depth < 3; depth++ {
				rec := call("GET", playlist, "", playback.header)
				base, err := url.Parse(playlist)
				if err != nil {
					t.Fatal(err)
				}
				master := false
				for _, line := range strings.Split(rec.Body.String(), "\n") {
					line = strings.TrimSpace(line)
					if strings.HasPrefix(line, "#EXT-X-STREAM-INF") {
						master = true
					}
					if line == "" || strings.HasPrefix(line, "#") {
						continue
					}
					child, err := base.Parse(line)
					if err != nil {
						t.Fatal(err)
					}
					if master {
						playlist = child.RequestURI()
						break
					}
					segments = append(segments, child.RequestURI())
				}
				if !master {
					break
				}
			}
			if len(segments) < 8 {
				t.Fatalf("only %d segments", len(segments))
			}
			call("GET", segments[0], "", playback.header)
			if !tc.VideoEncoderBusy("") || len(tc.Sessions()) != 1 {
				t.Fatal("client did not start one video conversion")
			}
			encoder := tc.Sessions()[0]
			t.Cleanup(func() { _ = encoder.Close() })
			playback.report("paused")
			deadline := time.Now().Add(5 * time.Second)
			for {
				active := a.playback.Sessions()
				paused := false
				for _, session := range active {
					if session.Client.Protocol == core.Protocol(protocol) && session.ViewerState == "paused" {
						paused = true
						break
					}
				}
				if paused {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("pause never reached playback: %+v", active)
				}
				time.Sleep(20 * time.Millisecond)
			}
			jump.Add(int64(2 * time.Minute))
			deadline = time.Now().Add(5 * time.Second)
			for {
				status := encoder.EncoderStatus()
				if status != nil && status.Phase == "released" && !tc.VideoEncoderBusy("") {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("encoder did not release: %+v", status)
				}
				time.Sleep(20 * time.Millisecond)
			}
			playback.report("playing")
			// A previously published segment can still be served without a slot.
			// The transcode-package test forces a cache miss to check readmission.
			if rec := call("GET", segments[len(segments)-4], "", playback.header); rec.Body.Len() == 0 {
				t.Fatal("resumed segment was empty")
			}
		})
	}
}
