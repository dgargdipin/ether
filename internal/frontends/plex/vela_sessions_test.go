package plex

import (
	"context"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/braedonsaunders/ether/internal/sessions"
)

func TestVelaPlaybackInPlexStatusSessions(t *testing.T) {
	f := newFixture()
	t.Cleanup(func() { _ = f.srv.Close() })
	if rec := f.get(t, "/:/timeline?ratingKey="+alien.Key.String()+"&state=playing&time=9000"); rec.Code != 200 {
		t.Fatalf("Plex timeline: %d %s", rec.Code, rec.Body.String())
	}
	var offset int64 = 15_000
	client := frontend.ClientCaps{Protocol: "vela", ClientID: "vela:device", Platform: "tvOS", DeviceName: "Living Room", Version: "2.0", ClientIP: "192.0.2.10", Remote: true}
	movie := frontend.PlaySession{ID: "original-source", Key: fightClub.Key, Info: sampleInfo, UserID: ownerUser.ID, Client: client, ViewOffset: &offset}
	episode := frontend.PlaySession{ID: "episode-source", Key: bbE1.Key, Info: sampleInfo, UserID: friendUser.ID, Client: client, ViewerState: "paused"}
	live := frontend.PlaySession{
		ID: "actual-tune", UserID: friendUser.ID, Client: client, ViewerState: "paused", Liveness: core.SessionLivenessPlaying, ViewOffset: &offset, Info: sampleInfo, StartedAt: fixedNow,
		LiveChannel: &core.LiveChannel{ID: "news", Name: "News", Number: "1"}, Decision: frontend.DecisionRemux, DecisionVideoCopy: true, DecisionAudioCopy: true,
	}
	away := movie
	away.Liveness = frontend.SessionLivenessAway
	prepared := movie
	prepared.PreparedOnly = true
	input := live
	input.ClientID = "channel-input/news"
	entries := []frontend.VelaPlayback{
		{SessionID: "vela-movie", DeviceID: "device", Playback: &movie},
		{SessionID: "vela-episode", DeviceID: "device", Playback: &episode},
		{SessionID: "vela-live", DeviceID: "device", Playback: &live},
		{SessionID: "vela-live", DeviceID: "device", Playback: &live},
		{SessionID: "vela-away", DeviceID: "device", Playback: &away},
		{SessionID: "vela-prepared", DeviceID: "device", Playback: &prepared},
		{SessionID: "vela-input", DeviceID: "device", Playback: &input},
	}
	f.srv.bindHost(frontend.Host{VelaPlayback: func(ctx context.Context, _ *frontend.Viewer) []frontend.VelaPlayback {
		if !reqmemo.Active(ctx) {
			t.Error("Vela and Plex Live TV session reads need a shared request cache")
		}
		return entries
	}})
	readRows := func(token string) map[string]map[string]any {
		t.Helper()
		rec := f.get(t, "/status/sessions", "Accept", "application/json", "X-Plex-Token", token)
		if rec.Code != 200 {
			t.Fatalf("sessions: %d %s", rec.Code, rec.Body.String())
		}
		mc := decodeJSON(t, rec)
		rows, _ := mc["Metadata"].([]any)
		if mc["size"] != float64(len(rows)) {
			t.Fatalf("session count: %v", mc)
		}
		byKey := make(map[string]map[string]any, len(rows))
		for _, raw := range rows {
			row := raw.(map[string]any)
			key := row["sessionKey"].(string)
			if byKey[key] != nil {
				t.Fatalf("duplicate sessionKey %s: %v", key, rows)
			}
			byKey[key] = row
		}
		return byKey
	}
	owner := readRows(ownerToken)
	if len(owner) != 4 {
		t.Fatalf("owner sessions = %v", owner)
	}
	movieKey, episodeKey, liveKey := strconv.Itoa(velaSessionKey("vela-movie")), strconv.Itoa(velaSessionKey("vela-episode")), strconv.Itoa(velaSessionKey("vela-live"))
	movieRow, episodeRow, liveRow := owner[movieKey], owner[episodeKey], owner[liveKey]
	for _, row := range []map[string]any{movieRow, episodeRow, liveRow} {
		player, _ := row["Player"].(map[string]any)
		if player["product"] != "Vela" || player["machineIdentifier"] != "device" || player["title"] != "Living Room" || player["platform"] != "tvOS" || player["version"] != "2.0" {
			t.Fatalf("Vela player = %v", row)
		}
	}
	if movieRow["ratingKey"] != fightClub.Key.String() || movieRow["viewOffset"] != float64(offset) || movieRow["Session"].(map[string]any)["id"] != "vela-movie" {
		t.Fatalf("Vela movie = %v", movieRow)
	}
	if episodeRow["ratingKey"] != bbE1.Key.String() || episodeRow["Player"].(map[string]any)["state"] != "paused" {
		t.Fatalf("Vela episode = %v", episodeRow)
	}
	if liveRow["live"] != true || liveRow["ratingKey"] != live.ID || liveRow["key"] != "/livetv/sessions/actual-tune" || liveRow["viewOffset"] != float64(offset) || liveRow["Player"].(map[string]any)["state"] != "paused" || liveRow["Session"].(map[string]any)["id"] != "vela-live" || liveRow["TranscodeSession"].(map[string]any)["key"] != "/transcode/sessions/vela-live" {
		t.Fatalf("Vela live = %v", liveRow)
	}
	friend := readRows(friendToken)
	if len(friend) != 2 || friend[episodeKey] == nil || friend[liveKey] == nil {
		t.Fatalf("shared viewer sessions = %v", friend)
	}

	movie.ID = "replacement-source"
	live.ID = "replacement-tune"
	owner = readRows(ownerToken)
	if len(owner) != 4 || owner[movieKey] == nil || owner[liveKey]["ratingKey"] != live.ID {
		t.Fatalf("source replacement changed session identity: %v", owner)
	}
}

