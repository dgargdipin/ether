package admin_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/admins"
	"github.com/braedonsaunders/ether/internal/auditlog"
	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/diagnostics"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/store"
)

type frontendsFake struct {
	enabled  bool
	settings frontend.Settings
}

func (f *frontendsFake) List(context.Context) ([]admin.FrontendInfo, error) {
	return []admin.FrontendInfo{{Descriptor: frontend.Descriptor{ID: "plex"}, Enabled: f.enabled}}, nil
}
func (f *frontendsFake) Settings(context.Context, frontend.Protocol) (frontend.Settings, error) {
	return f.settings, nil
}
func (f *frontendsFake) PutSettings(_ context.Context, _ frontend.Protocol, s frontend.Settings) error {
	f.settings = s
	return nil
}
func (f *frontendsFake) Toggle(_ context.Context, _ frontend.Protocol, b bool) error {
	f.enabled = b
	return nil
}
func TestFrontendAPI(t *testing.T) {
	store := newStore(t, func(c *config.Config) { seededConfig(c); c.SetupComplete = true })
	f := &frontendsFake{}
	h := admin.NewHandler(admin.Deps{Config: store, IsOwnerToken: storedOwner(store), Frontends: f})
	unauth := serve(h, req("GET", "/ether/api/frontends", ""))
	if unauth.Code != http.StatusUnauthorized {
		t.Fatal(unauth.Code)
	}
	call := func(method, path, body string) *http.Request {
		r := req(method, path, body)
		r.Header.Set("X-Plex-Token", ownerToken)
		return r
	}
	w := serve(h, call("PUT", "/ether/api/frontends/plex/enabled", `{"enabled":true}`))
	if w.Code != 200 || !f.enabled {
		t.Fatal(w.Code, w.Body.String())
	}
	w = serve(h, call("PUT", "/ether/api/frontends/plex/settings", `{"port":8096}`))
	if w.Code != 200 || f.settings["port"] != float64(8096) {
		t.Fatal(w.Code, w.Body.String())
	}
	w = serve(h, call("GET", "/ether/api/frontends/plex/status", ""))
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	w = serve(h, call("GET", "/ether/api/frontends/missing/status", ""))
	if w.Code != 404 {
		t.Fatal(w.Code)
	}
	w = serve(h, call("GET", "/ether/api/frontends", ""))
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	w = serve(h, call("PUT", "/ether/api/frontends/plex/enabled", `{}`))
	if w.Code != 400 {
		t.Fatal(w.Code)
	}
}

func TestFrontendListIncludesPublishedPortalURL(t *testing.T) {
	fetchPortal := func(t *testing.T, mut func(*config.Config)) string {
		t.Helper()
		store := newStore(t, func(c *config.Config) {
			seededConfig(c)
			c.SetupComplete = true
			mut(c)
		})
		h := admin.NewHandler(admin.Deps{Config: store, IsOwnerToken: storedOwner(store), Frontends: &frontendsFake{enabled: true}})
		r := req("GET", "/ether/api/frontends", "")
		r.Header.Set("X-Plex-Token", ownerToken)
		w := serve(h, r)
		if w.Code != http.StatusOK {
			t.Fatalf("GET /frontends: %d %s", w.Code, w.Body.String())
		}
		var list []admin.FrontendInfo
		if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || len(list) == 0 {
			t.Fatalf("unmarshal: err=%v len=%d body=%s", err, len(list), w.Body.String())
		}
		return list[0].PortalURL
	}

	if got := fetchPortal(t, func(c *config.Config) {
		c.Plex.CustomURLs = []string{"https://watch.example.com/"}
	}); got != "https://watch.example.com/ether/me" {
		t.Fatalf("CustomURLs portalUrl = %q", got)
	}
	if got := fetchPortal(t, func(c *config.Config) {
		c.Plex.PublicHost = "media.example.com"
	}); got != "https://media.example.com/ether/me" {
		t.Fatalf("PublicHost portalUrl = %q", got)
	}
	if got := fetchPortal(t, func(c *config.Config) {
		c.Plex.CustomURLs = []string{"https://watch.example.com"}
		c.Server.ConsolePort = 8099
		c.Server.DisableConsoleOnMainPort = true
	}); got != "" {
		t.Fatalf("DisableConsoleOnMainPort portalUrl = %q, want empty", got)
	}
	if got := fetchPortal(t, func(*config.Config) {}); got != "" {
		t.Fatalf("unconfigured portalUrl = %q, want empty", got)
	}
}

