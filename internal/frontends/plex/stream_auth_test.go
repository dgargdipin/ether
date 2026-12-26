package plex

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

type mediaViewerTestPolicy struct {
	forwardedPolicy
	fresh  *frontend.User
	err    error
	viewer int64
	remote bool
}

func (p *mediaViewerTestPolicy) ConfirmPlayback(_ context.Context, u *frontend.User, remote bool, _ time.Time) (*frontend.User, error) {
	p.viewer, p.remote = u.ID, remote
	return p.fresh, p.err
}

func TestPlexMediaCapabilitiesConfirmViewer(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	ip := netip.MustParseAddr("192.0.2.11")
	now := f.srv.now()
	saved := &transcodeEntry{
		id: "media-viewer", userID: friendUser.ID, clientID: "client-1", started: true,
		updatedAt: now, manifestIP: ip, manifestAt: now,
	}
	f.srv.transcodes.put(saved)
	readToken := f.srv.mintReadCapability(saved.id, saved.clientID, saved.userID)
	segment := "/video/:/transcode/universal/session/media-viewer/base/init.mp4"

	for _, tc := range []struct {
		name, method, url string
		authenticate      func(*http.Request, *Request) bool
	}{
		{"stream grant", http.MethodGet, streamGrantURL(segment, saved.streamToken), f.srv.authenticateStreamGrant},
		{"session read", http.MethodHead, readCapURL(segment, readToken), f.srv.authenticateSessionRead},
		{"manifest refetch", http.MethodGet, "/video/:/transcode/universal/start.mpd?session=media-viewer", func(r *http.Request, pr *Request) bool {
			_, ok := f.srv.authenticateManifestRefetch(r, pr)
			return ok
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fresh := friendUser
			fresh.MaxContentRating = "PG"
			policy := &mediaViewerTestPolicy{fresh: &fresh}
			f.srv.setTestPolicy(policy)
			r := httptest.NewRequest(tc.method, tc.url, nil)
			pr := &Request{ClientID: saved.clientID, RemoteIP: ip, Remote: true}
			if !tc.authenticate(r, pr) || pr.User != &fresh || !pr.Capability || policy.viewer != saved.userID || !policy.remote {
				t.Fatalf("authentication did not attach the confirmed viewer or pass the request network to policy")
			}

			policy.fresh, policy.err = nil, frontend.ErrUnauthorized
			pr.User, pr.Capability = nil, false
			if tc.authenticate(r, pr) || pr.User != nil || pr.Capability {
				t.Fatal("policy denial attached an authenticated viewer")
			}

			policy.err = frontend.ErrPolicyUnconfirmed
			if !tc.authenticate(r, pr) || pr.User == nil || pr.User.ID != saved.userID || !pr.Capability {
				t.Fatal("unconfirmed policy did not use the compatibility check")
			}
			policy.denyWAN = true
			pr.User, pr.Capability = nil, false
			if tc.authenticate(r, pr) || pr.User != nil || pr.Capability {
				t.Fatal("compatibility check ignored the remote restriction")
			}
		})
	}
}

func TestPlexOwnerOnlyRequiresDirectOwner(t *testing.T) {
	var s Server
	delegated := ownerUser
	delegated.Delegated = true
	for _, tc := range []struct {
		name string
		user *frontend.User
		want int
	}{
		{"owner", &ownerUser, http.StatusNoContent},
		{"delegated owner", &delegated, http.StatusForbidden},
		{"viewer", &friendUser, http.StatusForbidden},
		{"missing viewer", nil, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r = r.WithContext(withRequest(r.Context(), &Request{User: tc.user}))
			w := httptest.NewRecorder()
			s.ownerOnly(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			})(w, r)
			if w.Code != tc.want {
				t.Fatalf("status = %d, want %d", w.Code, tc.want)
			}
		})
	}
}

