package plex

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestDecisionHEADPreservesDeliveryBinding(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	f.trans.decision = core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true, Container: "mkv"}
	const root = "/video/:/transcode/universal/"
	query := "?path=/library/metadata/" + fightClub.Key.String() + "&session=encoder-head&hasMDE=1&directPlay=0&protocol=hls"
	headers := map[string]string{"X-Plex-Session-Identifier": "viewer-head"}
	head := f.request(t, http.MethodHead, root+"decision"+query, headers)
	if head.Code != http.StatusOK || head.Body.Len() != 0 {
		t.Fatalf("HEAD status=%d body=%q", head.Code, head.Body.String())
	}
	if _, ok := f.srv.transcodes.get("encoder-head"); ok {
		t.Fatal("HEAD published a transcode binding")
	}
	decision := f.request(t, http.MethodGet, root+"decision"+query, headers)
	if decision.Code != http.StatusOK {
		t.Fatalf("GET decision status=%d body=%q", decision.Code, decision.Body.String())
	}
	before, ok := f.srv.transcodes.get("encoder-head")
	if !ok {
		t.Fatal("GET decision did not bind the chosen source")
	}
	head = f.request(t, http.MethodHead, root+"decision"+query, headers)
	after, ok := f.srv.transcodes.get("encoder-head")
	if head.Code != http.StatusOK || !ok || after.playID != before.playID {
		t.Fatal("HEAD replaced the GET decision's source binding")
	}
	start := f.request(t, http.MethodGet, root+"start.m3u8"+query, headers)
	if start.Code != http.StatusOK || start.Body.Len() == 0 {
		t.Fatalf("start status=%d body=%q", start.Code, start.Body.String())
	}
}

func TestTimelineBandwidthDecisionLifecycle(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	f.playback.info.BitrateKbps = 485
	f.trans.decision = core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true, Container: "mkv", BitrateKbps: 1234}
	headers := []string{"Accept", "application/json", "X-Plex-Product", "Plex for iOS", "X-Plex-Platform", "iOS", "X-Plex-Session-Identifier", "viewer-a"}
	timeline := func(key core.RatingKey, state string, h []string) map[string]any {
		t.Helper()
		r := f.get(t, fmt.Sprintf("/:/timeline?ratingKey=%s&state=%s&time=10000&duration=8340000", key, state), h...)
		if r.Code != 200 {
			t.Fatalf("timeline%d %s", r.Code, r.Body.String())
		}
		return decodeJSON(t, r)
	}
	requireAbsent := func(mc map[string]any) {
		t.Helper()
		if mc["Bandwidths"] != nil || mc["size"] != float64(transcodeBlockCount(mc)) {
			t.Fatalf("unexpected bandwidth %v", mc)
		}
	}
	requirePresent := func(mc map[string]any) {
		t.Helper()
		if mc["size"] != float64(1+transcodeBlockCount(mc)) {
			t.Fatalf("size%v", mc)
		}
		blocks, ok := mc["Bandwidths"].([]any)
		if !ok || len(blocks) != 1 {
			t.Fatalf("blocks%v", mc)
		}
		bw := blocks[0].(map[string]any)["Bandwidth"].([]any)[0].(map[string]any)
		if bw["time"] != float64(0) || bw["bandwidth"] != float64(509) || bw["resolution"] != "1080p" {
			t.Fatalf("bandwidth %v", bw)
		}
	}
	requireAbsent(timeline(fightClub.Key, "playing", headers))
	arm := func() {
		r := f.get(t, "/video/:/transcode/universal/decision?path=/library/metadata/"+fightClub.Key.String()+"&session=encoder-a&hasMDE=1&directPlay=0&protocol=hls", headers...)
		if r.Code != 200 {
			t.Fatalf("decision%d %s", r.Code, r.Body.String())
		}
	}
	arm()
	requirePresent(timeline(fightClub.Key, "playing", headers))
	start := f.get(t, "/video/:/transcode/universal/start.m3u8?path=/library/metadata/"+fightClub.Key.String()+"&session=encoder-a&hasMDE=1&directPlay=0&protocol=hls", headers...)
	if start.Code != 200 {
		t.Fatalf("start%d %s", start.Code, start.Body.String())
	}
	converting := timeline(fightClub.Key, "playing", headers)
	requirePresent(converting)
	if transcodeBlockCount(converting) != 1 {
		t.Fatalf("missing started conversion %v", converting)
	}
	ts := converting["TranscodeSession"].([]any)[0].(map[string]any)
	if ts["key"] != "/transcode/sessions/encoder-a" || ts["protocol"] != "hls" {
		t.Fatalf("conversion identity %v", ts)
	}

	other := append([]string(nil), headers...)
	other[len(other)-1] = "viewer-b"
	requireAbsent(timeline(fightClub.Key, "playing", other))
	requireAbsent(timeline(alien.Key, "stopped", headers))
	requirePresent(timeline(fightClub.Key, "paused", headers))
	for _, product := range []string{"Plex for Windows", "Plex for Windows Phone"} {
		h := append([]string(nil), headers...)
		h[3] = product
		requireAbsent(timeline(fightClub.Key, "playing", h))
		response := f.get(t, "/status/sessions", jsonAccept...)
		listed := decodeJSON(t, response)["Metadata"].([]any)
		matched := false
		for _, row := range listed {
			md := row.(map[string]any)
			session, ok := md["Session"].(map[string]any)
			if ok && session["id"] == "viewer-a" {
				matched = true
				if session["bandwidth"] != float64(509) {
					t.Fatalf("Windows session budget%v", session)
				}
			}
		}
		if !matched {
			t.Fatal("Windows session lost its public Session block")
		}
	}
	requirePresent(timeline(fightClub.Key, "stopped", headers))
	requireAbsent(timeline(fightClub.Key, "playing", headers))
	arm()
	requirePresent(timeline(fightClub.Key, "playing", headers))
}

