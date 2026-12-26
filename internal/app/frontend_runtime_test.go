package app

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/plextv"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestPlexRegistryTogglePreservesHandler(t *testing.T) {
	a := setupTestApp(t, true)
	call := func(handler http.Handler, path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest("GET", path, nil)
		req.RemoteAddr = "127.0.0.1:12345"
		handler.ServeHTTP(w, req)
		return w
	}
	inst, ok := a.frontends.registry.Instance("plex")
	if !ok {
		t.Fatal("Plex not mounted")
	}
	direct := call(inst.Handler(), "/identity")
	mounted := call(a.Handler(), "/identity")
	if direct.Code != mounted.Code || !bytes.Equal(direct.Body.Bytes(), mounted.Body.Bytes()) {
		t.Fatalf("registry changed Plex response: direct=%d %q mounted=%d %q", direct.Code, direct.Body, mounted.Code, mounted.Body)
	}
	if err := a.frontends.control.Toggle(context.Background(), "plex", false); err != nil {
		t.Fatal(err)
	}
	if got := call(a.Handler(), "/identity"); got.Code != http.StatusNotFound {
		t.Fatal(got.Code)
	}
	// The owner API must still be routed. Health itself may report 503
	// when the storage probe misses its one-second deadline on a busy
	// runner, so check the route answered rather than the probe's verdict.
	if got := call(a.Handler(), "/ether/api/health"); got.Code == http.StatusNotFound || !strings.Contains(got.Body.String(), `"version"`) {
		t.Fatal("owner listener unavailable", got.Code, got.Body.String())
	}
	if err := a.frontends.control.Toggle(context.Background(), "plex", true); err != nil {
		t.Fatal(err)
	}
	restored := call(a.Handler(), "/identity")
	if restored.Code != direct.Code || !bytes.Equal(restored.Body.Bytes(), direct.Body.Bytes()) {
		t.Fatal("Plex response changed after remount")
	}
}