func TestStreamGrantIsolation(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	f.trans.decision = core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true, Container: "fmp4"}
	startPath := "/video/:/transcode/universal/start.m3u8?path=%2Flibrary%2Fmetadata%2F1000000000000550&session=private-stream"
	f.get(t, decisionPath(startPath))
	start := f.get(t, startPath)
	if start.Code != 200 {
		t.Fatal(start.Code, start.Body.String())
	}
	e, _ := f.srv.transcodes.get("private-stream")
	if e.streamToken == "" || !strings.Contains(start.Body.String(), e.streamToken) {
		t.Fatal("master missing grant")
	}
	path := "/video/:/transcode/universal/session/private-stream/base/init.mp4"
	for _, tc := range []struct {
		path, token string
		want        int
	}{
		{path, "", 401}, {streamGrantURL(path, "wrong"), "", 401},
		{streamGrantURL(path, e.streamToken), "", 200}, {path, ownerToken, 200},
		{streamGrantURL(path, e.streamToken), friendToken, 403},
	} {
		rec := f.request(t, http.MethodGet, tc.path, map[string]string{"X-Plex-Token": tc.token})
		if rec.Code != tc.want {
			t.Errorf("credential %q: %d want %d", tc.token, rec.Code, tc.want)
		}
	}
	// A viewer cannot replace another viewer's client-chosen session ID.
	f.get(t, decisionPath(startPath), "X-Plex-Token", friendToken)
	before := f.playback.prepared
	rec := f.get(t, startPath, "X-Plex-Token", friendToken)
	if rec.Code != 403 || f.playback.prepared != before {
		t.Fatalf("session collision: %d prepares=%d", rec.Code, f.playback.prepared-before)
	}
	_ = f.get(t, "/video/:/transcode/universal/stop?session=private-stream", "X-Plex-Token", friendToken)
	if _, ok := f.trans.Session(e.id); !ok {
		t.Fatal("viewer stopped someone else's stream")
	}
	// A grant stops working immediately when its viewer is no longer active.
	a := f.srv.testAuth()
	for tok, u := range a.users {
		if u.ID == e.userID {
			delete(a.users, tok)
		}
	}
	rec = f.request(t, http.MethodGet, streamGrantURL(path, e.streamToken), map[string]string{"X-Plex-Token": ""})
	if rec.Code != 401 {
		t.Fatalf("revoked grant: %d", rec.Code)
	}
}

func encodedSessionDecision(id string) string {
	return "/video%2F:%2Ftranscode%2Funiversal%2Fsession%2F" + id + "%2Fx/:/transcode/universal/decision?path=%2Flibrary%2Fmetadata%2F1000000000000550"
}

func TestEncodedSlashCapabilityCannotReachDecision(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	f.trans.decision = core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true, Container: "fmp4"}
	f.get(t, decisionPath("/video/:/transcode/universal/start.m3u8?path=%2Flibrary%2Fmetadata%2F1000000000000550&session=path-escape"))
	start := f.get(t, "/video/:/transcode/universal/start.m3u8?path=%2Flibrary%2Fmetadata%2F1000000000000550&session=path-escape")
	if start.Code != 200 {
		t.Fatal(start.Code, start.Body.String())
	}
	e, _ := f.srv.transcodes.get("path-escape")
	encoded := encodedSessionDecision("path-escape")
	probe := httptest.NewRequest(http.MethodGet, encoded, nil)
	if probe.URL.RawPath == "" && !strings.Contains(probe.URL.EscapedPath(), "%") {
		t.Fatal("encoded probe lost RawPath; the request no longer reproduces the escape")
	}
	if transcodeSessionID(probe.URL.Path) != "path-escape" {
		t.Fatalf("decoded path session %q", transcodeSessionID(probe.URL.Path))
	}

	for _, tc := range []struct{ name, target string }{
		{"stream grant", streamGrantURL(encoded, e.streamToken)},
		{"session id", encoded},
		{"read capability", readCapURL(encoded, f.srv.readCaps.token("path-escape"))},
	} {
		before := f.playback.prepared
		rec := f.request(t, http.MethodGet, tc.target, map[string]string{"X-Plex-Token": ""})
		if rec.Code < 400 || rec.Code > 404 {
			t.Fatalf("%s: %d %s", tc.name, rec.Code, rec.Body.String())
		}
		if f.playback.prepared != before {
			t.Fatalf("%s: decision handler ran", tc.name)
		}
	}

	decision := "/video/:/transcode/universal/decision?path=%2Flibrary%2Fmetadata%2F1000000000000550&session=path-escape"
	before := f.playback.prepared
	rec := f.request(t, http.MethodGet, streamGrantURL(decision, e.streamToken), map[string]string{"X-Plex-Token": ""})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("grant on decision: %d %s", rec.Code, rec.Body.String())
	}
	if f.playback.prepared != before {
		t.Fatal("grant on decision reached the handler")
	}

	path := "/video/:/transcode/universal/session/path-escape/base/init.mp4"
	if rec := f.request(t, http.MethodGet, streamGrantURL(path, e.streamToken), map[string]string{"X-Plex-Token": ""}); rec.Code != 200 {
		t.Fatalf("unencoded grant: %d", rec.Code)
	}
	if rec := f.get(t, path); rec.Code != 200 {
		t.Fatalf("unencoded token: %d", rec.Code)
	}
}

