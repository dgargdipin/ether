package vela

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

type outputFixture struct {
	core.HLSSession
	rungs []core.HLSRung
}

func (f *outputFixture) Rungs() []core.HLSRung { return f.rungs }
func (f *outputFixture) PlaybackDiagnostics() core.HLSPlaybackDiagnostics {
	return core.HLSPlaybackDiagnostics{}
}

type sessionFake = frontendtest.Sessions

type trackFixture struct {
	sessionFake
	decision *core.Decision
}

func (f *trackFixture) StreamDecision(context.Context, frontend.SessionAccess, string) (core.Decision, error) {
	if f.decision != nil {
		return *f.decision, nil
	}
	return core.Decision{Kind: core.DecisionRemux, AudioCopy: true, AudioStream: 7}, nil
}

func TestVelaPlaybackOutputInvariants(t *testing.T) {
	t.Run("captured Windows declaration offers embedded SubRip", func(t *testing.T) {
		raw, err := os.ReadFile("../../../tools/capability-matrix/results/ether-win-vela.json")
		if err != nil {
			t.Fatal(err)
		}
		var capture struct{ PlaybackDeclaration struct{ Client client } }
		if err := json.Unmarshal(raw, &capture); err != nil {
			t.Fatal(err)
		}
		media := core.MediaInfo{Streams: []core.StreamInfo{{Index: 2, Type: "subtitle", Codec: "subrip", Language: "eng"}}}
		i := &instance{host: frontend.Host{Sessions: &frontendtest.Sessions{}}}
		_, tracks, _, _ := i.playbackTracks(context.Background(), frontend.SessionAccess{}, "s", media, core.Decision{}, -1, true, capture.PlaybackDeclaration.Client, false)
		if len(tracks) != 1 || tracks[0]["codec"] != "subrip" || tracks[0]["delivery"].(object)["kind"] != "embedded" {
			t.Fatalf("embedded SubRip offer: %v", tracks)
		}
	})

	t.Run("typed delivery preserves source identities", func(t *testing.T) {
		sessions := &frontendtest.Sessions{SubtitleURLFunc: func(_ context.Context, _ frontend.SessionAccess, _ string, index int, format string) (string, error) {
			if format == "pgs" {
				return "/sessions/media/s/grant/subtitles/" + strconv.Itoa(index) + ".pgs?source=src-test", nil
			}
			return "/sessions/media/s/grant/subtitles/" + strconv.Itoa(index) + ".vtt?ether_window=1&from_ms=0", nil
		}}
		i := &instance{host: frontend.Host{Sessions: sessions}}
		media := core.MediaInfo{Streams: []core.StreamInfo{{Index: 1, Type: "audio", Codec: "truehd", Channels: 8}, {Index: 7, Type: "audio", Codec: "ac3", Channels: 6}, {Index: 9, Type: "subtitle", Codec: "pgs"}, {Index: 11, Type: "subtitle", Codec: "ass"}}}
		d := core.Decision{AudioStream: 1, AudioCodec: "aac", SubtitleStream: 9, BurnSubtitles: true}
		audio, subs, _, selected := i.playbackTracks(context.Background(), frontend.SessionAccess{}, "s", media, d, 9, false, client{}, true)
		if len(audio) != 2 || len(subs) != 2 || selected != "9" || subs[0]["codec"] != "pgs" || subs[0]["delivery"].(object)["kind"] != "burn-in" || subs[0]["url"] != nil {
			t.Fatal(audio, subs, selected)
		}
		delivery := subs[1]["delivery"].(object)
		if delivery["kind"] != "external" || delivery["format"] != "webvtt-window" || delivery["url"] != subs[1]["url"] || subs[1]["codec"] != "webvtt" {
			t.Fatal(subs[1])
		}
		media.Estimated = true
		estimatedAudio, _, estimatedSelected, _ := i.playbackTracks(context.Background(), frontend.SessionAccess{}, "s", media, d, -1, true, client{SubtitleFormats: []string{"pgs", "ass"}}, true)
		if len(estimatedAudio) != 0 || estimatedSelected != "" {
			t.Fatal(estimatedAudio, estimatedSelected)
		}
		media.Estimated = false
		d.AudioStream = 7
		d.AudioCopy = true
		windowClient := client{SubtitleFormats: []string{"pgs", "ass"}, ImageSubtitleWindowFormats: []string{"pgs"}}
		audio, subs, _, selected = i.playbackTracks(context.Background(), frontend.SessionAccess{}, "s", media, d, -1, true, windowClient, true)
		if audio[0]["codec"] != "truehd" || audio[0]["channels"] != 8 || selected != nil || subs[0]["streamIndex"] != 9 || subs[0]["delivery"].(object)["kind"] != "external" || subs[0]["delivery"].(object)["format"] != "pgs" {
			t.Fatal(audio, subs, selected)
		}
	})
	t.Run("codec evidence and generations", func(t *testing.T) {
		output := &outputFixture{rungs: []core.HLSRung{{ID: "base", Width: 1920, Height: 1080, Bandwidth: 8000000, Codecs: "estimated-should-not-escape"}}}
		sessions := &frontendtest.Sessions{TranscodeForFunc: func(context.Context, string) (core.HLSSession, bool) { return output, true }}
		i := &instance{host: frontend.Host{Sessions: sessions}}
		s := &playSession{source: 3, seek: 4, plan: object{"paths": []object{{"transport": "hls", "url": "/sessions/media/id/scoped-secret/master.m3u8", "qualities": []object{}}}}}
		i.refreshOutput(context.Background(), "id", s)
		if s.plan["paths"].([]object)[0]["initialRenditionId"] != "base" {
			t.Fatal("initial recommendation is not a real advertised rung")
		}
		q := s.plan["paths"].([]object)[0]["qualities"].([]object)[0]
		if q["videoCodec"] != "" || q["codecStatus"] != "pending" || q["url"] != "/sessions/media/id/scoped-secret/base/index.m3u8" {
			t.Fatal(q)
		}
		output.rungs[0].OutputCodecs = "avc1.640029,mp4a.40.2"
		if !i.refreshOutput(context.Background(), "id", s) {
			t.Fatal("produced init did not update plan")
		}
		q = s.plan["paths"].([]object)[0]["qualities"].([]object)[0]
		if q["videoCodec"] != "avc1.640029" || q["audioCodec"] != "mp4a.40.2" || q["codecStatus"] != "verified" {
			t.Fatal(q)
		}
		p := s.plan["preparation"].(object)
		if p["sourceGeneration"] != uint64(3) || p["seekGeneration"] != uint64(4) {
			t.Fatal("unscoped output evidence")
		}
	})
	t.Run("copy path does not offer fixed encodes as its renditions", func(t *testing.T) {
		const master = "/sessions/media/id/grant/master.m3u8"
		const encoded = "2160p40000k-h264-sdr"
		const fixedID = "quality-" + encoded
		output := &outputFixture{rungs: []core.HLSRung{
			{ID: "base", VideoCopy: true, Width: 3840, Height: 2160, Bandwidth: 48_000_000, Codec: "hevc"},
			{ID: encoded, Width: 3840, Height: 2160, Bandwidth: 40_000_000, Codec: "h264"},
		}}
		sessions := &frontendtest.Sessions{TranscodeForFunc: func(context.Context, string) (core.HLSSession, bool) { return output, true }}
		i := &instance{host: frontend.Host{Sessions: sessions}}
		copyPath := object{"id": "fallback-hls", "transport": "hls", "url": master}
		fixedPath := object{"id": fixedID, "transport": "hls", "url": fixedQualityURL(master, encoded)}
		s := &playSession{qualityRungs: map[string]string{fixedID: encoded}, plan: object{
			"selectedPathId": "fallback-hls", "paths": []object{copyPath, fixedPath},
		}}
		i.refreshOutput(context.Background(), "id", s)
		rungs := copyPath["qualities"].([]object)
		if len(rungs) != 1 || rungs[0]["id"] != "base" || copyPath["initialRenditionId"] != "base" {
			t.Fatalf("copy path advertised %v with initial rendition %v", rungs, copyPath["initialRenditionId"])
		}
		if fixedPath["url"] != master+"?rendition="+encoded || fixedPath["initialRenditionId"] != encoded {
			t.Fatalf("fixed quality path lost its rendition: %v", fixedPath)
		}
	})

	t.Run("track command and stale generation", func(t *testing.T) {
		calls := 0
		sessions := &trackFixture{}
		sessions.StartStreamFunc = func(_ context.Context, a frontend.SessionAccess, id string, r frontend.StreamRequest) (string, error) {
			calls++
			if a.Viewer.ID != 1 || a.Device.ID != "device" || id != "session" || r.Position != 47*time.Second || r.AudioStream == nil || *r.AudioStream != 7 {
				t.Fatal("restart lost authorization, position or track", a, r)
			}
			return "/sessions/media/session/grant/master.m3u8", nil
		}
		s := &playSession{scope: "fake-family", viewer: 1, device: "device", source: 2, seek: 3, position: 47 * time.Second, signal: make(chan struct{}), plan: object{"sessionId": "session", "paths": []object{{"transport": "file", "url": "/file"}}, "audioTracks": []object{{"id": "1"}, {"id": "7"}}, "selectedAudioTrackId": "1"}}
		i := &instance{host: frontend.Host{Identity: identityFake{}, Sessions: sessions}, sessions: map[string]*playSession{"session": s}}
		request := func() *httptest.ResponseRecorder {
			r := httptest.NewRequest("POST", "/vela/v0/sessions/session/commands", nil)
			r.SetPathValue("id", "session")
			r.Header.Set("Authorization", "Bearer token")
			r.Header.Set("X-Vela-Device-Id", "device")
			r = r.WithContext(context.WithValue(r.Context(), bodyKey{}, json.RawMessage(`{"kind":"tracks","audioTrackId":"7","sourceGeneration":2,"seekGeneration":3}`)))
			w := httptest.NewRecorder()
			i.command(w, r)
			return w
		}
		if w := request(); w.Code != 200 {
			t.Fatalf("command %d %s", w.Code, w.Body.String())
		}
		if s.source != 3 || s.seek != 4 || s.position != 47*time.Second || s.plan["selectedAudioTrackId"] != "7" {
			t.Fatal("track change lost generation/position", s.plan)
		}
		if w := request(); w.Code != 409 || calls != 1 {
			t.Fatal("stale track command restarted encoder", w.Code, calls)
		}

		if origin := s.plan["paths"].([]object)[0]["timelineOriginSeconds"]; origin != float64(47) {
			t.Fatal("track restart lost playlist origin", origin)
		}
		sessions.StartStreamFunc = func(_ context.Context, _ frontend.SessionAccess, _ string, r frontend.StreamRequest) (string, error) {
			if r.Position != 1433500*time.Millisecond || r.AudioStream != nil {
				t.Fatal("seek offset was not absolute", r)
			}
			return "/sessions/media/session/grant/master.m3u8", nil
		}
		r := httptest.NewRequest("POST", "/vela/v0/sessions/session/commands", nil)
		r.SetPathValue("id", "session")
		r.Header.Set("Authorization", "Bearer token")
		r.Header.Set("X-Vela-Device-Id", "device")
		r = r.WithContext(context.WithValue(r.Context(), bodyKey{}, json.RawMessage(`{"kind":"seek","positionSeconds":1433.5,"sourceGeneration":3,"seekGeneration":4}`)))
		w := httptest.NewRecorder()
		i.command(w, r)
		if w.Code != 200 || s.plan["paths"].([]object)[0]["timelineOriginSeconds"] != 1433.5 || s.position.Seconds() != 1433.5 {
			t.Fatal("seek origin was doubled/lost", w.Code, s.plan)
		}
	})
	t.Run("image subtitle changes preserve original or use burn-in as offered", func(t *testing.T) {
		for _, tc := range []struct {
			name, delivery string
			windowFormats  []string
		}{
			{"omitted", "embedded", nil},
			{"empty", "embedded", []string{}},
			{"unsupported", "burn-in", nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				starts := 0
				sessions := &trackFixture{}
				sessions.StartStreamFunc = func(_ context.Context, _ frontend.SessionAccess, _ string, req frontend.StreamRequest) (string, error) {
					starts++
					if req.Format != frontend.StreamHLS || !req.BurnImageSubtitles || req.SubtitleStream == nil || *req.SubtitleStream != 2 {
						t.Fatalf("image subtitle burn-in request = %+v", req)
					}
					return "/sessions/media/session/grant/master.m3u8", nil
				}
				original := object{"id": "primary", "transport": "file", "url": "/file", "original": true}
				fallback := object{"id": "fallback-hls", "transport": "hls", "readiness": "on-demand"}
				s := &playSession{scope: "fake-family", viewer: 1, device: "device", source: 1, seek: 1, position: 47 * time.Second,
					client: client{ImageSubtitleWindowFormats: tc.windowFormats},
					signal: make(chan struct{}), plan: object{
						"sessionId": "session", "selectedPathId": "primary", "paths": []object{original, fallback},
						"subtitleTracks": []object{{"id": "2", "codec": "pgs", "delivery": object{"kind": tc.delivery}}},
					}}
				i := &instance{host: frontend.Host{Identity: identityFake{}, Sessions: sessions}, sessions: map[string]*playSession{"session": s}}
				command := func(request json.RawMessage) *httptest.ResponseRecorder {
					r := httptest.NewRequest("POST", "/vela/v0/sessions/session/commands", nil)
					r.SetPathValue("id", "session")
					r.Header.Set("Authorization", "Bearer token")
					r.Header.Set("X-Vela-Device-Id", "device")
					r = r.WithContext(context.WithValue(r.Context(), bodyKey{}, request))
					w := httptest.NewRecorder()
					i.command(w, r)
					return w
				}
				// This is the body captured when Windows Vela selected PGS.
				request := json.RawMessage(`{"kind":"tracks","subtitleTrackId":"2","sourceGeneration":1,"seekGeneration":1}`)
				if w := command(request); w.Code != 200 || s.plan["selectedSubtitleTrackId"] != "2" || s.position != 47*time.Second {
					t.Fatalf("selection = %d %s", w.Code, w.Body.String())
				}
				if tc.delivery == "burn-in" {
					if starts != 1 || s.plan["selectedPathId"] != "fallback-hls" || s.source != 2 {
						t.Fatalf("burn-in route = %v, starts = %d", s.plan, starts)
					}
					return
				}
				if starts != 0 || s.plan["selectedPathId"] != "primary" || original["url"] != "/file" || s.source != 1 || s.seek != 2 {
					t.Fatalf("embedded track replaced the original = %v, starts = %d", s.plan, starts)
				}
				if w := command(request); w.Code != 409 {
					t.Fatalf("stale selection = %d %s", w.Code, w.Body.String())
				}
				if w := command(json.RawMessage(`{"kind":"tracks","subtitleTrackId":null,"sourceGeneration":1,"seekGeneration":2}`)); w.Code != 200 || s.plan["selectedSubtitleTrackId"] != nil || starts != 0 || s.source != 1 {
					t.Fatalf("turning off an embedded track = %d %s, starts = %d", w.Code, w.Body.String(), starts)
				}
			})
		}
	})
	t.Run("seek to the end of a finite HLS title", func(t *testing.T) {
		const duration = 2762880 * time.Millisecond
		var started []time.Duration
		var reported frontend.Timeline
		var stopped bool
		sessions := frontendtest.Sessions{
			StartStreamFunc: func(_ context.Context, _ frontend.SessionAccess, _ string, req frontend.StreamRequest) (string, error) {
				started = append(started, req.Position)
				return "/sessions/media/session/grant/master.m3u8", nil
			},
			ReportFunc: func(_ context.Context, _ frontend.SessionAccess, _ string, timeline frontend.Timeline) error {
				reported = timeline
				return nil
			},
			StopFunc: func(context.Context, frontend.SessionAccess, string) error {
				stopped = true
				return nil
			},
		}
		s := &playSession{
			id: "session", titleID: "episode", scope: "fake-family", viewer: 1, device: "dev-1",
			source: 1, seek: 1, signal: make(chan struct{}),
			media: core.MediaInfo{Duration: duration, Streams: []core.StreamInfo{
				{Type: "video", Codec: "h264"},
				{Type: "audio", Codec: "eac3", Channels: 6, Language: "eng"},
			}},
			plan: object{"sessionId": "session", "state": "paused", "selectedPathId": "primary",
				"paths": []object{{"id": "primary", "transport": "hls"}}},
		}
		i := &instance{host: frontend.Host{Identity: identityFake{}, Sessions: sessions}, sessions: map[string]*playSession{"session": s}}
		seek := func(seconds float64, generation int) object {
			t.Helper()
			r := velaReq("POST", "/vela/v0/sessions/session/commands", "")
			r.SetPathValue("id", "session")
			raw := json.RawMessage(fmt.Sprintf(`{"kind":"seek","positionSeconds":%g,"sourceGeneration":1,"seekGeneration":%d}`, seconds, generation))
			w := httptest.NewRecorder()
			i.command(w, r.WithContext(context.WithValue(r.Context(), bodyKey{}, raw)))
			var plan object
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &plan) != nil {
				t.Fatalf("seek response %d: %s", w.Code, w.Body.String())
			}
			return plan
		}
		if plan := seek(2761, 1); plan["state"] != "paused" || len(started) != 1 || started[0] != 2761*time.Second {
			t.Fatalf("ordinary seek: %+v, stream starts %v", plan, started)
		}
		plan := seek(duration.Seconds()-0.0001, 2)
		if plan["state"] != "ended" || plan["positionSeconds"] != duration.Seconds() || plan["seekGeneration"] != float64(3) {
			t.Fatalf("end seek: %+v", plan)
		}
		if !stopped || len(started) != 1 || reported.State != "ended" || reported.Position != duration || reported.Duration != duration {
			t.Fatalf("end seek side effects: stopped %v, starts %v, report %+v", stopped, started, reported)
		}
		eventPlan, _ := s.events[len(s.events)-1]["plan"].(object)
		if eventPlan["state"] != "ended" || eventPlan["positionSeconds"] != duration.Seconds() {
			t.Fatalf("end seek event: %+v", eventPlan)
		}
	})
	t.Run("sanitized manifests", func(t *testing.T) {
		got := sanitizePlaylist("#EXTM3U\n#EXT-X-MAP:URI=\"https://provider.invalid/source/init.mp4?token=secret\"\n/sessions/media/id/grant/00001.m4s?token=secret\n")
		if strings.Contains(got, "secret") || strings.Contains(got, "grant") || strings.Contains(got, "provider") || !strings.Contains(got, `URI="init.mp4"`) {
			t.Fatal(got)
		}
	})
}