func TestFrontendHealth(t *testing.T) {
	store := newStore(t, func(c *config.Config) { seededConfig(c); c.SetupComplete = true })
	f := &healthFrontends{}
	h := admin.NewHandler(admin.Deps{Config: store, IsOwnerToken: storedOwner(store), Frontends: f})
	for _, protocol := range []string{"plex", "jellyfin", "emby", "silo", "stremio", "webdav", "m3u", "dlna"} {
		path := "/ether/api/frontends/" + protocol + "/health"
		if w := serve(h, req("GET", path, "")); w.Code != 401 {
			t.Fatal(w.Code)
		}
		for _, state := range []struct {
			enabled, mounted bool
			failure          string
			want             int
		}{{false, false, "", 503}, {true, false, "", 503}, {true, true, "", 200}, {true, true, "bind failed", 503}} {
			f.enabled, f.mounted, f.failure = state.enabled, state.mounted, state.failure
			r := req("GET", path, "")
			r.Header.Set("X-Plex-Token", ownerToken)
			if w := serve(h, r); w.Code != state.want {
				t.Fatal(protocol, state, w.Code, w.Body.String())
			}
		}
	}
	r := req("GET", "/ether/api/frontends/missing/health", "")
	r.Header.Set("X-Plex-Token", ownerToken)
	if w := serve(h, r); w.Code != 404 {
		t.Fatal(w.Code)
	}
}

type healthFrontends struct {
	frontendsFake
	mounted bool
	failure string
}

func (f *healthFrontends) List(context.Context) ([]admin.FrontendInfo, error) {
	var out []admin.FrontendInfo
	for _, id := range []frontend.Protocol{"plex", "jellyfin", "emby", "silo", "stremio", "webdav", "m3u", "dlna"} {
		out = append(out, admin.FrontendInfo{Descriptor: frontend.Descriptor{ID: id}, Enabled: f.enabled, Status: frontend.Status{Mounted: f.mounted, Error: f.failure}})
	}
	return out, nil
}