func TestSessionReadAuth(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	f.trans.decision = core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true, Container: "fmp4"}
	f.get(t, decisionPath("/video/:/transcode/universal/start.m3u8?path=%2Flibrary%2Fmetadata%2F1000000000000550&session=live-session"))
	start := f.get(t, "/video/:/transcode/universal/start.m3u8?path=%2Flibrary%2Fmetadata%2F1000000000000550&session=live-session")
	if start.Code != 200 {
		t.Fatal(start.Code, start.Body.String())
	}
	token := f.srv.readCaps.token("live-session")
	if token == "" || !strings.Contains(start.Body.String(), token) {
		t.Fatal("master missing minted read capability")
	}
	path := "/video/:/transcode/universal/session/live-session/base/init.mp4"
	granted := readCapURL(path, token)
	for _, p := range []string{
		granted,
		readCapURL("/video/:/transcode/universal/session/live-session/base/index.m3u8", token),
		readCapURL("/video/:/transcode/universal/session/live-session/base/00000.ts", token),
	} {
		if rec := f.request(t, http.MethodGet, p, map[string]string{"X-Plex-Token": ""}); rec.Code != 200 {
			t.Fatalf("minted read cap %s: %d", p, rec.Code)
		}
	}
	if rec := f.request(t, http.MethodGet, path, map[string]string{"X-Plex-Token": ""}); rec.Code != 401 {
		t.Fatalf("path session id alone: %d", rec.Code)
	}
	f.srv.transcodes.put(&transcodeEntry{id: "dash-session", userID: ownerUser.ID, clientID: "client-1", started: true})
	dashTok := f.srv.mintReadCapability("dash-session", "client-1", ownerUser.ID)
	if rec := f.request(t, http.MethodGet, readCapURL("/video/:/transcode/universal/session/dash-session/0/header", dashTok), map[string]string{"X-Plex-Token": ""}); rec.Code == http.StatusUnauthorized || rec.Code == http.StatusForbidden {
		t.Fatalf("dash read cap: %d", rec.Code)
	}
	if rec := f.request(t, http.MethodGet, granted, map[string]string{"X-Plex-Token": "expired-token"}); rec.Code != 200 {
		t.Fatalf("stale token + read cap: %d", rec.Code)
	}
	e, _ := f.srv.transcodes.get("live-session")
	if rec := f.request(t, http.MethodGet, streamGrantURL(path, e.streamToken), map[string]string{"X-Plex-Token": "expired-token"}); rec.Code != 200 {
		t.Fatalf("stale token + grant: %d", rec.Code)
	}
	if rec := f.request(t, http.MethodGet, readCapURL("/video/:/transcode/universal/session/not-a-session/base/init.mp4", token), map[string]string{"X-Plex-Token": ""}); rec.Code == 200 {
		t.Fatal("read cap authorized a different session")
	}
	if rec := f.request(t, http.MethodGet, granted, map[string]string{"X-Plex-Token": "", "X-Plex-Client-Identifier": "other-device"}); rec.Code == 200 {
		t.Fatal("cross-device read cap was accepted")
	}
	if rec := f.request(t, http.MethodGet, granted, map[string]string{"X-Plex-Token": "", "X-Plex-Client-Identifier": ""}); rec.Code == 200 {
		t.Fatal("headerless read cap was accepted")
	}
	for _, p := range []string{
		"/video/:/transcode/universal/start.m3u8?path=%2Flibrary%2Fmetadata%2F1000000000000550&session=live-session",
		"/video/:/transcode/universal/start.mpd?path=%2Flibrary%2Fmetadata%2F1000000000000550&session=live-session",
		"/video/:/transcode/universal/start?path=%2Flibrary%2Fmetadata%2F1000000000000550&session=live-session&protocol=http",
		"/video/:/transcode/universal/ping?session=live-session",
		"/video/:/transcode/universal/stop?session=live-session",
	} {
		if rec := f.request(t, http.MethodGet, readCapURL(p, token), map[string]string{"X-Plex-Token": ""}); rec.Code == 200 {
			t.Fatalf("%s: read cap authorized a non-segment route", p)
		}
	}
	if rec := f.get(t, "/video/:/transcode/universal/stop?session=live-session"); rec.Code != 200 {
		t.Fatalf("stop: %d", rec.Code)
	}
	if rec := f.request(t, http.MethodGet, granted, map[string]string{"X-Plex-Token": ""}); rec.Code == 200 {
		t.Fatal("revoked read cap was accepted")
	}
}

