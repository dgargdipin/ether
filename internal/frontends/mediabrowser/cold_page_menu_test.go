package mediabrowser

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

// A page sent before the file was read has one estimated audio track and no
// subtitles. Jellyfin's apps post those menu values back on Play, the Android
// app's native player as numbers. Only a value the viewer could have chosen
// may count as a choice.
func TestColdPageMenuValuesAreNotChoices(t *testing.T) {
	const (
		android  = "Jellyfin for Android"
		native   = `{"MediaSourceId":"$id","DeviceProfile":{},"AudioStreamIndex":1,"SubtitleStreamIndex":-1}`
		web      = `{"IsPlayback":true,"MediaSourceId":"$id","AudioStreamIndex":"1","SubtitleStreamIndex":"-1"}`
		play     = "POST /Items/$id/PlaybackInfo"
		progress = "POST /Sessions/Playing/Progress"
		stop     = "POST /Sessions/Playing/Stopped"
		stopped  = `{"ItemId":"$id","PlaySessionId":"session","PositionTicks":10000000}`
	)
	report := func(tracks string) [2]string {
		return [2]string{progress, `{"ItemId":"$id","PlaySessionId":"session","PositionTicks":10000000` + tracks + `}`}
	}
	estimated := []frontend.StreamInfo{{Index: 0, Type: "video", Codec: "h264"}, {Index: 1, Type: "audio", Codec: "aac", Channels: 2}}
	probed := append(append([]frontend.StreamInfo{}, estimated...), frontend.StreamInfo{Index: 2, Type: "audio", Codec: "aac", Language: "fr", Channels: 2},
		frontend.StreamInfo{Index: 3, Type: "subtitle", Codec: "subrip", Language: "en"})
	listed := append(append([]frontend.StreamInfo{}, estimated...), frontend.StreamInfo{Index: 2, Type: "subtitle", Codec: "subrip", Language: "en"})
	for _, tc := range []struct {
		name, product   string
		protocol        frontend.Protocol
		page            []frontend.StreamInfo
		real            bool
		steps           [][2]string
		audio, subtitle bool // whether the last play counts as the viewer's choice
	}{
		{name: "android first play", steps: [][2]string{{play, native}}},
		{name: "web first play", product: "Jellyfin Web", steps: [][2]string{{play, web}}},
		{name: "second play from the old page", steps: [][2]string{{play, native}, report(`,"AudioStreamIndex":1`), report(`,"AudioStreamIndex":1`), {stop, stopped}, {play, native}}},
		{name: "no index", steps: [][2]string{{play, `{"DeviceProfile":{}}`}}},
		{name: "picked audio", steps: [][2]string{{play, strings.Replace(native, `"AudioStreamIndex":1`, `"AudioStreamIndex":2`, 1)}}, audio: true},
		{name: "picked subtitle", steps: [][2]string{{play, strings.Replace(native, `-1`, `3`, 1)}}, subtitle: true},
		{name: "explicit query", steps: [][2]string{{play + "?AudioStreamIndex=1&SubtitleStreamIndex=-1", native}}, audio: true, subtitle: true},
		{name: "real tracks", page: probed, real: true, steps: [][2]string{{play, native}}, audio: true, subtitle: true},
		{name: "estimated page listing subtitles", page: listed, steps: [][2]string{{play, native}}, subtitle: true},
		{name: "changed while playing", steps: [][2]string{{play, native}, {play, native}}, audio: true, subtitle: true},
		{name: "changed before the second play", steps: [][2]string{{play, web}, report(`,"AudioStreamIndex":2,"SubtitleStreamIndex":4`), report(`,"AudioStreamIndex":2,"SubtitleStreamIndex":-1`), {stop, stopped}, {play, web}}, product: "Jellyfin Web", audio: true, subtitle: true},
		{name: "other jellyfin app", product: "Findroid", steps: [][2]string{{play, native}}, audio: true, subtitle: true},
		{name: "emby", protocol: "emby", steps: [][2]string{{play, native}}, audio: true, subtitle: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.product == "" {
				tc.product = android
			}
			if tc.protocol == "" {
				tc.protocol = "jellyfin"
			}
			if tc.page == nil {
				tc.page = estimated
			}
			key := frontend.MovieKey(81)
			media := frontend.MediaInfo{Container: "mkv", Streams: tc.page, Estimated: !tc.real}
			var intent frontend.PlayIntent
			inst, err := mount(t.Context(), frontend.Host{
				Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return &frontend.Viewer{ID: 41}, nil }},
				Experience: frontendtest.Experience{ItemFunc: func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
					return frontend.ItemDetail{Title: frontend.Title{Key: key, Type: "movie", Title: "First Tracks"}, Tracks: tc.page, TracksEstimated: !tc.real,
						Versions: []frontend.Version{{ID: frontend.KindAutoVersionID, Name: "Auto", Media: media}}}, nil
				}},
				Capabilities: frontendtest.Capabilities{},
				Sessions: frontendtest.Sessions{
					PlanFunc: func(_ context.Context, req frontend.PlanRequest) (frontend.PlayPlan, error) {
						if req.Intent.Estimate {
							return frontend.PlayPlan{ID: "page", Media: media, Estimated: media.Estimated, DirectPlay: true,
								Decision: frontend.Decision{Kind: "directplay", AudioStream: 1, SubtitleStream: -1, VideoCopy: true, AudioCopy: true}}, nil
						}
						intent = req.Intent
						return frontend.PlayPlan{ID: "plan", Media: frontend.MediaInfo{Container: "mkv", Streams: probed}, DirectPlay: true,
							Decision: frontend.Decision{Kind: "directplay", AudioStream: 2, SubtitleStream: -1, VideoCopy: true, AudioCopy: true}}, nil
					},
					OpenFunc: func(context.Context, frontend.OpenRequest) (frontend.Session, error) {
						return frontend.Session{ID: "session"}, nil
					},
					StartStreamFunc: func(context.Context, frontend.SessionAccess, string, frontend.StreamRequest) (string, error) {
						return "/sessions/media/session/scoped/file", nil
					},
				},
			}, "test", tc.protocol)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = inst.Close(context.Background()) })
			for _, step := range append([][2]string{{"GET /Items/$id", ""}}, tc.steps...) {
				method, path, _ := strings.Cut(strings.ReplaceAll(step[0], "$id", ids.RatingKeyGUID(key)), " ")
				r := httptest.NewRequest(method, path, strings.NewReader(strings.ReplaceAll(step[1], "$id", ids.RatingKeyGUID(key))))
				r.Header.Set("Authorization", `MediaBrowser Client="`+tc.product+`", DeviceId="device", Token="grant"`)
				w := httptest.NewRecorder()
				inst.Handler().ServeHTTP(w, r)
				if w.Code != http.StatusOK && w.Code != http.StatusNoContent {
					t.Fatalf("%s = %d %s", step[0], w.Code, w.Body)
				}
			}
			if intent.AudioSet != tc.audio || intent.SubtitleSet != tc.subtitle {
				t.Fatalf("audio choice=%v subtitle choice=%v, want %v and %v", intent.AudioSet, intent.SubtitleSet, tc.audio, tc.subtitle)
			}
			if !tc.audio && intent.Options.AudioStream >= 0 || !tc.subtitle && intent.Options.SubtitleStream >= 0 {
				t.Fatalf("a repeated page value still selects a track: %+v", intent.Options)
			}
		})
	}
}