func TestPublishedSessionOutputRefreshIsolation(t *testing.T) {
	output := &outputFixture{rungs: []core.HLSRung{{ID: "base", Width: 1920, Height: 1080, Bandwidth: 8000000, OutputCodecs: "avc1.640029,mp4a.40.2"}}}
	i := &instance{host: frontend.Host{Sessions: &frontendtest.Sessions{
		TranscodeForFunc: func(context.Context, string) (core.HLSSession, bool) { return output, true },
	}}}
	s := &playSession{source: 1, seek: 1, plan: object{"paths": []object{{
		"id": "primary", "transport": "hls", "url": "/sessions/media/session/grant/master.m3u8", "qualities": []object{},
	}}}}

	// A published plan may be snapshotted by the output watcher at any time.
	// Refreshing its private copy must never mutate the live map concurrently.
	s.mu.Lock()
	refresh := s.outputSnapshot()
	s.mu.Unlock()
	start := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-start
		for range 100 {
			s.mu.Lock()
			_ = s.outputSnapshot()
			s.mu.Unlock()
		}
	}()
	close(start)
	for range 100 {
		i.refreshOutput(context.Background(), "session", refresh)
	}
	<-done

	s.mu.Lock()
	s.applyOutput(refresh)
	codec := s.plan["paths"].([]object)[0]["qualities"].([]object)[0]["videoCodec"]
	s.mu.Unlock()
	if codec != "avc1.640029" {
		t.Fatalf("refreshed codec = %v, want avc1.640029", codec)
	}
}