func TestRokuSessionRetryRestoresMediaCapabilities(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	f.trans.decision = core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264", AudioCopy: true, Container: "mpegts"}
	headers := map[string]string{
		"X-Plex-Product": "Plex for Roku", "X-Plex-Platform": "Roku",
		"X-Plex-Client-Identifier": "roku-retry", "X-Plex-Session-Identifier": "roku-playback",
	}
	startPath := "/video/:/transcode/universal/start.m3u8?path=%2Flibrary%2Fmetadata%2F1000000000000550&session=roku-retry-session&subtitleStreamID=-1"
	f.request(t, http.MethodGet, decisionPath(startPath), headers)
	start := f.request(t, http.MethodGet, startPath, headers)
	if start.Code != http.StatusOK {
		t.Fatal(start.Code, start.Body.String())
	}
	entry, _ := f.srv.transcodes.get("roku-retry-session")
	readToken := f.srv.readCaps.token(entry.id)
	segment := "/video/:/transcode/universal/session/roku-retry-session/base/00000.ts"
	oldGrant := streamGrantURL(segment, entry.streamToken)
	oldRead := readCapURL(segment, readToken)
	if rec := f.request(t, http.MethodGet, oldGrant, map[string]string{"X-Plex-Token": ""}); rec.Code != http.StatusOK {
		t.Fatalf("initial grant: %d", rec.Code)
	}
	if rec := f.request(t, http.MethodGet, "/video/:/transcode/universal/stop?session=roku-retry-session", headers); rec.Code != http.StatusOK {
		t.Fatalf("stop: %d", rec.Code)
	}
	if rec := f.request(t, http.MethodGet, oldGrant, map[string]string{"X-Plex-Token": ""}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("stopped grant remained live: %d", rec.Code)
	}

	f.request(t, http.MethodGet, decisionPath(startPath), headers)
	if rec := f.request(t, http.MethodGet, startPath, headers); rec.Code != http.StatusOK {
		t.Fatalf("restart: %d %s", rec.Code, rec.Body.String())
	}
	if rec := f.request(t, http.MethodGet, oldGrant, map[string]string{"X-Plex-Token": ""}); rec.Code != http.StatusOK {
		t.Fatalf("pre-retry segment grant after restart: %d", rec.Code)
	}
	readHeaders := map[string]string{"X-Plex-Token": "", "X-Plex-Client-Identifier": "roku-retry"}
	if rec := f.request(t, http.MethodGet, oldRead, readHeaders); rec.Code != http.StatusOK {
		t.Fatalf("pre-retry read capability after restart: %d", rec.Code)
	}
}

func TestExpireRevokesReadCapability(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	f.trans.decision = core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true, Container: "fmp4"}
	f.get(t, decisionPath("/video/:/transcode/universal/start.m3u8?path=%2Flibrary%2Fmetadata%2F1000000000000550&session=expire-session"))
	start := f.get(t, "/video/:/transcode/universal/start.m3u8?path=%2Flibrary%2Fmetadata%2F1000000000000550&session=expire-session")
	if start.Code != 200 {
		t.Fatal(start.Code, start.Body.String())
	}
	token := f.srv.readCaps.token("expire-session")
	if token == "" {
		t.Fatal("missing read capability")
	}
	f.srv.expireTranscodes(f.srv.now().Add(3*time.Hour), 2*time.Hour)
	if _, ok := f.srv.readCaps.lookup(token); ok {
		t.Fatal("expired binding left a live read cap")
	}
	path := readCapURL("/video/:/transcode/universal/session/expire-session/base/init.mp4", token)
	if rec := f.request(t, http.MethodGet, path, map[string]string{"X-Plex-Token": ""}); rec.Code == 200 {
		t.Fatal("expired read cap was accepted")
	}
}

