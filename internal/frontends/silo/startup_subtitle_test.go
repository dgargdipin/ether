package silo

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

type siloStartupSubtitleSessions struct {
	fakeBroker
	calls *[]string
	auto  bool
	begin func(requested, opened time.Time)
	wait  func(deadline time.Time)
}

func (s siloStartupSubtitleSessions) StartPreferredSubtitle(ctx context.Context, _ frontend.SessionAccess, id, rev string, requested time.Time) bool {
	if id != "session" || rev != "source" || requested.IsZero() {
		return false
	}
	s.begin(requested, frontend.StartupSourceOpenedAt(ctx))
	*s.calls = append(*s.calls, "begin")
	return true
}

func (s siloStartupSubtitleSessions) PreferredSubtitleAtStart(ctx context.Context, _ frontend.SessionAccess, id, rev string) (frontend.StreamInfo, bool) {
	s.wait(frontend.StartupTrackWaitDeadline(ctx))
	*s.calls = append(*s.calls, "attach")
	return frontend.StreamInfo{Type: "subtitle", Index: 3, Language: "nld", Codec: "srt", External: true, Default: s.auto && frontend.StartupSubtitleSelectionAllowed(ctx)}, id == "session" && rev == "source"
}

type siloStartupSubtitleHandles struct {
	testVersionHandles
	matched func()
}

func (h siloStartupSubtitleHandles) MatchSession(context.Context, frontend.VersionScope, string, string) error {
	h.matched()
	return nil
}

func TestSiloFirstPlanOffersProviderTrackWithoutChangingVideo(t *testing.T) {
	for _, tc := range []struct {
		name     string
		auto     bool
		delivery string
		mode     string
	}{
		{"automatic download", true, "", "convert"},
		{"manual selection", false, "", "off"},
		{"unsupported sidecar", true, `,"client_playback_context":{"deliveries":{"original_http":{"enabled":true,"supported_on_device":true,"subtitles":{"sidecar_text":false}}}}`, "off"},
		{"supported sidecar", true, `,"client_playback_context":{"deliveries":{"original_http":{"enabled":true,"supported_on_device":true,"subtitles":{"sidecar_text":true}}}}`, "convert"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			viewer := &frontend.Viewer{ID: 7}
			var receivedAt, planEntered, openReturned, firstMatch, wantDeadline time.Time
			checkBegin := func(requested, opened time.Time) {
				if requested.Before(receivedAt) || requested.After(planEntered) || opened.Before(openReturned) || opened.After(firstMatch) {
					t.Fatalf("startup timing from request %v and Open %v before offer validation %v: got %v and %v", receivedAt, openReturned, firstMatch, requested, opened)
				}
				wantDeadline = frontend.StartupTrackDeadline(requested, opened)
			}
			checkWait := func(deadline time.Time) {
				if !deadline.Equal(wantDeadline) || deadline.IsZero() {
					t.Fatalf("subtitle wait deadline %v, want %v", deadline, wantDeadline)
				}
			}
			sessions := siloStartupSubtitleSessions{calls: &calls, auto: tc.auto, begin: checkBegin, wait: checkWait, fakeBroker: fakeBroker{
				PlanFunc: func(context.Context, frontend.PlanRequest) (frontend.PlayPlan, error) {
					planEntered = time.Now()
					return frontend.PlayPlan{
						ID: "plan", ETag: "source",
						Media: frontend.MediaInfo{Container: "mp4", Streams: []frontend.StreamInfo{
							{Type: "video", Index: 0, Codec: "h264"},
							{Type: "audio", Index: 1, Codec: "ac3", Language: "eng"},
							{Type: "audio", Index: 2, Codec: "aac", Language: "nld"},
						}},
						Decision: frontend.Decision{
							Kind: frontend.DecisionDirectPlay, VideoCopy: true, AudioCopy: true,
							AudioStream: 2, SubtitleStream: -1,
						},
					}, nil
				},
				OpenFunc: func(context.Context, frontend.OpenRequest) (frontend.Session, error) {
					calls = append(calls, "open")
					openReturned = time.Now()
					return frontend.Session{ID: "session"}, nil
				},
				StartStreamFunc: func(_ context.Context, _ frontend.SessionAccess, _ string, req frontend.StreamRequest) (string, error) {
					calls = append(calls, "start")
					if req.Format != frontend.StreamDirect || req.ReencodeVideo {
						t.Fatalf("provider track changed video delivery: %+v", req)
					}
					return "/sessions/media/session/grant/file.mp4", nil
				},
				SubtitleURLFunc: func(_ context.Context, _ frontend.SessionAccess, id string, index int, format string) (string, error) {
					if id != "session" || index != 3 || format != "vtt" {
						t.Fatalf("unexpected subtitle delivery for %s: %d %s", id, index, format)
					}
					return "/sessions/media/session/grant/subtitles/3.vtt", nil
				},
			}}
			inst, err := (Frontend{MachineID: "test"}).Mount(t.Context(), frontend.Host{
				Identity: testDeviceIdentity(frontendtest.Identity{}, viewer),
				Sessions: sessions, Capabilities: frontendtest.Capabilities{},
				VersionHandles: siloStartupSubtitleHandles{matched: func() {
					if firstMatch.IsZero() {
						firstMatch = time.Now()
					}
				}}, SourceOffers: testSourceOffers{},
			})
			if err != nil {
				t.Fatal(err)
			}
			body := `{"protocol_version":3,"file_id":"101","profile_id":"7","installation_id":"` + inst.(*instance).installationID() + `","playback_attempt_id":"attempt","client_capabilities":{"codecs_video":["h264"]}` + tc.delivery + `}`
			r := httptest.NewRequest(http.MethodPost, "/api/v2/playback/start", strings.NewReader(body))
			r.Header.Set("Authorization", "Bearer grant")
			r.Header.Set("X-Silo-Device-Id", "tv")
			w := httptest.NewRecorder()
			receivedAt = time.Now()
			inst.Handler().ServeHTTP(w, r)
			if w.Code != http.StatusCreated || !slices.Equal(calls, []string{"open", "begin", "start", "attach"}) {
				t.Fatalf("playback: %d, calls %v, %s", w.Code, calls, w.Body)
			}
			var got struct {
				Plan struct {
					Delivery string
					Source   struct {
						AudioCodec string `json:"audio_codec"`
					}
					Selected map[string]struct{ Index int } `json:"selected_tracks"`
					Subtitle struct {
						Mode      string
						Inventory []struct {
							Language string
							Source   string
							URL      string
						}
					}
				} `json:"playback_plan"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			plan := got.Plan
			_, selected := plan.Selected["subtitle"]
			if len(plan.Subtitle.Inventory) != 1 || plan.Subtitle.Mode != tc.mode || selected != (tc.mode != "off") ||
				plan.Selected["audio"].Index != 1 || plan.Delivery != "original_http" || plan.Source.AudioCodec != "aac" {
				t.Fatalf("startup track selection: %s", w.Body)
			}
			track := plan.Subtitle.Inventory[0]
			if track.Language != "nld" || track.Source != "external" || track.URL != "/api/v2/stream/session/subtitles/3.vtt" {
				t.Fatalf("initial provider track: %+v", track)
			}
		})
	}
}
