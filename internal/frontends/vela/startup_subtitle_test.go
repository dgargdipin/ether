package vela

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

type velaDetailSubtitleCatalog struct {
	frontend.SubtitleCatalog
	project func(frontend.SourceTrackRequest) frontend.MediaInfo
}

func (s velaDetailSubtitleCatalog) ProjectSourceTracks(_ context.Context, req frontend.SourceTrackRequest) frontend.MediaInfo {
	return s.project(req)
}

func TestVelaFirstTitleDetailPreparesTracksForDisplayedCopy(t *testing.T) {
	key := core.MovieKey(14)
	canPlay := true
	detail := frontend.ItemDetail{
		Title: frontend.Title{Key: key, Type: core.TypeMovie, Title: "Film"}, CanPlay: &canPlay, TracksEstimated: true,
		Versions: []frontend.Version{{
			ID: "auto", ReleaseID: "release", ETag: "revision",
			Display: frontend.VersionDisplay{ReleaseName: "Film.2026.1080p"},
			Media: frontend.MediaInfo{Streams: []frontend.StreamInfo{
				{Type: "video", Codec: "h264"}, {Type: "audio", Index: 1, Codec: "aac", Language: "nld"},
			}},
		}},
	}
	calls := 0
	i := &instance{host: frontend.Host{
		Identity: identityFake{},
		Experience: frontendtest.Experience{ItemFunc: func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
			return detail, nil
		}},
		Subtitles: velaDetailSubtitleCatalog{project: func(req frontend.SourceTrackRequest) frontend.MediaInfo {
			calls++
			if req.Title == nil || req.Title.Key != key || req.Access.Viewer.ID != 1 || req.Access.Device.ID != "device" ||
				req.Access.Protocol != "vela" || req.Media.Video() == nil || req.ReleaseID != "release" ||
				req.ReleaseName != "Film.2026.1080p" || req.SourceRevision != "revision" ||
				!req.RequestedAt.IsZero() || !req.SourceOpenedAt.IsZero() || !req.BackgroundUntil.IsZero() {
				t.Fatalf("title request must prepare one authorized copy without waiting: %+v", req)
			}
			req.Media.Streams = append(slices.Clone(req.Media.Streams), frontend.StreamInfo{
				Type: "subtitle", Index: 2, Codec: "srt", Language: "nld", External: true, ExternalURL: "provider-secret",
			})
			return req.Media
		}},
	}}
	w, out := detailColdRead(t, i, key, "", "")
	if w.Code != 200 || calls != 1 || !strings.Contains(string(out["mediaSummary"]), `"subtitles":[{"codec":"srt","index":2,"language":"nld"}]`) ||
		strings.Contains(w.Body.String(), "provider-secret") {
		t.Fatalf("first title: %d %d %s", w.Code, calls, w.Body)
	}
	canPlay = false
	w, _ = detailColdRead(t, i, key, "", "")
	if w.Code != 200 || calls != 1 {
		t.Fatalf("playback-denied title prepared tracks: %d %d %s", w.Code, calls, w.Body)
	}
}

type velaStartupSubtitleSessions struct {
	sessionFake
	calls *[]string
	auto  bool
	begin func(requested, opened time.Time)
	wait  func(deadline time.Time)
}

func (s velaStartupSubtitleSessions) StartPreferredSubtitle(ctx context.Context, _ frontend.SessionAccess, id, rev string, requested time.Time) bool {
	if id != "session" || rev != "source" || requested.IsZero() {
		return false
	}
	s.begin(requested, frontend.StartupSourceOpenedAt(ctx))
	*s.calls = append(*s.calls, "begin")
	return true
}

func (s velaStartupSubtitleSessions) PreferredSubtitleAtStart(ctx context.Context, _ frontend.SessionAccess, id, rev string) (frontend.StreamInfo, bool) {
	s.wait(frontend.StartupTrackWaitDeadline(ctx))
	*s.calls = append(*s.calls, "attach")
	return frontend.StreamInfo{Type: "subtitle", Index: 3, Language: "nld", Codec: "srt", External: true, Default: s.auto}, id == "session" && rev == "source"
}

func TestVelaFirstPlanOffersProviderTrackWithoutChangingVideo(t *testing.T) {
	for _, tc := range []struct {
		name string
		auto bool
		want any
	}{
		{"automatic download", true, "3"},
		{"manual selection", false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newDVHarness()
			var calls []string
			receivedAt := time.Now()
			var openReturned, wantDeadline time.Time
			checkBegin := func(requested, opened time.Time) {
				if !requested.Equal(receivedAt) || opened.Before(openReturned) || opened.After(time.Now()) {
					t.Fatalf("startup timing from request %v and Open %v: got %v and %v", receivedAt, openReturned, requested, opened)
				}
				wantDeadline = frontend.StartupTrackDeadline(requested, opened)
			}
			checkWait := func(deadline time.Time) {
				if !deadline.Equal(wantDeadline) || deadline.IsZero() {
					t.Fatalf("subtitle wait deadline %v, want %v", deadline, wantDeadline)
				}
			}
			h.i.host.Sessions = velaStartupSubtitleSessions{calls: &calls, auto: tc.auto, begin: checkBegin, wait: checkWait, sessionFake: sessionFake{
				PlanFunc: func(context.Context, frontend.PlanRequest) (frontend.PlayPlan, error) {
					return frontend.PlayPlan{
						ID: "plan", ETag: "source",
						Media: frontend.MediaInfo{Container: "mp4", Streams: []frontend.StreamInfo{
							{Type: "video", Index: 0, Codec: "h264"},
							{Type: "audio", Index: 1, Codec: "aac", Language: "eng"},
							{Type: "audio", Index: 2, Codec: "aac", Language: "nld"},
						}},
						Decision: frontend.Decision{
							Kind: frontend.DecisionDirectPlay, Reason: "original_runtime",
							VideoCopy: true, AudioCopy: true, AudioStream: 2, SubtitleStream: -1,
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
			raw, err := json.Marshal(object{
				"titleId": ids.RatingKeyGUID(core.MovieKey(1)), "positionSeconds": 0,
				"client": dvClient(nil, nil),
			})
			if err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest(http.MethodPost, "/vela/v0/playback", nil)
			r.Header.Set("X-Vela-Device-Id", "apple-tv")
			r.Header.Set("Authorization", "Bearer access")
			ctx := context.WithValue(r.Context(), playbackRequestTimeKey{}, receivedAt)
			ctx = context.WithValue(ctx, bodyKey{}, json.RawMessage(raw))
			w := httptest.NewRecorder()
			h.i.playback(w, r.WithContext(ctx))
			if w.Code != 200 || !slices.Equal(calls, []string{"open", "begin", "start", "attach"}) {
				t.Fatalf("playback: %d, calls %v, %s", w.Code, calls, w.Body)
			}
			var got map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			tracks, _ := got["subtitleTracks"].([]any)
			if len(tracks) != 1 {
				t.Fatalf("initial subtitle inventory: %v", tracks)
			}
			track := tracks[0].(map[string]any)
			if track["id"] != "3" || track["language"] != "nld" || track["url"] != "/sessions/media/session/grant/subtitles/3.vtt" ||
				got["selectedSubtitleTrackId"] != tc.want || got["selectedAudioTrackId"] != "2" {
				t.Fatalf("startup track selection: %s", w.Body)
			}
		})
	}
}