type observedVelaEvents struct {
	frontend.Subscriber
	scopes chan frontend.EventScope
}

func (o observedVelaEvents) Subscribe(ctx context.Context, scope frontend.EventScope) (<-chan frontend.Event, error) {
	ch, err := o.Subscriber.Subscribe(ctx, scope)
	o.scopes <- scope
	return ch, err
}

func TestVelaPlayingNotificationsOnPlexWebSocket(t *testing.T) {
	f := newFixture()
	t.Cleanup(func() { _ = f.srv.Close() })
	active := func(_ context.Context, id int64) (*frontend.Viewer, error) {
		if id == ownerUser.ID {
			return &ownerUser, nil
		}
		return &friendUser, nil
	}
	hub := clusterbus.NewHub()
	bus := sessions.NewEventBus(hub.Node("plex-node"), active)
	t.Cleanup(bus.Close)
	peer := sessions.NewEventBus(hub.Node("vela-node"), active)
	t.Cleanup(peer.Close)
	observed := observedVelaEvents{Subscriber: bus, scopes: make(chan frontend.EventScope, 2)}
	f.srv.bindHost(frontend.Host{Events: observed})
	server := httptest.NewServer(f.srv)
	t.Cleanup(server.Close)
	dial := func(token string, u frontend.Viewer) *websocket.Conn {
		t.Helper()
		url := "ws" + strings.TrimPrefix(server.URL, "http") + "/:/websockets/notifications?filters=playing&X-Plex-Token=" + token
		c, _, err := websocket.DefaultDialer.DialContext(t.Context(), url, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		select {
		case scope := <-observed.scopes:
			if scope.Viewer.ID != u.ID || scope.Owner != u.IsOwner || !scope.VelaPlaybackOnly {
				t.Fatalf("playing scope = %+v", scope)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Plex did not subscribe to Vela events")
		}
		return c
	}
	owner, friend := dial(ownerToken, ownerUser), dial(friendToken, friendUser)
	note := func(c *websocket.Conn, id, key, state, transcoding string, offset int64) {
		t.Helper()
		var env struct{ NotificationContainer model.NotificationContainer }
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		if err := c.ReadJSON(&env); err != nil {
			t.Fatal(err)
		}
		n := env.NotificationContainer
		if n.Type != "playing" || len(n.PlaySessionStateNotification) != 1 {
			t.Fatalf("notification = %+v", n)
		}
		p := n.PlaySessionStateNotification[0]
		if p.SessionKey != strconv.Itoa(velaSessionKey(id)) || p.Key != key || p.State != state || p.ClientIdentifier != "device" || p.ViewOffset != offset || p.TranscodeSession != transcoding {
			t.Fatalf("playing payload = %+v, want %s %s %s at %d", p, id, key, state, offset)
		}
	}
	movie := frontend.Session{ID: "vela-movie", Protocol: "vela", ViewerID: ownerUser.ID, Item: fightClub.Key, Device: frontend.Device{ID: "device"}}
	live := frontend.Session{ID: "vela-live", Protocol: "vela", ViewerID: friendUser.ID, Channel: "news", Device: frontend.Device{ID: "device"}, PlayMethod: "Transcode"}
	publish := func(kind string, session *frontend.Session, sourceID, state string) {
		t.Helper()
		e := frontend.Event{Type: kind, ViewerID: session.ViewerID, SessionID: session.ID, Session: session, PlaybackID: sourceID}
		if state != "" {
			e.Timeline = &frontend.Timeline{State: state, Position: time.Second}
		}
		publisher := bus
		if session.Channel != "" {
			publisher = peer
		}
		if err := publisher.Publish(t.Context(), e); err != nil {
			t.Fatal(err)
		}
	}
	publish("SessionStarted", &movie, "original-source", "")
	publish("SessionUpdated", &movie, "original-source", "playing")
	publish("SessionUpdated", &movie, "replacement-source", "stopped")
	publish("SessionStopped", &movie, "replacement-source", "")
	publish("SessionUpdated", &live, "actual-tune", "playing")
	publish("SessionUpdated", &live, "replacement-tune", "paused")
	publish("SessionStopped", &live, "replacement-tune", "")
	moviePath := "/library/metadata/" + fightClub.Key.String()
	note(owner, movie.ID, moviePath, "playing", "", 1000)
	note(owner, movie.ID, moviePath, "stopped", "", 0)
	for _, c := range []*websocket.Conn{owner, friend} {
		note(c, live.ID, "/livetv/sessions/actual-tune", "playing", "", 1000)
		note(c, live.ID, "/livetv/sessions/replacement-tune", "paused", "", 1000)
		note(c, live.ID, "/livetv/sessions/replacement-tune", "stopped", "", 0)
	}
}