func TestVelaImageSubtitleWindowFormats(t *testing.T) {
	ctx := context.Background()
	i := newCapHarness().i
	i.host.Sessions = &frontendtest.Sessions{
		SubtitleURLFunc: func(_ context.Context, _ frontend.SessionAccess, _ string, _ int, format string) (string, error) {
			return "/subtitles/7." + format, nil
		},
	}
	pgs := frontend.StreamInfo{Type: "subtitle", Index: 7, Codec: "hdmv_pgs_subtitle"}
	vobsub := frontend.StreamInfo{Type: "subtitle", Index: 8, Codec: "dvd_subtitle"}
	media := frontend.MediaInfo{Container: "mkv", Streams: []frontend.StreamInfo{
		{Type: "video", Index: 0, Codec: "h264", Width: 1920, Height: 1080}, pgs,
	}}
	for _, tc := range []struct {
		name, declaration              string
		original, converted            string
		explicit, pgsWindow, dvdWindow bool
	}{
		{"present with PGS", `"subtitleFormats":["vobsub"],"imageSubtitleWindowFormats":["pgs"]`, "external", "external", true, true, false},
		{"present empty", `"subtitleFormats":["pgs","vobsub"],"imageSubtitleWindowFormats":[]`, "embedded", "burn-in", true, false, false},
		{"published Windows", `"device":{"platform":"windows","appVersion":"0.3.4"},"subtitleFormats":["pgs","dvdsub","dvbsub"]`, "embedded", "burn-in", false, false, false},
		{"absent without PGS", `"subtitleFormats":["srt"]`, "burn-in", "burn-in", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var c client
			if err := json.Unmarshal([]byte(`{"hls":true,"containers":["mkv"],"videoCodecs":["h264"],`+tc.declaration+`}`), &c); err != nil {
				t.Fatal(err)
			}
			result, err := i.clientCapabilities(httptest.NewRequest("POST", "/", nil), nil, c)
			if err != nil {
				t.Fatal(err)
			}
			if result.Client.ImageSubtitleWindowsExplicit != tc.explicit {
				t.Fatalf("window declaration presence = %v, want %v", result.Client.ImageSubtitleWindowsExplicit, tc.explicit)
			}
			if result.Client.SupportsImageSubtitleWindow(pgs) != tc.pgsWindow ||
				result.Client.SupportsImageSubtitleWindow(vobsub) != tc.dvdWindow {
				t.Fatalf("unexpected bitmap window profile: %+v", result.Client.Profiles.Subtitles)
			}
			opts := frontend.DecideOptions{DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: pgs.Index}
			d := frontend.DecideTranscode(media, result.Client, opts, frontend.TranscodePolicy{})
			if tc.original == "burn-in" {
				if d.Kind != core.DecisionTranscode || !d.BurnSubtitles {
					t.Fatalf("expected burn-in, got %+v", d)
				}
			} else {
				if d.Kind != core.DecisionDirectPlay || d.BurnSubtitles {
					t.Fatalf("expected direct play without burn-in, got %+v", d)
				}
				path := object{"kind": "direct", "transport": "file"}
				_, tracks, _, selected := i.playbackTracks(ctx, frontend.SessionAccess{}, "s", media, d, pgs.Index, c.usesEmbeddedSubtitles(path), c, true)
				if len(tracks) != 1 || tracks[0]["delivery"].(object)["kind"] != tc.original || selected != "7" {
					t.Fatalf("direct: got %v, selected %v, want %s and track 7", tracks, selected, tc.original)
				}
			}
			opts.MaxHeight = 720
			d = frontend.DecideTranscode(media, result.Client, opts, frontend.TranscodePolicy{})
			if d.BurnSubtitles != (tc.converted == "burn-in") {
				t.Fatalf("converted: unexpected burn-in decision %+v", d)
			}
			_, tracks, _, _ := i.playbackTracks(ctx, frontend.SessionAccess{}, "s", media, d, pgs.Index, false, c, true)
			if len(tracks) != 1 || tracks[0]["delivery"].(object)["kind"] != tc.converted {
				t.Fatalf("converted: got %v, want %s", tracks, tc.converted)
			}
		})
	}
}