func TestSharedFrontendRemainsAvailableWhenPlexIsOff(t *testing.T) {
	a := setupTestApp(t, true)
	if err := a.frontends.registry.Register(sharedFrontend{"files", "/files"}); err != nil {
		t.Fatal(err)
	}
	if err := a.frontends.control.listeners.start(context.Background(), "files"); err != nil {
		t.Fatal(err)
	}
	if err := a.frontends.control.Toggle(context.Background(), "plex", false); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	a.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/files/one", nil))
	if w.Code != http.StatusOK || w.Body.String() != "files" {
		t.Fatal(w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	a.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/identity", nil))
	if w.Code != http.StatusNotFound {
		t.Fatal(w.Code)
	}
}

func TestSharedEmbyWebPaths(t *testing.T) {
	a := setupTestApp(t, true)
	if err := a.frontends.control.listeners.start(context.Background(), "emby"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path   string
		status int
	}{
		{"/emby/web/", http.StatusOK},
		{"/EmBy/Web/Index.HTML", http.StatusOK},
		{"/emby/web/manifest.json", http.StatusNotFound},
		{"/EMBY/Web/Strings/en-US.json", http.StatusNotFound},
	} {
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if w.Code != tc.status || !bytes.Contains(w.Body.Bytes(), []byte("Infuse")) {
			t.Errorf("%s: %d %q", tc.path, w.Code, w.Body.String())
		}
	}
}

func TestSharedFrontendRunsOnDualListenerTLS(t *testing.T) {
	a := setupTestApp(t, true)
	if err := a.frontends.registry.Register(sharedFrontend{"tls-fixture", "/stremio"}); err != nil {
		t.Fatal(err)
	}
	if err := a.frontends.control.listeners.start(context.Background(), "tls-fixture"); err != nil {
		t.Fatal(err)
	}
	fixture := httptest.NewTLSServer(http.NotFoundHandler())
	certs := fixture.TLS.Certificates
	client := fixture.Client()
	fixture.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dual := newDualListener(listener, func() *tls.Config { return &tls.Config{Certificates: certs, MinVersion: tls.VersionTLS12} })
	server := &http.Server{Handler: a.Handler()}
	done := make(chan error, 1)
	go func() { done <- server.Serve(dual) }()
	t.Cleanup(func() { _ = server.Close(); <-done })
	res, err := client.Get("https://" + listener.Addr().String() + "/stremio/test")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != http.StatusOK || string(body) != "tls-fixture" {
		t.Fatalf("TLS response: %d %q %v", res.StatusCode, body, err)
	}
}
func TestPlexFrontendStatusUsesMainListener(t *testing.T) {
	a := setupTestApp(t, true)
	a.frontends.mu.Lock()
	a.frontends.mainAddr = &net.TCPAddr{IP: net.ParseIP("192.0.2.8"), Port: 32450}
	a.frontends.mu.Unlock()
	list, err := a.frontends.control.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, item := range list {
		if item.Descriptor.ID == frontend.Protocol("plex") {
			found = true
			if !item.Enabled || len(item.Status.Addresses) != 1 || item.Status.Addresses[0] != "192.0.2.8:32450" || !item.Status.LiveStreamsKnown || !item.Status.Clients24hKnown {
				t.Fatal(item)
			}
		}
	}
	if !found {
		t.Fatal("Plex missing", list)
	}
}

func TestPlexFrontendSettingsUseExistingServerConfig(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := context.Background()
	if err := a.cfg.Update(func(c *config.Config) error {
		c.Server.FriendlyName = "Test Ether"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.frontends.control.PutSettings(ctx, "plex", frontend.Settings{"port": float64(32401), "serverName": "Other"}); err != nil {
		t.Fatal(err)
	}
	cfg := a.cfg.Get()
	if cfg.Server.Port != 32401 || cfg.Server.FriendlyName != "Test Ether" || cfg.FrontendPorts["plex"] != 0 {
		t.Fatal(cfg.Server, cfg.FrontendPorts)
	}
	settings, err := a.frontends.control.Settings(ctx, "plex")
	if err != nil || settings["port"] != float64(32401) || settings["serverName"] != nil {
		t.Fatal(settings, err)
	}
}

func TestPlexFrontendOwnerAPI(t *testing.T) {
	a := setupTestApp(t, true)
	if err := a.users.SetOwner(context.Background(), plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:12345"
		req.Header.Set("X-Plex-Token", "test-owner")
		if method != "GET" {
			req.Header.Set("X-Ether-Request", "1")
			req.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, req)
		return w
	}
	list := call("GET", "/ether/api/frontends", "")
	if list.Code != 200 || !strings.Contains(list.Body.String(), `"id":"plex"`) {
		t.Fatal(list.Code, list.Body)
	}
	toggled := call("PUT", "/ether/api/frontends/plex/enabled", `{"enabled":false}`)
	if toggled.Code != 200 {
		t.Fatal(toggled.Code, toggled.Body)
	}
	status := call("GET", "/ether/api/frontends/plex/status", "")
	if status.Code != 200 {
		t.Fatal(status.Code, status.Body)
	}
	if _, ok := a.frontends.registry.Instance("plex"); ok {
		t.Fatal("frontend still mounted")
	}
}

type fakePlexDiscovery struct {
	started, stopped int
	err              error
}

func (f *fakePlexDiscovery) Start(context.Context) error { f.started++; return f.err }
func (f *fakePlexDiscovery) Stop()                       { f.stopped++ }
func TestPlexDiscoveryTracksRuntimeToggle(t *testing.T) {
	a := setupTestApp(t, true)
	first, second := &fakePlexDiscovery{}, &fakePlexDiscovery{}
	a.frontends.discovery = first
	a.frontends.newDiscovery = func() plexDiscovery { return second }
	a.frontends.start(context.Background(), &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 32400})
	if first.started != 1 {
		t.Fatal(first)
	}
	if err := a.frontends.control.Toggle(context.Background(), "plex", false); err != nil || first.stopped != 1 {
		t.Fatal(err, first)
	}
	if err := a.frontends.control.Toggle(context.Background(), "plex", true); err != nil || second.started != 1 {
		t.Fatal(err, second)
	}
	a.frontends.stop()
	if second.stopped != 1 {
		t.Fatal(second)
	}
}
func TestPlexDiscoveryFailureDoesNotUnmount(t *testing.T) {
	a := setupTestApp(t, true)
	failed := &fakePlexDiscovery{err: errors.New("discovery failed")}
	a.frontends.discovery = failed
	a.frontends.start(context.Background(), &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 32400})
	list, err := a.frontends.control.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, item := range list {
		if item.Descriptor.ID == "plex" {
			found = true
			if len(item.Status.Warnings) != 1 {
				t.Fatal(item)
			}
		}
	}
	if !found {
		t.Fatal("Plex missing", list)
	}
	if _, ok := a.frontends.registry.Instance("plex"); !ok {
		t.Fatal("discovery failure unmounted Plex")
	}
	a.frontends.stop()
}

func TestPlexFreeSetupKeepsOwnerConsole(t *testing.T) {
	dir := t.TempDir()
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Update(func(c *config.Config) error {
		c.Frontends = map[string]config.Frontend{"jellyfin": {Enabled: true}}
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
	call := func(path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", path, nil)
		r.RemoteAddr = "127.0.0.1:12345"
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, r)
		return w
	}
	if got := call("/identity"); got.Code != http.StatusNotFound {
		t.Fatal(got.Code)
	}
	if got := call("/ether/api/bootstrap"); got.Code != http.StatusOK {
		t.Fatal(got.Code, got.Body)
	}
}

func TestStremioIsRegisteredForOwnerControls(t *testing.T) {
	a := setupTestApp(t, true)
	found := false
	for _, descriptor := range a.frontends.registry.Descriptors() {
		if descriptor.ID == "stremio" {
			found = true
		}
	}
	if !found {
		t.Fatal("Stremio missing from registry")
	}
	if err := a.frontends.control.listeners.start(context.Background(), "stremio"); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	a.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/stremio/invalid/manifest.json", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("invalid grant: %d", w.Code)
	}
}

func TestWebDAVIsRegisteredAndRequiresSurfaceGrant(t *testing.T) {
	a := setupTestApp(t, true)
	if a.cfg.Get().Frontends["webdav"].Enabled {
		t.Fatal("WebDAV must default to disabled")
	}
	found := false
	for _, descriptor := range a.frontends.registry.Descriptors() {
		if descriptor.ID == "webdav" {
			found = true
		}
	}
	if !found {
		t.Fatal("WebDAV missing from registry")
	}
	if err := a.frontends.control.listeners.start(context.Background(), "webdav"); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	a.Handler().ServeHTTP(w, httptest.NewRequest("PROPFIND", "/webdav/", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("missing grant: %d", w.Code)
	}
}

func TestDLNADefaultsOffAndRequiresSelectedViewer(t *testing.T) {
	a := setupTestApp(t, true)
	if a.cfg.Get().Frontends["dlna"].Enabled {
		t.Fatal("DLNA must default to disabled")
	}
	found := false
	for _, descriptor := range a.frontends.registry.Descriptors() {
		if descriptor.ID == "dlna" {
			found = true
		}
	}
	if !found {
		t.Fatal("DLNA missing from registry")
	}
	if err := a.frontends.control.listeners.start(context.Background(), "dlna"); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodGet, "/dlna/description.xml", nil)
	r.RemoteAddr = "192.168.1.4:1234"
	w := httptest.NewRecorder()
	a.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("unselected viewer: %d", w.Code)
	}
}

func TestM3UDefaultsOffAndRequiresSurfaceGrant(t *testing.T) {
	a := setupTestApp(t, true)
	if a.cfg.Get().Frontends["m3u"].Enabled {
		t.Fatal("M3U must default to disabled")
	}
	found := false
	for _, descriptor := range a.frontends.registry.Descriptors() {
		if descriptor.ID == "m3u" {
			found = true
		}
	}
	if !found {
		t.Fatal("M3U missing from registry")
	}
	if err := a.frontends.control.listeners.start(context.Background(), "m3u"); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	a.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/m3u/invalid/playlist.m3u", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("invalid grant: %d", w.Code)
	}
}

