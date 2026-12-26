package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plextv"
)

// The Plex page saves the local sign-in viewer next to the main-listener
// port; explicitly clearing it turns local sign-in off.
func TestPlexLANViewerSetting(t *testing.T) {
	ctx := context.Background()
	a := setupTestAppOwner(t)
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	id, err := local.CreateViewer(ctx, "living-room", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	if err = a.users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	cur, err := a.frontends.control.Settings(ctx, "plex")
	if err != nil {
		t.Fatal(err)
	}
	port := cur["port"]
	if err := a.frontends.control.PutSettings(ctx, "plex", frontend.Settings{"port": port, "viewerId": float64(id)}); err != nil {
		t.Fatal(err)
	}
	got, err := a.frontends.control.Settings(ctx, "plex")
	if err != nil || got["viewerId"] != float64(id) || got["port"] != port {
		t.Fatalf("settings after save: %v %v", got, err)
	}
	lan := httptest.NewRequest("GET", "/library/sections", nil)
	lan.RemoteAddr = "192.168.1.20:5000"
	lan.Host = "192.168.1.2:32400"
	if v, err := a.plexLANViewer(ctx, lan, got); err != nil || v == nil || v.ID != id {
		t.Fatalf("local request: %v %v", v, err)
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = a.frontends.control.PutSettings(ctx, "plex", frontend.Settings{"viewerId": float64(owner.ID)}); err == nil {
		t.Fatal("owner accepted by settings")
	}
	if v, err := a.plexLANViewer(ctx, lan, frontend.Settings{"viewerId": float64(owner.ID)}); err == nil || v != nil {
		t.Fatal("owner accepted from effective configuration")
	}
	if err := a.frontends.control.PutSettings(ctx, "plex", frontend.Settings{"port": port}); err != nil {
		t.Fatal(err)
	}
	if got, _ := a.frontends.control.Settings(ctx, "plex"); got["viewerId"] != float64(id) {
		t.Fatalf("port-only save changed the selected viewer: %v", got)
	}
	if err := a.frontends.control.PutSettings(ctx, "plex", frontend.Settings{"viewerId": nil}); err != nil {
		t.Fatal(err)
	}
	if got, _ := a.frontends.control.Settings(ctx, "plex"); got["viewerId"] != nil {
		t.Fatalf("viewer kept after clearing: %v", got)
	}
	if err := a.frontends.control.PutSettings(ctx, "plex", frontend.Settings{"port": port, "discovery": true}); err == nil {
		t.Fatal("unknown Plex setting accepted")
	}
}

// With ETHER_PORT set, the port is not the console's to change, but the
// local sign-in viewer still saves.
func TestPlexLANViewerSavesUnderEtherPort(t *testing.T) {
	ctx := context.Background()
	t.Setenv("ETHER_PORT", "32400")
	a := setupTestApp(t, true)
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	id, err := local.CreateViewer(ctx, "living-room", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	port := float64(32400)
	if err := a.frontends.control.PutSettings(ctx, "plex", frontend.Settings{"port": port, "viewerId": float64(id)}); err != nil {
		t.Fatalf("unchanged port with ETHER_PORT: %v", err)
	}
	if got, _ := a.frontends.control.Settings(ctx, "plex"); got["viewerId"] != float64(id) {
		t.Fatalf("viewer not saved: %v", got)
	}
	if err := a.frontends.control.PutSettings(ctx, "plex", frontend.Settings{"port": port + 1}); err == nil {
		t.Fatal("port change accepted under ETHER_PORT")
	}
}

func TestPlexLANViewerDirectIngress(t *testing.T) {
	a := setupTestAppConfigured(t, true, Options{}, func(c *config.Config) {
		c.Server.TrustedProxyCIDRs = []string{"192.168.1.30/32"}
		c.Plex.CustomURLs = []string{"https://192.168.1.4:443"}
		c.Plex.PublicHost = "192.168.1.5"
	})
	for _, tc := range []struct {
		name, peer, host, header string
		want                     bool
	}{
		{"direct LAN", "192.168.1.20", "192.168.1.2:32400", "", true},
		{"local plex.direct", "192.168.1.20", "192-168-1-2.hash.plex.direct", "", true},
		{"WAN", "203.0.113.7", "192.168.1.2", "", false},
		{"loopback proxy", "127.0.0.1", "192.168.1.2", "", false},
		{"trusted proxy without headers", "192.168.1.30", "192.168.1.2", "", false},
		{"trusted proxy with LAN client", "192.168.1.30", "192.168.1.2", "X-Forwarded-For", false},
		{"untrusted proxy", "192.168.1.20", "192.168.1.2", "Forwarded", false},
		{"forwarded proto only", "192.168.1.20", "192.168.1.2", "X-Forwarded-Proto", false},
		{"CDN proxy", "192.168.1.20", "192.168.1.2", "CF-Connecting-IP", false},
		{"foreign browser origin", "192.168.1.20", "192.168.1.2", "Origin", false},
		{"relay", "192.168.1.20", "192.168.1.2", "X-Plex-Relay", false},
		{"delivery hop", "192.168.1.20", "192.168.1.2", "X-Ether-Delivery-Hop", false},
		{"public DNS", "192.168.1.20", "plex.example.com", "", false},
		{"WAN plex.direct", "192.168.1.20", "8-8-8-8.hash.plex.direct", "", false},
		{"published custom URL", "192.168.1.20", "192.168.1.4:443", "", false},
		{"published public host", "192.168.1.20", "192.168.1.5", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/library/sections", nil)
			r.RemoteAddr = tc.peer + ":5000"
			r.Host = tc.host
			if tc.header != "" {
				r.Header.Set(tc.header, "192.168.1.21")
			}
			if got := a.directPlexLAN(r); got != tc.want {
				t.Fatalf("directPlexLAN = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestPlexLANViewerEnvironmentLock(t *testing.T) {
	t.Setenv(config.PlexLANViewerEnv, strconv.Itoa(42))
	a := setupTestApp(t, true)
	ctx := context.Background()
	if got := a.cfg.EnvironmentLocks()["plex.lanViewerId"]; got != config.PlexLANViewerEnv {
		t.Fatalf("lock = %q", got)
	}
	control := a.frontends.control
	if err := control.PutSettings(ctx, "plex", frontend.Settings{"viewerId": float64(43)}); err == nil {
		t.Fatal("changed the environment-locked viewer")
	}
	if err := control.PutSettings(ctx, "plex", frontend.Settings{}); err != nil {
		t.Fatal(err)
	}
	settings, err := control.Settings(ctx, "plex")
	if err != nil || settings["viewerId"] != float64(42) {
		t.Fatalf("effective viewer after an unrelated save: %v, %v", settings, err)
	}
}

func TestPlexLANViewerActivityAndOwnerControl(t *testing.T) {
	ctx := context.Background()
	file := filepath.Join(t.TempDir(), "Big.Buck.Bunny.2008.720p.mp4")
	if err := os.WriteFile(file, []byte(strings.Repeat("Big Buck Bunny ", 500)), 0o644); err != nil {
		t.Fatal(err)
	}
	a := setupTestAppWith(t, true, Options{Spike: true, SpikeFiles: []string{file}})
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	id, err := local.CreateViewer(ctx, "living-room", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Host = "192.168.1.2:32400"
		req.RemoteAddr = "192.168.1.20:5000"
		req.Header.Set("Accept", "application/json")
		req.Header.Set("X-Plex-Client-Identifier", "lan-tv")
		req.Header.Set("X-Plex-Product", "Plex Web")
		req.Header.Set("X-Plex-Session-Identifier", "lan-play")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Ether-Request", "1")
		req.Header.Set("Range", "bytes=0-31")
		rec := httptest.NewRecorder()
		a.Handler().ServeHTTP(rec, req)
		return rec
	}
	if rec := call("GET", "/library/sections", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("default Plex access returned %d: %s", rec.Code, rec.Body)
	}
	settings := fmt.Sprintf(`{"viewerId":%d}`, id)
	if rec := doAdminAPI(t, a, http.MethodPut, "/api/frontends/plex/settings", settings); rec.Code != http.StatusOK {
		t.Fatalf("owner save returned %d: %s", rec.Code, rec.Body)
	}
	if rec := call("PUT", "/ether/api/frontends/plex/settings", `{"viewerId":null}`); rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
		t.Fatalf("tokenless settings write returned %d: %s", rec.Code, rec.Body)
	}
	rec := call("GET", "/library/sections/1/all", "")
	var listing struct {
		MediaContainer struct {
			Metadata []struct {
				Media []struct {
					Part []struct{ Key string }
				}
			}
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listing); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("LAN library returned %d: %s (%v)", rec.Code, rec.Body, err)
	}
	items := listing.MediaContainer.Metadata
	if len(items) == 0 || len(items[0].Media) == 0 || len(items[0].Media[0].Part) == 0 {
		t.Fatalf("missing LAN media: %s", rec.Body)
	}
	if rec := call("GET", items[0].Media[0].Part[0].Key, ""); rec.Code != http.StatusPartialContent {
		t.Fatalf("LAN playback returned %d: %s", rec.Code, rec.Body)
	}
	for _, session := range (ownerPlayback{Playback: a.playback, app: a}).Sessions(context.Background()) {
		if session.ClientID == "lan-tv" && session.UserID == id {
			return
		}
	}
	t.Fatal("Activity did not show the tokenless Plex session as the chosen viewer")
}
