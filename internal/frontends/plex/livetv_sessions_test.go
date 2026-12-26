package plex

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// liveTune tunes the fixture channel as a Plex for Apple TV player and
// returns the session id and its playback path.
func liveTune(t *testing.T, f *fixture, channelID string, headers map[string]string) (string, string) {
	t.Helper()
	tune := f.request(t, "POST", "/livetv/dvrs/1/channels/"+channelID+"/tune", headers)
	if tune.Code != 200 {
		t.Fatalf("tune: %d %s", tune.Code, tune.Body.String())
	}
	sub := decodeJSON(t, tune)["MediaSubscription"].([]any)[0].(map[string]any)
	video := sub["MediaGrabOperation"].([]any)[0].(map[string]any)["Metadata"].(map[string]any)
	path := video["key"].(string)
	return strings.TrimPrefix(path, "/livetv/sessions/"), path
}

func playingNotifications(sub *subscriber, wait time.Duration) []map[string]any {
	var out []map[string]any
	deadline := time.After(wait)
	for {
		select {
		case msg := <-sub.ch:
			if msg.typ != "playing" {
				continue
			}
			var nc struct {
				NotificationContainer struct {
					PlaySessionStateNotification []map[string]any
				}
			}
			if json.Unmarshal(msg.data, &nc) == nil {
				out = append(out, nc.NotificationContainer.PlaySessionStateNotification...)
			}
		case <-deadline:
			return out
		}
	}
}

// Live TV viewers are Plex sessions like PMS lists them: in
// /status/sessions with live="1", in playing notifications on tune,
// timeline and stop, and ended by /status/sessions/terminate (#1754).
func TestLiveTVSessionsInStatusSessions(t *testing.T) {
	tc := &liveProbeTranscoder{fakeTranscoder: newFakeTranscoder(core.Decision{}), info: sampleInfo}
	f, service, channel := liveFixture(t, tc)
	sub, _ := f.srv.notifier.subscribe(nil, &ownerUser)
	headers := map[string]string{"Accept": "application/json", "X-Plex-Product": "Plex for Apple TV", "X-Plex-Platform": "tvOS", "X-Plex-Version": "2026.20.0", "X-Plex-Device-Name": "Living Room"}
	id, path := liveTune(t, f, channel.ID, headers)
	if start := f.request(t, "GET", "/video/:/transcode/universal/start.m3u8?path="+url.QueryEscape(path), headers); start.Code != 200 {
		t.Fatalf("start: %d %s", start.Code, start.Body.String())
	}
	if rec := f.request(t, "GET", "/:/timeline?key="+url.QueryEscape(path)+"&ratingKey="+id+"&state=playing&time=5000", headers); rec.Code != 200 {
		t.Fatalf("timeline: %d", rec.Code)
	}
	key := strconv.Itoa(liveSessionKey(id))
	got := playingNotifications(sub, 300*time.Millisecond)
	states := []string{}
	for _, n := range got {
		if n["sessionKey"] != key || n["key"] != path || n["clientIdentifier"] != "client-1" {
			t.Fatalf("live notification identity: %v", n)
		}
		states = append(states, n["state"].(string))
	}
	if strings.Join(states, ",") != "buffering,playing" {
		t.Fatalf("tune and timeline notifications = %v", states)
	}

	mc := decodeJSON(t, f.get(t, "/status/sessions", "Accept", "application/json"))
	rows, _ := mc["Metadata"].([]any)
	if len(rows) != 1 {
		t.Fatalf("live session missing from /status/sessions: %v", mc)
	}
	row := rows[0].(map[string]any)
	player := row["Player"].(map[string]any)
	if row["live"] != true || row["sessionKey"] != key || row["key"] != path || row["viewOffset"] != float64(5000) ||
		row["User"].(map[string]any)["id"] != "1" || player["state"] != "playing" || player["product"] != "Plex for Apple TV" ||
		player["title"] != "Living Room" || row["Session"].(map[string]any)["id"] != id {
		t.Fatalf("live session row: %v", row)
	}
	media := row["Media"].([]any)[0].(map[string]any)
	if media["channelIdentifier"] != channel.ID || row["TranscodeSession"] == nil {
		t.Fatalf("live session channel/transcode: %v", row)
	}
	// Another viewer sees only their own streams.
	if friend := decodeJSON(t, f.get(t, "/status/sessions", "Accept", "application/json", "X-Plex-Token", friendToken)); friend["Metadata"] != nil {
		t.Fatalf("viewer saw the owner's live stream: %v", friend)
	}

	if rec := f.get(t, "/status/sessions/terminate?sessionId="+id+"&reason=Bedtime"); rec.Code != 200 {
		t.Fatalf("terminate: %d", rec.Code)
	}
	if len(service.Sessions(t.Context(), &ownerUser)) != 0 {
		t.Fatal("terminate left the live stream running")
	}
	if got := playingNotifications(sub, 300*time.Millisecond); len(got) != 1 || got[0]["state"] != "stopped" || got[0]["sessionKey"] != key {
		t.Fatalf("terminate notification = %v", got)
	}
	timeline := f.request(t, "GET", "/:/timeline?key="+url.QueryEscape(path)+"&ratingKey="+id+"&state=playing&time=9000", headers)
	if !strings.Contains(timeline.Body.String(), "Bedtime") || !strings.Contains(timeline.Body.String(), "2006") {
		t.Fatalf("terminated player not told why: %d %s", timeline.Code, timeline.Body.String())
	}
	if mc := decodeJSON(t, f.get(t, "/status/sessions", "Accept", "application/json")); mc["Metadata"] != nil {
		t.Fatalf("ended live stream still listed: %v", mc)
	}

	// A player's own stop sends stopped.
	id, path = liveTune(t, f, channel.ID, headers)
	playingNotifications(sub, 100*time.Millisecond)
	f.request(t, "GET", "/:/timeline?key="+url.QueryEscape(path)+"&ratingKey="+id+"&state=stopped&time=1000", headers)
	if got := playingNotifications(sub, 300*time.Millisecond); len(got) != 1 || got[0]["state"] != "stopped" {
		t.Fatalf("stop notification = %v", got)
	}
}