func TestFrontendStatusCountsStreamsByProtocol(t *testing.T) {
	counts := countFrontendStreams([]*core.PlaySession{{Client: core.ClientCaps{Protocol: "plex"}}, {Client: core.ClientCaps{}}, {Client: core.ClientCaps{Protocol: "stremio"}}, nil})
	if counts["plex"] != 2 || counts["stremio"] != 1 || counts["jellyfin"] != 0 {
		t.Fatalf("counts: %+v", counts)
	}
	a := setupTestApp(t, true)
	calls := 0
	a.frontends.control.streamCounts = func(context.Context) (map[frontend.Protocol]int, bool) { calls++; return counts, true }
	infos, err := a.frontends.control.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, info := range infos {
		if info.Descriptor.ID == "stremio" {
			found = true
			if !info.Status.LiveStreamsKnown || info.Status.LiveStreams != 1 {
				t.Fatalf("status: %+v", info.Status)
			}
		}
	}
	if !found || calls != 1 {
		t.Fatalf("found=%v calls=%d", found, calls)
	}
}

func TestXtreamDefaultsOffAndMountsWithNeutralExport(t *testing.T) {
	a := setupTestApp(t, true)
	if a.cfg.Get().Frontends["xtream"].Enabled {
		t.Fatal("must default off")
	}
	if err := a.frontends.control.listeners.start(context.Background(), "xtream"); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/xtream/player_api.php?username=invalid&password=invalid", nil)
	r.RemoteAddr = "192.0.2.8:1234"
	a.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("invalid grant: %d", w.Code)
	}
	exp, err := a.newSurfaceExperience("xtream")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := exp.(frontend.LibraryExporter); !ok {
		t.Fatal("real host missing bounded neutral export")
	}
}

func TestXtreamRootCompatibilityPaths(t *testing.T) {
	for _, path := range []string{
		"/player_api.php", "/xmltv.php", "/get.php",
		"/live/user/pass/1.ts", "/live/user/pass/1.m3u8",
		"/timeshift/user/pass/60/1700000000/1.m3u8", "/streaming/timeshift.php",
		"/sessions/lazy/token/live/index.m3u8", "/image/token",
	} {
		if !xtreamRootPath(path) {
			t.Errorf("%s was not routed to Xtream", path)
		}
	}
	for _, path := range []string{"/library/metadata/1", "/live/user/pass", "/timeshift/user/pass/60/1.m3u8"} {
		if xtreamRootPath(path) {
			t.Errorf("%s was incorrectly routed to Xtream", path)
		}
	}
}
