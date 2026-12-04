package vela

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

// An in-flight host report owns neither byte serving nor the newer UI clock.
func TestVelaObservationOrdering(t *testing.T) {
	for _, seek := range []bool{false, true} {
		name := "sequence"
		if seek {
			name = "seek"
		}
		t.Run(name, func(t *testing.T) {
			entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			var heartbeat frontend.Timeline
			sessions := &frontendtest.Sessions{ReportFunc: func(_ context.Context, _ frontend.SessionAccess, _ string, report frontend.Timeline) error {
				if report.Sequence == 1 {
					close(entered)
					<-release
				}
				if report.Sequence >= 3 {
					heartbeat = report
				}
				return nil
			}, ServeMediaFunc: func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("media")) }}
			s := &playSession{scope: "fake-family", viewer: 1, device: "device", source: 2, seek: 3, signal: make(chan struct{}), plan: object{"sessionId": "session", "selectedPathId": "original", "paths": []object{{"id": "original", "transport": "file"}}}}
			i := &instance{host: frontend.Host{Identity: identityFake{}, Sessions: sessions}, sessions: map[string]*playSession{"session": s}}
			request := func(payload string) *http.Request {
				r := httptest.NewRequest("POST", "/sessions/session/observations", nil)
				r.SetPathValue("id", "session")
				r.Header.Set("Authorization", "Bearer token")
				r.Header.Set("X-Vela-Device-Id", "device")
				return r.WithContext(context.WithValue(r.Context(), bodyKey{}, json.RawMessage(payload)))
			}
			old := httptest.NewRecorder()
			go func() {
				defer close(done)
				i.observe(old, request(`{"sourceGeneration":2,"seekGeneration":3,"sequence":1,"positionSeconds":10,"state":"playing","selectedPathId":"original"}`))
			}()
			defer func() { unblock(); <-done }()
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("report did not start")
			}
			mediaDone := make(chan struct{})
			go func() {
				defer close(mediaDone)
				i.serveObservedMedia(httptest.NewRecorder(), httptest.NewRequest("GET", "/sessions/media/session/grant/file", nil))
			}()
			select {
			case <-mediaDone:
			case <-time.After(time.Second):
				t.Fatal("media waited for report")
			}
			w := httptest.NewRecorder()
			if seek {
				i.command(w, request(`{"kind":"seek","sourceGeneration":2,"seekGeneration":3,"positionSeconds":90}`))
			} else {
				i.observe(w, request(`{"sourceGeneration":2,"seekGeneration":3,"sequence":2,"positionSeconds":90,"state":"paused","selectedPathId":"original"}`))
			}
			if w.Code != 200 {
				t.Fatalf("newer operation: %d %s", w.Code, w.Body.String())
			}
			// Release and join before inspecting the final state.
			unblock()
			<-done
			if s.position != 90*time.Second || (!seek && s.sequence != 2) || (seek && s.seek != 4) {
				t.Fatalf("older report replaced newer clock: position=%s sequence=%d seek=%d", s.position, s.sequence, s.seek)
			}
			if seek && old.Code != 409 || !seek && old.Code != 200 {
				t.Fatalf("old response: %d", old.Code)
			}
			if !seek {
				call := func(seq int, state, sample string) int {
					w := httptest.NewRecorder()
					payload := fmt.Sprintf(`{"sourceGeneration":2,"seekGeneration":3,"sequence":%d,"positionSeconds":%d,"state":%q,"selectedPathId":"original","throughputBps":%s}`, seq, 90+seq, state, sample)
					i.observe(w, request(payload))
					return w.Code
				}
				if code := call(3, "playing", "0"); code != 200 || s.sequence != 3 || heartbeat.Sequence != 3 ||
					heartbeat.Position != 93*time.Second || heartbeat.State != "playing" || heartbeat.ThroughputBps != 0 {
					t.Fatalf("zero throughput dropped the progress report or heartbeat: status=%d sequence=%d report=%+v", code, s.sequence, heartbeat)
				}
				warned := s.lastObservationWarning
				if warned.IsZero() {
					t.Fatal("invalid throughput was discarded without a warning")
				}
				revision, cursor := s.revision, s.cursor
				if code := call(4, "buffering", "10000001"); code != 200 || heartbeat.ThroughputBps != 10000001 {
					t.Fatalf("throughput report: status=%d report=%+v", code, heartbeat)
				}
				if s.revision <= revision || s.cursor != cursor || s.plan["positionSeconds"] != float64(94) || s.plan["state"] != "recovering" {
					t.Fatalf("snapshot clock and SSE cursor diverged incorrectly: %v, cursor=%d", s.plan, s.cursor)
				}
				s.lastPlanEvent = time.Time{}
				if code := call(5, "buffering", "10000000"); code != 200 || s.cursor <= cursor {
					t.Fatalf("pending clock was not published when keep-alive became due: status=%d cursor=%d", code, s.cursor)
				}
				cursor = s.cursor
				if code := call(6, "paused", "10000000"); code != 200 || s.cursor <= cursor {
					t.Fatalf("pause was not published: status=%d cursor=%d", code, s.cursor)
				}
				for n, sample := range []string{"-1", "10000000001", "1e500", `"fast"`, "null", "{}"} {
					seq := n + 7
					if code := call(seq, "playing", sample); code != 200 || heartbeat.Sequence != uint64(seq) || heartbeat.ThroughputBps != 0 {
						t.Fatalf("invalid throughput %s affected the report: status=%d report=%+v", sample, code, heartbeat)
					}
				}
				s.plan["selectedAudioTrackId"] = "1"
				s.plan["selectedSubtitleTrackId"] = "2"
				w := httptest.NewRecorder()
				i.observe(w, request(`{"sourceGeneration":2,"seekGeneration":3,"sequence":13,"positionSeconds":103,"state":"playing","selectedPathId":"original","audioTrackId":7,"subtitleTrackId":[],"error":{"class":"decoder","message":4},"droppedFrames":"bad","transferredBytes":-1}`))
				if w.Code != 200 || heartbeat.Sequence != 13 || heartbeat.AudioStreamIndex != nil || heartbeat.SubtitleStreamIndex != nil ||
					s.plan["selectedAudioTrackId"] != "1" || s.plan["selectedSubtitleTrackId"] != "2" || len(s.clientErrors) != 0 {
					t.Fatalf("invalid optional fields affected the observation: status=%d report=%+v plan=%v", w.Code, heartbeat, s.plan)
				}
				if s.lastObservationWarning != warned {
					t.Fatal("repeated invalid optional fields were not rate limited")
				}
				for _, fields := range []string{
					`"state":"playing"`,
					`"state":"playing","positionSeconds":null`,
					`"state":"playing","positionSeconds":-1`,
					`"state":"invalid","positionSeconds":0`,
				} {
					w := httptest.NewRecorder()
					i.observe(w, request(`{"sourceGeneration":2,"seekGeneration":3,"sequence":14,"selectedPathId":"original",`+fields+`}`))
					if w.Code != 400 || heartbeat.Sequence != 13 {
						t.Fatalf("invalid required fields %s reached the report: status=%d report=%+v", fields, w.Code, heartbeat)
					}
				}
			}
		})
	}
}
