package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontends/mediabrowser"
	"github.com/braedonsaunders/ether/internal/sessions"
	"github.com/coder/websocket"
)

// Through the real broker and the Jellyfin frontend: an owner message
// arrives as a brief DisplayMessage toast on the player's socket, a stop's
// reason stays up until dismissed, and a stop looks the sessions up first
// so its reason can follow the Playstate Stop.
func TestPlayerMessagesOnJellyfin(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	viewer := &core.Viewer{ID: 2}
	p := &activityPlayback{entries: map[string]*core.PlaySession{}}
	active := func(_ context.Context, id int64) (*core.Viewer, error) {
		if id != viewer.ID {
			return nil, core.ErrUnauthorized
		}
		return viewer, nil
	}
	events := sessions.NewEventBus(nil, active)
	defer events.Close()
	broker, err := sessions.NewBroker(sessions.BrokerDeps{SurfacePolicy: sessionPolicy, Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
		return &core.Title{Key: k}, nil
	}, Playback: coldFixturePlayback{p}, Transcoder: activityTranscoder{}, Progress: activityProgress{}, ActiveViewer: active, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true }, BitrateLimit: func(*core.Viewer) int { return 0 }, OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {}, Events: events})
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Close(ctx)
	ident := frontendtest.Identity{ResolveFunc: func(_ context.Context, token string) (*core.Viewer, error) {
		if token != "grant" {
			return nil, core.ErrUnauthorized
		}
		return viewer, nil
	}}
	inst, err := (mediabrowser.Jellyfin{MachineID: "test"}).Mount(ctx, frontend.Host{Identity: ident, Sessions: sessions.BindSurface(broker, "jellyfin"), Events: sessions.BindEvents(events, "jellyfin"), Capabilities: frontendtest.Capabilities{}})
	if err != nil {
		t.Fatal(err)
	}
	const auth = `MediaBrowser Client="TV", DeviceId="tv", Token="grant"`
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/Items/"+ids.RatingKeyGUID(core.MovieKey(5))+"/PlaybackInfo", strings.NewReader(`{"EnableDirectPlay":true}`))
	r.Header.Set("Authorization", auth)
	inst.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK || len(p.Sessions()) != 1 {
		t.Fatalf("play: %d %s", w.Code, w.Body)
	}
	playID := p.Sessions()[0].ID

	srv := httptest.NewServer(inst.Handler())
	defer srv.Close()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/socket?api_key=grant&deviceId=tv", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {auth}}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(websocket.StatusNormalClosure, "")
	next := func(messageType string) map[string]any {
		t.Helper()
		for {
			_, body, err := c.Read(ctx)
			if err != nil {
				t.Fatalf("waiting for %s: %v", messageType, err)
			}
			var msg struct {
				MessageType string
				Data        map[string]any
			}
			if json.Unmarshal(body, &msg) == nil && msg.MessageType == messageType {
				return msg.Data
			}
		}
	}
	// Let the socket subscribe before the server sends anything.
	if _, _, err := c.Read(ctx); err != nil {
		t.Fatal(err)
	}

	reached := broker.MessagePlayback(ctx, playID, 1, "Dinner in 10 minutes")
	if len(reached) != 1 || reached[0].Protocol != "jellyfin" {
		t.Fatalf("message reached %+v", reached)
	}
	data := next("GeneralCommand")
	args, _ := data["Arguments"].(map[string]any)
	if data["Name"] != "DisplayMessage" || args["Text"] != "Dinner in 10 minutes" || args["Header"] != "Ether" || args["TimeoutMs"] != "10000" {
		t.Fatalf("display message = %v, want a brief toast", data)
	}
	// A stop's reason stays up until dismissed: no timeout.
	broker.MessagePlaybackSticky(ctx, playID, 1, "Server restarting", true)
	data = next("GeneralCommand")
	args, _ = data["Arguments"].(map[string]any)
	if _, timed := args["TimeoutMs"]; args["Text"] != "Server restarting" || timed {
		t.Fatalf("sticky message = %v", data)
	}
	if got := broker.MessagePlayback(ctx, playID, 1, strings.Repeat("x", sessions.MaxSessionMessage+1)); got != nil {
		t.Fatalf("an over-long message was sent: %+v", got)
	}
	if got := broker.MessagePlayback(ctx, "no-such-stream", 1, "hello"); len(got) != 0 {
		t.Fatalf("a message reached another stream: %+v", got)
	}
	// A stop looks the sessions up first and messages them after the stop,
	// once the player has left its playback screen.
	targets := broker.PlaybackSessions(playID)
	if len(targets) != 1 {
		t.Fatalf("playback sessions = %+v", targets)
	}
	if !broker.StopPlayback(ctx, playID) {
		t.Fatal("stop found no stream")
	}
	if data := next("Playstate"); data["Command"] != "Stop" {
		t.Fatalf("stop = %v", data)
	}
	broker.MessageSessions(ctx, targets, 1, "Stopped for maintenance", true)
	data = next("GeneralCommand")
	args, _ = data["Arguments"].(map[string]any)
	if _, timed := args["TimeoutMs"]; args["Text"] != "Stopped for maintenance" || timed {
		t.Fatalf("message after stop = %v", data)
	}
}

func TestValidStreamMessage(t *testing.T) {
	if text, ok := validStreamMessage("  hello \n"); !ok || text != "hello" {
		t.Fatalf("trimmed = %q %v", text, ok)
	}
	for _, bad := range []string{"", "   ", strings.Repeat("x", sessions.MaxSessionMessage+1), "\xff"} {
		if _, ok := validStreamMessage(bad); ok {
			t.Fatalf("%q accepted", bad)
		}
	}
}

func TestViewerAlertBodyFitsAPlainToast(t *testing.T) {
	if got := alertBody("  Dinner in\n10 minutes.  "); got != "Dinner in 10 minutes." {
		t.Fatalf("short = %q", got)
	}
	long := alertBody(strings.Repeat("é", 400))
	if n := len([]rune(long)); n != viewerAlertBody || !strings.HasSuffix(long, "…") {
		t.Fatalf("long = %d runes %q", n, long)
	}
}
