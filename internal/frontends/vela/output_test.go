package vela

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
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

type trackFixture struct{ sessionFake }

func (*trackFixture) StreamDecision(context.Context, frontend.SessionAccess, string) (core.Decision, error) {
	return core.Decision{Kind: core.DecisionRemux, AudioCopy: true, AudioStream: 7}, nil
}

func TestVelaPlaybackOutputInvariants(t *testing.T) {
	t.Run("typed delivery preserves source identities", func(t *testing.T) {
		sessions := &frontendtest.Sessions{SubtitleURLFunc: func(_ context.Context, _ frontend.SessionAccess, _ string, index int, format string) (string, error) {
			return "/sessions/media/s/grant/subtitles/" + strconv.Itoa(index) + ".vtt?ether_window=1&from_ms=0", nil
		}}
		i := &instance{host: frontend.Host{Sessions: sessions}}
		media := core.MediaInfo{Streams: []core.StreamInfo{{Index: 1, Type: "audio", Codec: "truehd", Channels: 8}, {Index: 7, Type: "audio", Codec: "ac3", Channels: 6}, {Index: 9, Type: "subtitle", Codec: "pgs"}, {Index: 11, Type: "subtitle", Codec: "ass"}}}
		d := core.Decision{AudioStream: 1, AudioCodec: "aac", SubtitleStream: 9, BurnSubtitles: true}
		audio, subs, _, selected := i.playbackTracks(context.Background(), frontend.SessionAccess{}, "s", media, d, 9, false, nil, true)
		if len(audio) != 2 || len(subs) != 2 || selected != "9" || subs[0]["codec"] != "pgs" || subs[0]["delivery"].(object)["kind"] != "burn-in" || subs[0]["url"] != nil {
			t.Fatal(audio, subs, selected)
		}
		delivery := subs[1]["delivery"].(object)
		if delivery["kind"] != "external" || delivery["format"] != "webvtt-window" || delivery["url"] != subs[1]["url"] || subs[1]["codec"] != "webvtt" {
			t.Fatal(subs[1])
		}
		d.AudioStream = 7
		d.AudioCopy = true
		audio, subs, _, selected = i.playbackTracks(context.Background(), frontend.SessionAccess{}, "s", media, d, -1, true, []string{"pgs", "ass"}, true)
		if audio[0]["codec"] != "truehd" || audio[0]["channels"] != 8 || selected != nil || subs[0]["streamIndex"] != 9 || subs[0]["delivery"].(object)["kind"] != "embedded" {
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
