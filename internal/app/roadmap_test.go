package app

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/plextv"
)

func TestRoadmapOwnerAPIsAreWiredAndPrivate(t *testing.T) {
	dir := t.TempDir()
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err = cfg.Update(func(c *config.Config) error {
		c.SetupComplete = true
		c.Transcode.FFmpegPath = "/not-installed/ffmpeg"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	a, err := New(context.Background(), Options{DataDir: dir, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	const ownerToken = "roadmap-owner"
	if err := a.users.SetOwner(t.Context(), plextv.Account{ID: 42, Username: "owner"}, ownerToken); err != nil {
		t.Fatal(err)
	}
	paths := []string{"/stats/summary", "/notifications/", "/livetv/channels", "/adoption/backups/", "/stream-preferences/0", "/safety/policies/1", "/discovery/settings", "/discovery/overlays/settings", "/discovery/ratings/settings", "/subtitle-sync/", "/playback/policy", "/status", "/releases/profiles", "/releases/pins", "/releases/blocklist", "/releases/history", "/cluster/"}
	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			r := httptest.NewRequest("GET", "http://localhost/ether/api"+path, nil)
			r.RemoteAddr = "127.0.0.1:1024"
			r.Header.Set("X-Plex-Token", ownerToken)
			w := httptest.NewRecorder()
			a.handler.ServeHTTP(w, r)
			if w.Code != 200 {
				t.Errorf("status %d: %s", w.Code, w.Body.String())
			}
			r = httptest.NewRequest("GET", "http://ether.example/ether/api"+path, nil)
			r.RemoteAddr = "192.0.2.10:1024"
			w = httptest.NewRecorder()
			a.handler.ServeHTTP(w, r)
			if w.Code != 401 && w.Code != 403 {
				t.Errorf("unauthenticated status %d", w.Code)
			}
		})
	}
	t.Run("passthrough IPTV status and owner termination", func(t *testing.T) {
		// A live provider lists media: a Direct tune returns once its
		// owned playlist has a first segment.
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, ".ts") {
				io.WriteString(w, "segment")
				return
			}
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nseg.ts\n")
		}))
		defer upstream.Close()
		// Admission rechecks active membership in the account database.
		if _, err := a.db.ExecContext(context.Background(), `INSERT INTO auth_users(id,plex_id,username,active,stream_limit,created_at,updated_at) VALUES(2,1,'fixture-viewer',1,1,0,0)`); err != nil {
			t.Fatal(err)
		}
		channel, err := a.livetv.SaveChannel(context.Background(), livetv.Channel{ID: "fixture-channel", Number: "1", Name: "Fixture channel", Kind: "iptv", StreamURL: upstream.URL + "/live.m3u8", Rating: "PG", Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		viewer := &core.User{ID: 2, Username: "fixture-viewer", StreamLimit: 1}
		info, err := a.livetv.Tune(context.Background(), viewer, channel.ID, core.ClientCaps{ClientID: "fixture-client", Platform: "Fixture"})
		if err != nil {
			t.Fatal(err)
		}
		activity := ownerPlayback{Playback: a.playback, app: a}
		reservation, ok := activity.Session(context.Background(), info.ID)
		if !ok || !core.SessionCountsForLimit(reservation) || reservation.BytesServed != 0 || len(activity.activeSessions(context.Background())) != 0 {
			t.Fatalf("unplayed live tune should hold a slot without showing as playing: %+v", reservation)
		}
		segRec := httptest.NewRecorder()
		a.livetv.ServeRelaySegment(segRec, httptest.NewRequest("GET", "/", nil), info.ID, 0, viewer)
		if segRec.Code != http.StatusOK {
			t.Fatalf("segment status=%d body=%q", segRec.Code, segRec.Body.String())
		}
		sessions := activity.activeSessions(context.Background())
		if len(sessions) != 1 || sessions[0].ID != info.ID || sessions[0].Username != "fixture-viewer" {
			t.Fatalf("viewing status=%+v", sessions)
		}
		r := httptest.NewRequest("POST", "http://localhost/ether/api/stats/sessions/"+info.ID+"/stop", strings.NewReader("{}"))
		r.RemoteAddr = "127.0.0.1:1024"
		r.Header.Set("X-Plex-Token", ownerToken)
		r.Header.Set("X-Ether-Request", "1")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		a.handler.ServeHTTP(w, r)
		if w.Code != 200 || len(a.livetv.ViewingSessions()) != 0 {
			t.Fatalf("stop=%d %s", w.Code, w.Body.String())
		}
	})

}
