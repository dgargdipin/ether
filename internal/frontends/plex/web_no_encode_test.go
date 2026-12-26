package plex

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/resolver"
)

var webUHDCandidateTitle = regexp.MustCompile(`<Media(?: [^>]*)? title="(2160p(?: · [^"]*)?)"`)

func TestPlexWebAutoWithVideoEncodeDisabled(t *testing.T) {
	for _, playable := range []bool{true, false} {
		name := "no compatible release"
		if playable {
			name = "1080p available"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv("ETHER_POLICY_DISABLE", "video-encode")
			store, err := config.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			cfg := store.Read()
			cfg.Quality.Default, cfg.Quality.DefaultAway, cfg.Quality.Rules = "test", "", nil
			cfg.Quality.Profiles = []core.QualityProfile{{Name: "test", MaxHeight: 2160, AllowHDR: true}}
			cfg.Resolver.AlternativesPerResolution = true
			cfg.Cache.DisableSpeculation = true

			releases := []core.Release{{ID: "uhd", GUID: "uhd", Name: "Fjord.Harbor.1999.2160p.WEB-DL.HDR10.HEVC-GRP", Size: 20 << 30, NZBURL: "offline"}}
			if playable {
				releases = append(releases, core.Release{ID: "hd", GUID: "hd", Name: "Fjord.Harbor.1999.1080p.WEB-DL.H264.AAC-GRP", Size: 3 << 30, NZBURL: "offline"})
			}
			rs := resolver.New(&issue94Indexer{releases}, nil, nil, cfg, resolver.Options{})
			defer rs.Close()
			f := newFixture(func(d *testServerDeps) {
				setDepsConfig(d, func() config.Config { return cfg })
				d.DisableEnrichment = true
			})
			defer f.srv.Close()
			tr := &issue94Transcoder{newFakeTranscoder(core.Decision{})}
			mgr, err := playback.New(playback.Deps{Catalog: f.catalog, Resolver: rs, Engine: issue94Engine{}, Transcoder: tr,
				SelectProfile: func(c core.ClientCaps, u *core.User, _ string) core.QualityProfile { return rs.ProfileFor(c, u) },
				NativeProbe: func(_ context.Context, source core.MediaSource) (*core.MediaInfo, error) {
					if source.ReleaseID() != "hd" {
						t.Errorf("opened incompatible source %q", source.ReleaseID())
					}
					return &core.MediaInfo{Container: "mp4", Duration: fightClub.Runtime, BitrateKbps: 4200, Streams: []core.StreamInfo{
						{Index: 0, Type: "video", Codec: "h264", Profile: "high", Level: 41, Width: 1920, Height: 1080},
						{Index: 1, Type: "audio", Codec: "aac", Channels: 2},
					}}, nil
				},
			}, cfg, playback.Options{DataDir: t.TempDir(), SessionSurface: func(string) string { return "" }})
			if err != nil {
				t.Fatal(err)
			}
			defer mgr.Close()
			rs.SetProbedMedia(mgr.CachedReleaseProbe)
			f.srv.setPlayback(mgr)
			f.srv.setTranscoder(tr)
			f.srv.setVariants(plezySlotVariants{rs, mgr})

			// The Web conformance decision uses hasMDE, direct play/stream and
			// HLS. These profile declarations describe a browser limited to SDR.
			headers := []string{"X-Plex-Product", "Plex Web", "X-Plex-Platform", "Firefox", "X-Plex-Client-Identifier", "web-no-encode",
				"X-Plex-Client-Profile-Name", "Firefox", "X-Plex-Client-Capabilities", "videoDecoders=h264{resolution:1080&level:51};audioDecoders=aac",
				"X-Plex-Client-Profile-Extra", "add-direct-play-profile(type=videoProfile&container=mp4&videoCodec=h264&audioCodec=aac)+add-transcode-target(type=videoProfile&context=streaming&protocol=hls&container=mp4&videoCodec=h264&audioCodec=aac)",
				"Accept", "application/xml"}
			path := "/library/metadata/" + fightClub.Key.String()
			q := url.Values{"path": {path}, "mediaIndex": {"0"}, "partIndex": {"0"}, "session": {"web-no-encode"}, "hasMDE": {"1"}, "protocol": {"hls"}, "directPlay": {"1"}, "directStream": {"1"}, "videoQuality": {"8"}}
			base := "/video/:/transcode/universal/"
			d := f.get(t, base+"decision?"+q.Encode(), headers...)
			if !playable {
				if d.Code != http.StatusOK || !strings.Contains(d.Body.String(), `mdeDecisionCode="2000"`) || !strings.Contains(d.Body.String(), "No playable version for this device") {
					t.Fatalf("expected Plex MDE failure: %d %s", d.Code, d.Body.String())
				}
				start := f.get(t, base+"start.m3u8?"+q.Encode(), headers...)
				if start.Code < 400 || strings.Contains(start.Body.String(), "#EXTM3U") {
					t.Fatalf("failed decision produced a stream: %d %s", start.Code, start.Body.String())
				}
				return
			}
			if d.Code != http.StatusOK || !strings.Contains(d.Body.String(), `decision="directplay"`) || !strings.Contains(d.Body.String(), `videoCodec="h264"`) {
				t.Fatalf("expected 1080p H.264 Direct Play: %d %s", d.Code, d.Body.String())
			}
			ps, ok := mgr.SessionFor(ownerUser.ID, "web-no-encode", fightClub.Key)
			if !ok || ps.Resolution.Release.ID != "hd" {
				t.Fatalf("Auto admitted %+v", ps)
			}
			start := f.get(t, base+"start.m3u8?"+q.Encode(), headers...)
			if start.Code != http.StatusOK || !strings.Contains(start.Body.String(), "#EXTM3U") {
				t.Fatalf("HLS fallback did not start: %d %s", start.Code, start.Body.String())
			}
			versions := f.get(t, path+"?includeMarkers=1&includeChapters=1&includeStreams=1", headers...)
			body := versions.Body.String()
			var uhd string
			if title := webUHDCandidateTitle.FindStringSubmatch(body); title != nil {
				uhd = mediaBlock(body, title[1])
			}
			if versions.Code != http.StatusOK || !strings.Contains(body, `videoResolution="1080"`) || uhd == "" {
				t.Fatalf("Play Version should show both 1080p and 4K: %d %s", versions.Code, versions.Body.String())
			}
			if strings.Contains(body, " · 0.0 GB · ") {
				t.Fatalf("Play Version showed a rounded zero size: %s", body)
			}
			// The 4K row names the 4K file the title's release set holds
			// (its rows come from release descriptors, not from what this
			// browser can play). Web cannot play it without video encode,
			// so it is a picker-only offer: its Part and source rate, no
			// resolution, codec or container for Web's own choice to use.
			if !strings.Contains(uhd, "<Part ") || strings.Contains(uhd, "videoResolution=") || strings.Contains(uhd, "videoCodec=") || strings.Contains(uhd, "container=") {
				t.Fatalf("the 4K row should keep its Part without claiming file facts: %s", uhd)
			}
		})
	}
}