func TestSessionReadRejectsReclaimedBinding(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	f.trans.decision = core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true, Container: "fmp4"}
	f.get(t, decisionPath("/video/:/transcode/universal/start.m3u8?path=%2Flibrary%2Fmetadata%2F1000000000000550&session=reclaim-session"))
	start := f.get(t, "/video/:/transcode/universal/start.m3u8?path=%2Flibrary%2Fmetadata%2F1000000000000550&session=reclaim-session")
	if start.Code != 200 {
		t.Fatal(start.Code, start.Body.String())
	}
	token := f.srv.readCaps.token("reclaim-session")
	f.srv.transcodes.remove("reclaim-session")
	f.srv.transcodes.put(&transcodeEntry{id: "reclaim-session", userID: friendUser.ID, clientID: "client-1", started: true})
	path := readCapURL("/video/:/transcode/universal/session/reclaim-session/base/init.mp4", token)
	if rec := f.request(t, http.MethodGet, path, map[string]string{"X-Plex-Token": ""}); rec.Code == 200 {
		t.Fatal("stale read cap authorized a reclaimed session")
	}
}

func TestPrivateNotifications(t *testing.T) {
	n := newNotifier()
	defer n.close()
	alice, _ := n.subscribe(nil, &core.User{ID: 2})
	bob, _ := n.subscribe(nil, &core.User{ID: 3})
	owner, _ := n.subscribe(nil, &core.User{ID: 1, IsOwner: true})
	n.publish(model.NotificationContainer{Type: "playing", Size: 1}, 2)
	for _, sub := range []*subscriber{alice, owner} {
		select {
		case <-sub.ch:
		default:
			t.Fatal("intended viewer missed notification")
		}
	}
	select {
	case <-bob.ch:
		t.Fatal("viewer received another viewer's activity")
	default:
	}
}

func TestManifestGrantIncludesInitAndSegments(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	f.srv.transcodes.put(&transcodeEntry{id: "x", userID: 1, clientID: "c"})
	for _, tc := range []struct{ ct, body string }{
		{"application/vnd.apple.mpegurl", "#EXTM3U\n#EXT-X-MAP:URI=\"init.mp4\"\n0.m4s\n"},
		{"application/dash+xml", `<SegmentTemplate initialization="session/x/$RepresentationID$/header" media="session/x/$RepresentationID$/$Number$.m4s"/>`},
	} {
		rec := httptest.NewRecorder()
		f.srv.serveStreamManifest(rec, httptest.NewRequest("GET", "/", nil), "x", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", tc.ct)
			w.Write([]byte(tc.body))
		})
		if strings.Count(rec.Body.String(), streamGrantParam+"=") != 2 {
			t.Fatalf("unprotected media URL: %s", rec.Body.String())
		}
	}

}

// An escaped session path segment must not let a viewer's own binding
// authorize a different (unescaped) transcode session.
func TestTranscodeSessionPathEscapingCannotCrossSessions(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	f.trans.decision = core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true, Container: "mpegts"}
	// The owner's running stream.
	f.get(t, "/video/:/transcode/universal/decision?path=%2Flibrary%2Fmetadata%2F1000000000000550&session=a2Fb")
	if rec := f.get(t, "/video/:/transcode/universal/start.m3u8?path=%2Flibrary%2Fmetadata%2F1000000000000550&session=a2Fb"); rec.Code != 200 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	// The friend's own binding "a".
	f.srv.transcodes.put(&transcodeEntry{id: "a", userID: friendUser.ID, clientID: "client-1", started: true})
	for _, path := range []string{
		"/video/:/transcode/universal/session/a%2Fb/base/index.m3u8",
		"/video/:/transcode/universal/session/a%2Fb/base/00000.ts",
		"/video/:/transcode/universal/session/a%2Fb/0/header",
		"/video/:/transcode/universal/session/a%2Fb/0/1.m4s",
	} {
		rec := f.get(t, path, "X-Plex-Token", friendToken)
		if rec.Code == 200 {
			t.Errorf("%s: friend reached the owner's session: %s", path, rec.Body.String())
		}
	}
}