func TestTimelineStopDisarmsAcrossNodesAndRetainsSessionLatch(t *testing.T) {
	a, b, _ := twoServers(t)
	pr := &Request{User: &ownerUser, ClientID: "player", SessionID: "public-session"}
	a.srv.armDecision(pr, fightClub.Key)
	b.srv.armDecision(pr, fightClub.Key)
	a.srv.disarmDecision(pr, alien.Key)
	if !b.srv.decisionArmed(pr, fightClub.Key) {
		t.Fatal("another item stopped this arm")
	}
	a.srv.disarmDecision(pr, fightClub.Key)
	if b.srv.decisionArmed(pr, fightClub.Key) {
		t.Fatal("stale memory allowed an item stopped on another node")
	}
	if !b.srv.decisionArmed(pr, 0) {
		t.Fatal("stop erased the session's decision-seen latch")
	}
	b.srv.refreshDecisionArms(b.srv.now())
	if a.srv.decisionArmed(pr, fightClub.Key) {
		t.Fatal("janitor resurrected stopped item")
	}
	b.srv.armDecision(pr, fightClub.Key)
	if !a.srv.decisionArmed(pr, fightClub.Key) {
		t.Fatal("fresh decision did not rearm shared item")
	}
}

func TestDecisionPeerStopBeforeStart(t *testing.T) {
	for _, tc := range []struct {
		protocol, start, body string
		stoppedStatus         int
	}{
		{protocol: "hls", start: "start.m3u8", body: "#EXTM3U", stoppedStatus: http.StatusOK},
		{protocol: "dash", start: "start.mpd", body: "<MPD", stoppedStatus: http.StatusBadRequest},
		{protocol: "http", start: "start", body: "mkv-", stoppedStatus: http.StatusBadRequest},
	} {
		t.Run(tc.protocol, func(t *testing.T) {
			decision := core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true, Container: "mkv"}
			a, b, _ := twoServers(t, func(d *testServerDeps) {
				if tc.protocol == "dash" {
					d.Transcoder = &dashTranscoder{fakeTranscoder: newFakeTranscoder(decision), dash: map[string]*fakeDASH{}}
				}
			})
			a.playback.sessionIDPrefix = "decision-node-"
			b.playback.sessionIDPrefix = "start-node-"
			for _, f := range []*fixture{a, b} {
				f.trans.decision = decision
			}
			const root = "/video/:/transcode/universal/"
			query := "?path=/library/metadata/" + fightClub.Key.String() + "&hasMDE=1&directPlay=0&directStream=1&protocol=" + tc.protocol + "&session="
			headers := []string{"X-Plex-Session-Identifier", "public-player", "X-Plex-Client-Identifier", "peer-test"}
			start := func(f *fixture, generation string) *httptest.ResponseRecorder {
				// Send only the start, including when the chaos fixture hook
				// would otherwise issue a new decision first.
				r := httptest.NewRequest(http.MethodGet, root+tc.start+query+generation, nil)
				r.RemoteAddr = "192.168.1.50:51000"
				r.Header.Set("X-Plex-Token", ownerToken)
				for i := 0; i < len(headers); i += 2 {
					r.Header.Set(headers[i], headers[i+1])
				}
				w := httptest.NewRecorder()
				f.srv.ServeHTTP(w, r)
				return w
			}
			player := decisionOwner(&Request{User: &ownerUser, ClientID: "peer-test", SessionID: "public-player"})
			player.Generation = "old-encoder"
			stop := func(f *fixture, generation string) {
				t.Helper()
				r := f.get(t, "/:/timeline?ratingKey="+fightClub.Key.String()+"&state=stopped&session="+generation, headers...)
				if r.Code != http.StatusOK {
					t.Fatalf("timeline stop: %d %s", r.Code, r.Body.String())
				}
			}
			assertFenced := func(f *fixture) {
				t.Helper()
				r := start(f, player.Generation)
				if r.Code != tc.stoppedStatus || tc.protocol == "hls" && !strings.Contains(r.Body.String(), "#EXT-X-ENDLIST") {
					t.Fatalf("stale start: %d %s", r.Code, r.Body.String())
				}
				if _, ok := f.srv.plexHLSSession(player.Generation); ok {
					t.Fatal("stale start opened an encoder")
				}
			}

			if r := a.get(t, root+"decision"+query+player.Generation, headers...); r.Code != http.StatusOK {
				t.Fatalf("decision: %d %s", r.Code, r.Body.String())
			}
			if !b.srv.decisionArms.Armed(player, fightClub.Key) {
				t.Fatal("peer could not authorize the decision before start")
			}
			stop(b, player.Generation)
			if !a.srv.decisionArms.Stopped(t.Context(), player, fightClub.Key) {
				t.Fatal("decision node missed the peer's stop before start")
			}
			assertFenced(a)
			assertFenced(b)

			const fresh = "new-encoder"
			if r := a.get(t, root+"decision"+query+fresh, headers...); r.Code != http.StatusOK {
				t.Fatalf("replacement decision: %d %s", r.Code, r.Body.String())
			}
			stop(b, player.Generation)
			assertFenced(b)
			r := start(b, fresh)
			if r.Code != http.StatusOK || !strings.Contains(r.Body.String(), tc.body) || strings.Contains(r.Body.String(), "#EXT-X-ENDLIST") {
				t.Fatalf("replacement start on peer: %d %s", r.Code, r.Body.String())
			}
		})
	}
}

func transcodeBlockCount(mc map[string]any) int {
	v, _ := mc["TranscodeSession"].([]any)
	return len(v)
}
