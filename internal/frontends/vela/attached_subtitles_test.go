package vela

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

const lateSidecarURL = "/sessions/media/session/grant/subtitles/42.vtt"

func newLateSidecarSession(selected any) *playSession {
	return &playSession{
		id: "session", item: 42, viewer: 1, device: "device", scope: "fake-family",
		source: 1, seek: 1, revision: 1, cursor: 1, signal: make(chan struct{}),
		media: frontend.MediaInfo{Streams: []frontend.StreamInfo{{Type: "subtitle", Index: 5, Codec: "pgs"}}},
		plan: object{
			"sessionId": "session", "selectedPathId": "primary",
			"paths":                   []object{{"id": "primary", "transport": "file", "kind": "direct", "sourceId": "current", "url": "/file"}},
			"subtitleTracks":          []object{{"id": "5", "delivery": object{"kind": "external", "format": "pgs"}}},
			"selectedSubtitleTrackId": selected,
		},
	}
}

func TestLateAttachedSubtitleIsOfferedWithoutChangingSelection(t *testing.T) {
	for _, tc := range []struct {
		name     string
		selected any
	}{{"PGS selected", "5"}, {"Off selected", nil}} {
		t.Run(tc.name, func(t *testing.T) {
			s := newLateSidecarSession(tc.selected)
			viewer, device := &frontend.Viewer{ID: 1}, frontend.Device{ID: "device"}
			attached := []frontend.StreamInfo{{Type: "subtitle", Index: 42, External: true, Codec: "subrip", Language: "eng"}}
			sessions := &trackFixture{sessionFake: frontendtest.Sessions{
				SubtitleURLFunc: func(_ context.Context, access frontend.SessionAccess, id string, index int, format string) (string, error) {
					if access.Viewer.ID != viewer.ID || access.Device.ID != device.ID || access.Protocol != "vela" || id != s.id || index != 42 || format != "vtt" {
						t.Fatalf("unexpected subtitle request %v %q %d %q", access, id, index, format)
					}
					return lateSidecarURL, nil
				},
				StartStreamFunc: func(context.Context, frontend.SessionAccess, string, frontend.StreamRequest) (string, error) {
					t.Fatal("sidecar changed the active stream")
					return "", nil
				},
			}}
			i := &instance{
				host: frontend.Host{Identity: identityFake{}, Sessions: sessions}, sessions: map[string]*playSession{s.id: s},
				attachedSubtitles: func(_ context.Context, _ frontend.SessionAccess, id string, item frontend.RatingKey, revision string, _ []frontend.StreamInfo, publish func(string, []frontend.StreamInfo)) {
					if id != s.id || item != s.item || revision != "current" {
						t.Fatalf("unexpected subtitle source %q %v %q", id, item, revision)
					}
					publish(revision, attached)
				},
			}
			command := func(body string) *httptest.ResponseRecorder {
				r := httptest.NewRequest("POST", "/vela/v0/sessions/session/commands", nil)
				r.SetPathValue("id", s.id)
				r.Header.Set("Authorization", "Bearer token")
				r.Header.Set("X-Vela-Device-Id", device.ID)
				r = r.WithContext(context.WithValue(r.Context(), bodyKey{}, json.RawMessage(body)))
				w := httptest.NewRecorder()
				i.command(w, r)
				return w
			}
			const pick = `{"kind":"tracks","subtitleTrackId":"42","sourceGeneration":1,"seekGeneration":1}`
			if w := command(pick); w.Code != http.StatusBadRequest {
				t.Fatalf("unoffered selection returned %d, want 400: %s", w.Code, w.Body.String())
			}
			i.refreshAttachedSubtitles(t.Context(), viewer, device, s.id, s)
			i.refreshAttachedSubtitles(t.Context(), viewer, device, s.id, s)
			if s.revision != 2 || s.source != 1 || s.seek != 1 || len(s.events) != 1 || s.plan["selectedSubtitleTrackId"] != tc.selected {
				t.Fatalf("unexpected publication or selection: %v", s.plan)
			}
			eventPlan := s.events[0]["plan"].(object)
			menu := eventPlan["subtitleTracks"].([]any)
			if len(menu) != 2 || menu[0].(object)["id"] != "5" || menu[1].(object)["id"] != "42" || menu[1].(object)["url"] != lateSidecarURL || len(s.media.Streams) != 2 {
				t.Fatalf("late sidecar missing from revised plan: %#v", eventPlan)
			}
			if w := command(pick); w.Code != http.StatusOK || s.plan["selectedSubtitleTrackId"] != "42" || s.seek != 2 {
				t.Fatalf("sidecar selection failed: %d %s", w.Code, w.Body.String())
			}
			if w := command(`{"kind":"tracks","subtitleTrackId":null,"sourceGeneration":1,"seekGeneration":2}`); w.Code != http.StatusOK || s.plan["selectedSubtitleTrackId"] != nil || s.seek != 3 {
				t.Fatalf("Off failed: %d %s", w.Code, w.Body.String())
			}
			i.refreshAttachedSubtitles(t.Context(), viewer, device, s.id, s)
			if s.revision != 4 || s.source != 1 || s.plan["selectedSubtitleTrackId"] != nil || s.plan["paths"].([]object)[0]["url"] != "/file" {
				t.Fatalf("sidecar refresh changed the viewer's choice or stream: %v", s.plan)
			}
		})
	}
}

func TestLateAttachedSubtitleRejectsStalePublication(t *testing.T) {
	for _, name := range []string{"stale revision", "changed source generation", "replaced session", "stopping session", "stopped session", "callback after refresh", "foreign viewer", "foreign device"} {
		t.Run(name, func(t *testing.T) {
			s := newLateSidecarSession(nil)
			sessions := frontendtest.Sessions{SubtitleURLFunc: func(context.Context, frontend.SessionAccess, string, int, string) (string, error) {
				return lateSidecarURL, nil
			}}
			i := &instance{host: frontend.Host{Identity: identityFake{}, Sessions: sessions}, sessions: map[string]*playSession{s.id: s}}
			viewer, device := &frontend.Viewer{ID: 1}, frontend.Device{ID: "device"}
			switch name {
			case "foreign viewer":
				viewer.ID = 2
			case "foreign device":
				device.ID = "other"
			}
			var late func(string, []frontend.StreamInfo)
			attached := []frontend.StreamInfo{{Type: "subtitle", Index: 42, External: true, Codec: "subrip"}}
			i.attachedSubtitles = func(_ context.Context, _ frontend.SessionAccess, _ string, _ frontend.RatingKey, revision string, _ []frontend.StreamInfo, publish func(string, []frontend.StreamInfo)) {
				switch name {
				case "stale revision":
					revision = "old"
				case "changed source generation":
					s.source++
				case "replaced session":
					i.sessions[s.id] = newLateSidecarSession(nil)
				case "stopping session":
					s.stopping = true
				case "stopped session":
					s.ended = time.Now()
				case "callback after refresh":
					late = publish
					return
				case "foreign viewer", "foreign device":
					t.Fatal("foreign access reached the subtitle reader")
				}
				publish(revision, attached)
			}
			i.refreshAttachedSubtitles(t.Context(), viewer, device, s.id, s)
			if late != nil {
				late("current", attached)
			}
			if len(s.media.Streams) != 1 || len(s.plan["subtitleTracks"].([]object)) != 1 || len(s.events) != 0 {
				t.Fatalf("stale publication made it into the plan: %v", s.plan)
			}
		})
	}
}