func TestGoldenLiveSessions(t *testing.T) {
	tc := &liveProbeTranscoder{fakeTranscoder: newFakeTranscoder(core.Decision{}), info: sampleInfo}
	f, _, channel := liveFixture(t, tc)
	headers := map[string]string{"X-Plex-Product": "Plex for Apple TV", "X-Plex-Platform": "tvOS", "X-Plex-Version": "2026.20.0", "X-Plex-Device": "Apple TV", "X-Plex-Device-Name": "Living Room", "Accept": "application/json"}
	id, path := liveTune(t, f, channel.ID, headers)
	f.request(t, "GET", "/:/timeline?key="+url.QueryEscape(path)+"&ratingKey="+id+"&state=playing&time=5000", headers)
	rec := f.getWarm(t, "/status/sessions")
	// The session id is random; its sessionKey follows from it.
	body := strings.ReplaceAll(rec.Body.String(), id, "LIVE-SESSION")
	body = strings.ReplaceAll(body, channel.ID, "CHANNEL")
	body = strings.ReplaceAll(body, `sessionKey="`+strconv.Itoa(liveSessionKey(id))+`"`, `sessionKey="LIVE-KEY"`)
	// Media, part and stream ids hash the session id.
	body = regexp.MustCompile(` id="\d+"`).ReplaceAllString(body, ` id="ID"`)
	out := httptest.NewRecorder()
	out.Header().Set("Content-Type", rec.Header().Get("Content-Type"))
	out.WriteHeader(http.StatusOK)
	out.WriteString(body)
	checkGolden(t, "status_sessions_live", out)
}
