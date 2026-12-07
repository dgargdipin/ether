package plex

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// With a viewer chosen for local sign-in, a local request without a token is
// that viewer (Plex Web opens without app.plex.tv); a remote one, or one
// with no viewer chosen, still needs a token.
func TestLANSignInWithoutToken(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	get := func(ip string) int {
		req := httptest.NewRequest(http.MethodGet, "/library/sections", nil)
		req.RemoteAddr = ip + ":40000"
		req.Header.Set("Accept", "application/json")
		rec := httptest.NewRecorder()
		f.srv.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := get("192.168.1.50"); code != http.StatusUnauthorized {
		t.Fatalf("no viewer chosen: %d, want 401", code)
	}
	calls := 0
	f.srv.mutateHost(func(h *frontend.Host) {
		h.LANViewer = func(context.Context, *http.Request) (*core.Viewer, error) {
			calls++
			u := friendUser
			return &u, nil
		}
	})
	if code := get("192.168.1.50"); code != http.StatusOK {
		t.Fatalf("local request with a chosen viewer: %d, want 200", code)
	}
	if code := get("203.0.113.9"); code != http.StatusUnauthorized {
		t.Fatalf("remote request: %d, want 401", code)
	}
	if calls != 1 {
		t.Fatalf("LANViewer consulted %d times, want once (local only)", calls)
	}
	// A token still decides when one is sent, even a stale one.
	req := httptest.NewRequest(http.MethodGet, "/library/sections", nil)
	req.RemoteAddr = "192.168.1.50:40000"
	req.Header.Set("X-Plex-Token", "stale")
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("stale token on the LAN: %d, want 401", rec.Code)
	}
}

func TestPlexSettingsAcceptLANViewer(t *testing.T) {
	r := frontend.NewRegistry(func(frontend.Protocol) frontend.Host { return frontend.Host{} })
	if err := r.Register(Frontend{}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		settings frontend.Settings
		ok       bool
	}{
		{frontend.Settings{"port": 32400.0, "viewerId": 5.0}, true},
		{frontend.Settings{"viewerId": 0.0}, false},
		{frontend.Settings{"discovery": true}, false},
	} {
		if _, err := r.ValidateSettings("plex", tc.settings); (err == nil) != tc.ok {
			t.Errorf("%v: err %v, want ok=%v", tc.settings, err, tc.ok)
		}
	}
}

func TestLANSignInRejectsCredentialsAndOwner(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	viewer := friendUser
	f.srv.mutateHost(func(h *frontend.Host) {
		h.LANViewer = func(context.Context, *http.Request) (*core.Viewer, error) {
			return &viewer, nil
		}
	})
	for _, tc := range []struct{ name, query, header, value string }{
		{"malformed credentials", "?X-Plex-Token=%ZZ", "", ""},
		{"stale query", "?x-plex-token=stale", "", ""},
		{"empty query", "?X-Plex-Token", "", ""},
		{"duplicate query", "?X-Plex-Token=&X-Plex-Token=stale", "", ""},
		{"empty header", "", "X-Plex-Token", ""},
		{"whitespace header", "", "X-Plex-Token", "  "},
		{"authorization", "", "Authorization", "Bearer stale"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/library/sections"+tc.query, nil)
			req.RemoteAddr = "192.168.1.50:40000"
			if tc.header != "" {
				req.Header.Set(tc.header, tc.value)
			}
			rec := httptest.NewRecorder()
			f.srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("got %d, want 401", rec.Code)
			}
		})
	}
	viewer = ownerUser
	req := httptest.NewRequest(http.MethodGet, "/library/sections", nil)
	req.RemoteAddr = "192.168.1.50:40000"
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("owner fallback returned %d, want 401", rec.Code)
	}
}

func TestLANSignInPlaybackAppearsAsViewer(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	f.srv.mutateHost(func(h *frontend.Host) {
		h.LANViewer = func(context.Context, *http.Request) (*core.Viewer, error) {
			u := friendUser
			return &u, nil
		}
	})
	get := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = "192.168.1.50:40000"
		req.Header.Set("Accept", "application/json")
		req.Header.Set("X-Plex-Client-Identifier", "lan-tv")
		req.Header.Set("X-Plex-Session-Identifier", "lan-play")
		req.Header.Set("X-Plex-Device-Name", "Living Room TV")
		req.Header.Set("Range", "bytes=0-9")
		rec := httptest.NewRecorder()
		f.srv.ServeHTTP(rec, req)
		return rec
	}
	if rec := get("/video/:/transcode/universal/decision?path=/library/metadata/1000000000000550&hasMDE=1&directPlay=1&session=lan-play"); rec.Code != http.StatusOK {
		t.Fatalf("decision returned %d: %s", rec.Code, rec.Body)
	}
	if rec := get("/library/parts/1000000000000550/1/file.mkv"); rec.Code != http.StatusPartialContent {
		t.Fatalf("part returned %d: %s", rec.Code, rec.Body)
	}
	if rec := get("/:/timeline?ratingKey=1000000000000550&state=playing&time=60000&duration=8340000"); rec.Code != http.StatusOK {
		t.Fatalf("timeline returned %d: %s", rec.Code, rec.Body)
	}
	rec := f.getWarm(t, "/status/sessions", jsonAccept...)
	var sessions struct {
		MediaContainer struct {
			Metadata []struct {
				User struct{ Title string }
			}
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &sessions); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("session list returned %d: %s (%v)", rec.Code, rec.Body, err)
	}
	items := sessions.MediaContainer.Metadata
	if len(items) != 1 || items[0].User.Title != friendUser.Title {
		t.Fatalf("session list did not show the chosen viewer: %s", rec.Body)
	}
	entry, ok := f.srv.transcodes.get("lan-play")
	if !ok || !entry.localOnly || entry.streamToken != "" || f.srv.readCaps.token("lan-play") != "" {
		t.Fatal("LAN playback had portable media credentials")
	}
}