func TestFrontendAPIKeysConsoleCreateListRevokeAndPrivacy(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	users, err := auth.New(ctx, db, auth.Options{})
	if err != nil {
		t.Fatal(err)
	}
	local, err := identity.NewLocal(db)
	if err != nil {
		t.Fatal(err)
	}
	ownerID, err := local.CreateOwner(ctx, "owner", "owner-password-1234")
	if err != nil {
		t.Fatal(err)
	}
	adminMemberID, err := local.CreateViewer(ctx, "sam", "member-password-1234")
	if err != nil {
		t.Fatal(err)
	}
	if err := users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	fixedNow := time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)
	grants, err := identity.NewGrants(db, users, time.Hour, func() time.Time { return fixedNow })
	if err != nil {
		t.Fatal(err)
	}
	apiKeys, err := identity.NewAPIKeys(db, users, func() time.Time { return fixedNow })
	if err != nil {
		t.Fatal(err)
	}
	adminsStore := admins.NewStore(db)
	fullRole, err := adminsStore.SaveRole(ctx, admins.Role{Name: "Co-admin", FullAccess: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := adminsStore.SetMember(ctx, adminMemberID, fullRole.ID); err != nil {
		t.Fatal(err)
	}
	auditStore := auditlog.NewStore(db)
	t.Cleanup(auditStore.Close)

	ownerGrant, err := grants.Issue(ctx, ownerID, nil, "owner", core.Device{})
	if err != nil {
		t.Fatal(err)
	}
	memberGrant, err := grants.Issue(ctx, adminMemberID, nil, admins.Surface, core.Device{})
	if err != nil {
		t.Fatal(err)
	}
	viewerGrant, err := grants.Issue(ctx, adminMemberID, nil, "viewer-portal", core.Device{})
	if err != nil {
		t.Fatal(err)
	}

	var logBuf bytes.Buffer
	logRing := admin.NewLogBuffer(200)
	logger := slog.New(admin.TeeHandler(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}), logRing))
	debuggate.Set(func(context.Context) bool { return true })
	t.Cleanup(func() { debuggate.Set(nil) })

	rec := diagnostics.New(diagnostics.Deps{})
	rec.Observe(diagnostics.Event{Kind: diagnostics.KindDevice, DeviceKey: "tv", DeviceName: "Living Room"})
	capture, err := rec.Start(ownerGrant, diagnostics.StartIn{DeviceID: rec.Devices()[0].ID})
	if err != nil {
		t.Fatal(err)
	}

	cfgStore := newStore(t, func(c *config.Config) {
		seededConfig(c)
		c.SetupComplete = true
	})
	h := admin.NewHandler(admin.Deps{
		Config:          cfgStore,
		Logger:          logger,
		Logs:            logRing,
		IdentityGrants:  grants,
		Admins:          adminsStore,
		AuditLog:        auditStore,
		Support:         rec,
		FrontendAPIKeys: apiKeys,
		ActiveViewer:    users.ActiveUser,
	})

	callAs := func(token, method, path, body string, csrf bool) *http.Request {
		r := req(method, path, body)
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		if !csrf {
			r.Header.Del("X-Ether-Request")
		}
		return r
	}

	// Auth and CSRF checks: unauthenticated -> 401, missing CSRF -> 403, viewer -> 401, full-access delegated admin -> 403.
	if w := serve(h, callAs("", "POST", "/ether/api/frontends/jellyfin/api-keys", `{"appName":"Radarr"}`, true)); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauth create: got %d, want 401", w.Code)
	}
	if w := serve(h, callAs(ownerGrant, "POST", "/ether/api/frontends/jellyfin/api-keys", `{"appName":"Radarr"}`, false)); w.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF create: got %d, want 403", w.Code)
	}
	if w := serve(h, callAs(viewerGrant, "POST", "/ether/api/frontends/jellyfin/api-keys", `{"appName":"Radarr"}`, true)); w.Code != http.StatusUnauthorized {
		t.Fatalf("viewer create: got %d, want 401", w.Code)
	}
	if w := serve(h, callAs(memberGrant, "POST", "/ether/api/frontends/jellyfin/api-keys", `{"appName":"Radarr"}`, true)); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "admins_forbidden") {
		t.Fatalf("delegated admin create: got %d, want 403 admins_forbidden (%s)", w.Code, w.Body.String())
	}
	if w := serve(h, callAs(ownerGrant, "POST", "/ether/api/frontends/plex/api-keys", `{"appName":"Radarr"}`, true)); w.Code != http.StatusNotFound {
		t.Fatalf("unsupported surface create: got %d, want 404", w.Code)
	}

	// Owner creates a named key -> 201 with one-time secret.
	wCreate := serve(h, callAs(ownerGrant, "POST", "/ether/api/frontends/jellyfin/api-keys", `{"appName":"  Radarr  "}`, true))
	if wCreate.Code != http.StatusCreated {
		t.Fatalf("POST /api/frontends/jellyfin/api-keys: %d %s", wCreate.Code, wCreate.Body.String())
	}
	var created struct {
		ID        int64     `json:"id"`
		AppName   string    `json:"appName"`
		CreatedAt time.Time `json:"createdAt"`
		Secret    string    `json:"secret"`
	}
	if err := json.Unmarshal(wCreate.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created: %v %s", err, wCreate.Body.String())
	}
	if created.ID <= 0 || created.AppName != "Radarr" || !core.IsAPIKeyCredential(created.Secret) {
		t.Fatalf("unexpected created response: %+v", created)
	}

	// Optional appName: empty body defaults cleanly and mints through the same store.
	wDefault := serve(h, callAs(ownerGrant, "POST", "/ether/api/frontends/jellyfin/api-keys", "", true))
	if wDefault.Code != http.StatusCreated {
		t.Fatalf("POST default appName: %d %s", wDefault.Code, wDefault.Body.String())
	}
	var createdDefault struct {
		ID      int64  `json:"id"`
		AppName string `json:"appName"`
		Secret  string `json:"secret"`
	}
	if err := json.Unmarshal(wDefault.Body.Bytes(), &createdDefault); err != nil || createdDefault.AppName != "Console" || !core.IsAPIKeyCredential(createdDefault.Secret) {
		t.Fatalf("unexpected default created response: %v %+v", err, createdDefault)
	}

	// Minted key resolves to the server owner on Jellyfin (same storage/identity as POST /Auth/Keys) and not on Emby.
	resolvedViewer, resolvedInfo, err := apiKeys.Resolve(ctx, "jellyfin", created.Secret)
	if err != nil || resolvedViewer == nil || !resolvedViewer.IsOwner || resolvedViewer.ID != ownerID || resolvedInfo.ID != created.ID {
		t.Fatalf("Resolve on jellyfin: viewer=%+v info=%+v err=%v", resolvedViewer, resolvedInfo, err)
	}
	if _, _, err := apiKeys.Resolve(ctx, "emby", created.Secret); err == nil {
		t.Fatal("jellyfin key must not resolve on emby")
	}

	// Subsequent GET lists both keys without secrets or handles.
	wList := serve(h, callAs(ownerGrant, "GET", "/ether/api/frontends/jellyfin/api-keys", "", true))
	if wList.Code != http.StatusOK {
		t.Fatalf("GET api-keys: %d %s", wList.Code, wList.Body.String())
	}
	if strings.Contains(wList.Body.String(), created.Secret) || strings.Contains(wList.Body.String(), createdDefault.Secret) || strings.Contains(wList.Body.String(), "hidden-") {
		t.Fatalf("list leaked secret or handle: %s", wList.Body.String())
	}

	// Revoke works immediately.
	wRev := serve(h, callAs(ownerGrant, "DELETE", "/ether/api/frontends/jellyfin/api-keys/"+strconv.FormatInt(createdDefault.ID, 10), "", true))
	if wRev.Code != http.StatusOK {
		t.Fatalf("DELETE api-key: %d %s", wRev.Code, wRev.Body.String())
	}
	if _, _, err := apiKeys.Resolve(ctx, "jellyfin", createdDefault.Secret); err == nil {
		t.Fatal("revoked key must fail immediately")
	}

	// In-memory log ring and debug log must never contain minted secrets.
	wLogs := serve(h, callAs(ownerGrant, "GET", "/ether/api/logs?level=debug", "", true))
	if wLogs.Code != http.StatusOK {
		t.Fatalf("GET /api/logs: %d %s", wLogs.Code, wLogs.Body.String())
	}

	// Audit log records who created which key, without any secret.
	auditStore.Close()
	page, err := auditStore.List(ctx, auditlog.Query{Q: "Radarr"})
	if err != nil || len(page.Entries) != 1 {
		t.Fatalf("audit log lookup for Radarr: entries=%+v err=%v", page.Entries, err)
	}
	entry := page.Entries[0]
	if entry.Actor != "owner" || entry.ActorID != ownerID || entry.Target != "Radarr" || entry.Action != "POST frontends/api-keys" {
		t.Fatalf("unexpected audit entry: %+v", entry)
	}
	allAudit, err := auditStore.List(ctx, auditlog.Query{})
	if err != nil {
		t.Fatal(err)
	}
	rawAudit, _ := json.Marshal(allAudit)
	for _, secret := range []string{created.Secret, createdDefault.Secret, resolvedInfo.Handle} {
		if strings.Contains(string(rawAudit), secret) {
			t.Fatalf("audit log leaked %q: %s", secret, string(rawAudit))
		}
		if strings.Contains(logBuf.String(), secret) || strings.Contains(wLogs.Body.String(), secret) {
			t.Fatalf("server logs leaked %q: %s / %s", secret, logBuf.String(), wLogs.Body.String())
		}
	}

	// Support bundle must never contain the minted secrets.
	if _, err := rec.Finish(ownerGrant, capture.ID, diagnostics.FinishIn{SetFlags: true, IncludeTitles: true}); err != nil {
		t.Fatal(err)
	}
	blob, err := rec.Archive(ownerGrant, capture.ID)
	if err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(blob), int64(len(blob)))
	if err != nil {
		t.Fatal(err)
	}
	for _, zf := range zr.File {
		rc, err := zf.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(rc)
		_ = rc.Close()
		for _, secret := range []string{created.Secret, createdDefault.Secret} {
			if strings.Contains(string(data), secret) {
				t.Fatalf("support bundle file %s leaked API key", zf.Name)
			}
		}
	}
}