func TestVelaPublishedClientBurnsImageSubtitleInSameSession(t *testing.T) {
	for _, codec := range []string{"hdmv_pgs_subtitle", "dvd_subtitle", "dvb_subtitle"} {
		t.Run(codec, func(t *testing.T) {
			const position = 47 * time.Second
			const id = "session"
			var requests []frontend.StreamRequest
			sessions := &trackFixture{}
			sessions.StartStreamFunc = func(_ context.Context, _ frontend.SessionAccess, sessionID string, req frontend.StreamRequest) (string, error) {
				if sessionID != id || req.Position != position || req.Format != frontend.StreamHLS || req.SubtitleStream == nil {
					t.Fatalf("unexpected restart for %s: %+v", sessionID, req)
				}
				requests = append(requests, req)
				decision := frontend.Decision{Kind: frontend.DecisionRemux, SubtitleStream: *req.SubtitleStream, VideoCopy: true, AudioCopy: true}
				if req.BurnImageSubtitles {
					decision.Kind, decision.VideoCopy, decision.BurnSubtitles = frontend.DecisionTranscode, false, true
				}
				sessions.decision = &decision
				return "/sessions/media/session/grant/index.m3u8", nil
			}
			s := &playSession{scope: "fake-family", viewer: 1, device: "device", source: 1, seek: 1, position: position,
				signal: make(chan struct{}), canBurn: true, media: frontend.MediaInfo{Streams: []frontend.StreamInfo{
					{Index: 2, Type: "subtitle", Codec: codec},
				}}, plan: object{
					"sessionId": id, "selectedPathId": "primary",
					"paths": []object{{"id": "primary", "transport": "file", "kind": "direct", "original": true, "url": "/file"},
						{"id": "fallback-hls", "transport": "hls", "readiness": "on-demand"}},
					"subtitleTracks": []object{{"id": "2", "codec": codec, "delivery": object{"kind": "burn-in"}}},
				}}
			i := &instance{host: frontend.Host{Identity: identityFake{}, Sessions: sessions}, sessions: map[string]*playSession{id: s}}
			command := func(selection string, generation uint64) {
				r := httptest.NewRequest("POST", "/vela/v0/sessions/session/commands", nil)
				r.SetPathValue("id", id)
				r.Header.Set("Authorization", "Bearer token")
				r.Header.Set("X-Vela-Device-Id", "device")
				body := fmt.Sprintf(`{"kind":"tracks","subtitleTrackId":%s,"sourceGeneration":%d,"seekGeneration":%d}`, selection, generation, generation)
				r = r.WithContext(context.WithValue(r.Context(), bodyKey{}, json.RawMessage(body)))
				w := httptest.NewRecorder()
				i.command(w, r)
				if w.Code != 200 || s.plan["sessionId"] != id || s.position != position || s.source != generation+1 {
					t.Fatalf("selection %s: %d %s", selection, w.Code, w.Body.String())
				}
			}
			command(`"2"`, 1)
			if len(requests) != 1 || !requests[0].BurnImageSubtitles || requests[0].SubtitleStream == nil || *requests[0].SubtitleStream != 2 {
				t.Fatalf("expected burn-in restart: %+v", requests)
			}
			if path := selectedPlaybackPath(s.plan, s.plan["paths"].([]object)); path["kind"] != "transcode" || path["timelineOriginSeconds"] != position.Seconds() {
				t.Fatalf("unexpected burn-in path: %v", path)
			}
			command("null", 2)
			if len(requests) != 2 || requests[1].BurnImageSubtitles || requests[1].SubtitleStream == nil || *requests[1].SubtitleStream != -1 || s.plan["selectedSubtitleTrackId"] != nil {
				t.Fatalf("expected unburned restart and cleared selection: %+v", requests)
			}
			if path := selectedPlaybackPath(s.plan, s.plan["paths"].([]object)); path["kind"] != "remux" || path["timelineOriginSeconds"] != position.Seconds() {
				t.Fatalf("unexpected path after turning subtitles off: %v", path)
			}
		})
	}
}
