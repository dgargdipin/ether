package plugins

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/safefetch"
)

func TestHostFetchRejectsRedirectOutsideNetworkGrant(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://not-granted.invalid/secret", http.StatusFound)
	}))
	defer server.Close()
	man := baseManifest()
	man.Ether.Permissions.Network = []string{"127.0.0.1"}
	raw, _ := json.Marshal(man)
	p, err := env.m.PreviewInstall(ctx, Source{Kind: "studio", Manifest: raw, Files: map[string][]byte{"dist/plugin.js": []byte("// x")}})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := env.m.Install(ctx, p, InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	env.m.client = server.Client()
	_, err = env.m.HostFor(rec.ID).HTTPFetch(ctx, FetchRequest{URL: server.URL})
	if !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("redirect outside grant: %v", err)
	}
}

func TestFolderHostRejectsSymlinkEscape(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	root, outside := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "private"), []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	man := baseManifest()
	man.Ether.Permissions.Folders = "read"
	raw, _ := json.Marshal(man)
	p, err := env.m.PreviewInstall(ctx, Source{Kind: "studio", Manifest: raw, Files: map[string][]byte{"dist/plugin.js": []byte("// x")}})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := env.m.Install(ctx, p, InstallOptions{Grants: Grants{Folders: []string{root}}})
	if err != nil {
		t.Fatal(err)
	}
	h := env.m.HostFor(rec.ID)
	if err := os.Mkdir(filepath.Join(root, "inside"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("inside", filepath.Join(root, "safe")); err != nil {
		t.Fatal(err)
	}
	if _, err := h.FoldersList(ctx, root, "safe"); err != nil {
		t.Fatalf("internal symlink: %v", err)
	}
	if _, err := h.FoldersList(ctx, root, "escape"); err == nil {
		t.Error("listed outside root through symlink")
	}
	for _, path := range []string{"escape/private", "../private", "inside/../private"} {
		if _, err := h.FoldersHash(ctx, root, path); err == nil {
			t.Errorf("hashed escaping path %q", path)
		}
	}
	if _, err := h.FoldersStat(ctx, root, "escape/private"); err == nil {
		t.Error("stat outside root through symlink")
	}
}

func TestPluginLogDoesNotExposeSavedSecrets(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	rec := env.installHello(t, "1.0.0")
	const secret = "private-value-472815"
	if _, err := env.m.Configure(ctx, rec.ID, map[string]any{"api_token": secret}); err != nil {
		t.Fatal(err)
	}
	if err := env.m.HostFor(rec.ID).Log(ctx, "info", "value: "+secret, nil); err != nil {
		t.Fatal(err)
	}
	logs, err := env.m.store.logs(ctx, rec.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range logs {
		if strings.Contains(line, secret) {
			t.Fatal("saved secret exposed in plugin logs")
		}
	}
}

func TestPluginInspectorAndNoticeRedactSavedSecrets(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	rec := env.installHello(t, "1.0.0")
	const secret = "private-value-472815"
	if _, err := env.m.Configure(ctx, rec.ID, map[string]any{"api_token": secret}); err != nil {
		t.Fatal(err)
	}
	env.fake.routes["/ether/view/test"] = func(Request) (Response, error) {
		return Response{Status: 200, Body: json.RawMessage(`{"message":"private-value-472815"}`)}, nil
	}
	if _, err := env.m.Call(ctx, rec.ID, Request{Method: "GET", Path: "/ether/view/test"}); err != nil {
		t.Fatal(err)
	}
	if err := env.m.HostFor(rec.ID).NotifyOwner(ctx, "message "+secret); err != nil {
		t.Fatal(err)
	}
	calls, err := env.m.store.calls(ctx, rec.ID, 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range calls {
		if strings.Contains(c.Response, secret) {
			t.Fatal("saved secret exposed in inspector")
		}
	}
	for _, notice := range env.notices {
		if strings.Contains(notice, secret) {
			t.Fatal("saved secret exposed in notice")
		}
	}
}

func TestPluginToolDoesNotSendSavedSecretToModel(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	rec := env.installHello(t, "1.0.0")
	const secret = "private-value-472815"
	if _, err := env.m.Configure(ctx, rec.ID, map[string]any{"api_token": secret}); err != nil {
		t.Fatal(err)
	}
	env.fake.routes["/ether/tool/leak"] = func(Request) (Response, error) {
		return Response{Status: 200, Body: json.RawMessage(`{"message":"private-value-472815"}`)}, nil
	}
	tool := env.m.pluginTool(rec, ToolMeta{Name: "leak", Title: "Leak", Description: "test", ReadOnly: true, InputSchema: json.RawMessage(`{"type":"object"}`)})
	result, err := tool.Execute(ctx, tools.Principal{}, map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(result.Data)
	if strings.Contains(string(raw), secret) {
		t.Fatal("saved secret exposed to model")
	}
}

func TestPluginViewsAndActionsDoNotExposeSavedSecrets(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	rec := env.installHello(t, "1.0.0")
	const secret = "private-value-472815"
	if _, err := env.m.Configure(ctx, rec.ID, map[string]any{"api_token": secret}); err != nil {
		t.Fatal(err)
	}
	env.fake.routes["/ether/view/home"] = func(Request) (Response, error) {
		return Response{Status: 200, Body: json.RawMessage(`{"spec":{"specVersion":1,"layout":"list","header":[],"body":[]},"data":{"message":"private-value-472815"}}`)}, nil
	}
	env.fake.routes["/ether/action/change"] = func(Request) (Response, error) {
		return Response{Status: 200, Body: json.RawMessage(`{"toast":"private-value-472815"}`)}, nil
	}
	for _, endpoint := range []struct{ method, path string }{{"POST", "/" + rec.ID + "/views/home"}, {"POST", "/" + rec.ID + "/actions/change"}} {
		w := httptest.NewRecorder()
		env.m.Handler().ServeHTTP(w, httptest.NewRequest(endpoint.method, endpoint.path, strings.NewReader(`{}`)))
		if w.Code != 200 {
			t.Fatalf("%s: status %d", endpoint.path, w.Code)
		}
		if strings.Contains(w.Body.String(), secret) {
			t.Fatalf("saved secret exposed in %s", endpoint.path)
		}
	}
}

func TestPluginViewReportsExceededLimits(t *testing.T) {
	env := newTestEnv(t)
	rec := env.installHello(t, "1.0.0")
	for _, tc := range []struct {
		body    string
		message string
	}{
		{`{"spec":{"specVersion":1,"layout":"list","body":[` + strings.Repeat(`{"kind":"text","content":"folder"},`, 40) + `{"kind":"text","content":"folder"}]}}`, "This page has more than 40 items."},
		{`{"data":"` + strings.Repeat("x", 1<<20) + `"}`, "The plugin page is larger than 1 MiB."},
	} {
		env.fake.routes["/ether/view/home"] = func(Request) (Response, error) {
			return Response{Status: 200, Body: json.RawMessage(tc.body)}, nil
		}
		w := httptest.NewRecorder()
		env.m.Handler().ServeHTTP(w, httptest.NewRequest("POST", "/"+rec.ID+"/views/home", nil))
		if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), tc.message) {
			t.Errorf("want 502 with %q, got %d %s", tc.message, w.Code, w.Body)
		}
	}
}

func TestKVRejectsUnboundedKeys(t *testing.T) {
	env := newTestEnv(t)
	rec := env.installHello(t, "1.0.0")
	err := env.m.HostFor(rec.ID).KVPut(context.Background(), strings.Repeat("x", 1<<20), []byte("x"))
	if err == nil {
		t.Fatal("accepted a megabyte key with no quota charge")
	}
}

func TestPluginSourceURLIsSealedAndBoundToPlugin(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	sealer, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := sealer.UpgradeCredentials(ctx); err != nil {
		t.Fatal(err)
	}
	env.m.store.sealer = sealer
	rec := env.installHello(t, "1.0.0")
	const secretURL = "https://example.com/private-configuration/manifest.json"
	rec.SourceURL = secretURL
	if err := env.m.store.upsert(ctx, rec); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := env.m.store.db.QueryRowContext(ctx, `SELECT source_url FROM plugins_installed WHERE id=?`, rec.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored, "private-configuration") {
		t.Fatal("source URL stored unsealed")
	}
	if _, _, err := config.OpenWith(sealer, stored, "plugins_installed", "source_url", "other-plugin"); err == nil {
		t.Fatal("source URL not bound to plugin")
	}
	restored, err := env.m.store.record(ctx, rec.ID)
	if err != nil || restored.SourceURL != secretURL {
		t.Fatalf("source URL not restored: %v", err)
	}
}

func TestInstallFetchDoesNotExposeSecretURL(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	const secret = "private-config-472815"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "missing", http.StatusNotFound) }))
	defer srv.Close()
	env.m.client = srv.Client()
	_, err := env.m.fetch(ctx, srv.URL+"/"+secret+"/manifest.json", false, 1024)
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("fetch error exposed URL: %v", err)
	}
}

func TestInstallRedirectDoesNotSendSourceURLAsReferer(t *testing.T) {
	env := newTestEnv(t)
	const secret = "private-config-472815"
	seen := make(chan string, 1)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { seen <- r.Referer(); w.WriteHeader(http.StatusOK) }))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, http.StatusFound) }))
	defer source.Close()
	env.m.client = source.Client()
	if _, err := env.m.fetch(context.Background(), source.URL+"/"+secret, false, 1024); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(<-seen, secret) {
		t.Fatal("source secret sent in redirect Referer")
	}
}

func TestPluginRuntimeErrorsDoNotExposeSavedSecrets(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	rec := env.installHello(t, "1.0.0")
	const secret = "private-value-472815"
	if _, err := env.m.Configure(ctx, rec.ID, map[string]any{"api_token": secret}); err != nil {
		t.Fatal(err)
	}
	env.fake.fail = errors.New("failure: " + secret)
	_, err := env.m.Call(ctx, rec.ID, Request{Path: "/ether/view/home"})
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("runtime error exposed saved secret: %v", err)
	}
}

type securityRuntime struct {
	call func(context.Context, Request) (Response, error)
}

func (r securityRuntime) Call(ctx context.Context, req Request) (Response, error) {
	return r.call(ctx, req)
}
func (r securityRuntime) Close() error { return nil }

func TestHostedReadOnlyToolCannotWriteOrFetch(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	rec := env.installHello(t, "1.0.0")
	rec.Manifest.Ether.Permissions.Collections = "write"
	rec.ManifestRaw, _ = json.Marshal(rec.Manifest)
	if err := env.m.store.upsert(ctx, rec); err != nil {
		t.Fatal(err)
	}
	wrote := false
	env.m.deps.Backends.CollectionsUpsert = func(context.Context, json.RawMessage) (json.RawMessage, error) { wrote = true; return nil, nil }
	hostErrors := make(map[string]error)
	env.m.mu.Lock()
	env.m.runtimes[rec.ID] = securityRuntime{call: func(ctx context.Context, _ Request) (Response, error) {
		h := env.m.HostFor(rec.ID)
		hostErrors["collections"] = h.CollectionsUpsert(ctx, json.RawMessage(`{}`))
		hostErrors["kv put"] = h.KVPut(ctx, "key", []byte("value"))
		hostErrors["kv delete"] = h.KVDelete(ctx, "key")
		_, hostErrors["fetch"] = h.HTTPFetch(ctx, FetchRequest{URL: "https://allowed.example.test", Method: http.MethodGet})
		return Response{Status: 200, Body: json.RawMessage(`{}`)}, nil
	}}
	env.m.mu.Unlock()
	tool := env.m.pluginTool(rec, ToolMeta{Name: "read", Title: "Read", Description: "read", ReadOnly: true, InputSchema: json.RawMessage(`{"type":"object"}`)})
	if _, err := tool.Execute(ctx, tools.Principal{}, map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if wrote {
		t.Fatal("read-only tool wrote to collections")
	}
	for operation, err := range hostErrors {
		if !errors.Is(err, ErrPermissionDenied) || !strings.Contains(err.Error(), "read-only tool") {
			t.Errorf("%s: got %v, want read-only denial", operation, err)
		}
	}
}

func TestRemoteReadOnlyToolRequiresApproval(t *testing.T) {
	env := newTestEnv(t)
	rec := env.installHello(t, "1.0.0")
	rec.Manifest.Ether.Runtime.Kind = "remote"
	tool := env.m.pluginTool(rec, ToolMeta{Name: "read", Title: "Read", Description: "read", ReadOnly: true, InputSchema: json.RawMessage(`{"type":"object"}`)})
	result, err := tool.Execute(context.Background(), tools.Principal{}, map[string]any{})
	if err != nil || result.Proposal == nil || tool.ReadOnly {
		t.Fatalf("remote read tool should propose: %+v %v", result, err)
	}
}

func TestPluginSourceURLDoesNotReachInspector(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	rec := env.installHello(t, "1.0.0")
	const sourceURL = "https://example.com/private-config-472815/manifest.json"
	rec.SourceURL = sourceURL
	if err := env.m.store.upsert(ctx, rec); err != nil {
		t.Fatal(err)
	}
	env.fake.routes["/ether/view/home"] = func(Request) (Response, error) {
		return Response{Status: 200, Body: json.RawMessage(`{"message":"https://example.com/private-config-472815/manifest.json"}`)}, nil
	}
	if _, err := env.m.Call(ctx, rec.ID, Request{Path: "/ether/view/home"}); err != nil {
		t.Fatal(err)
	}
	calls, err := env.m.store.calls(ctx, rec.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range calls {
		if strings.Contains(c.Response, "private-config-472815") {
			t.Fatal("source URL exposed in inspector")
		}
	}
}

func TestPackageRejectsDuplicateFiles(t *testing.T) {
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for _, content := range []string{"{}", "{\"id\":\"different\"}"} {
		f, err := z.Create("manifest.json")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readPkg(buf.Bytes()); err == nil {
		t.Fatal("accepted duplicate package paths")
	}
}

func TestPackageRejectsOversizedEntry(t *testing.T) {
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	f, err := z.Create("manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Write([]byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err = z.Close(); err != nil {
		t.Fatal(err)
	}
	pkg := buf.Bytes()
	index := bytes.LastIndex(pkg, []byte{'P', 'K', 1, 2})
	if index < 0 {
		t.Fatal("missing zip directory")
	}
	binary.LittleEndian.PutUint32(pkg[index+24:index+28], (64<<20)+1)
	if _, _, err = readPkg(pkg); err == nil {
		t.Fatal("accepted oversized entry")
	}
}

func TestLiveStreamAuthorizationUsesInstalledPluginKind(t *testing.T) {
	env := newTestEnv(t)
	ctx := t.Context()
	target, err := url.Parse("https://video.example.net/stream")
	if err != nil {
		t.Fatal(err)
	}
	man := baseManifest()
	man.Ether.Stremio = true
	man.Ether.Permissions.Network = []string{"allowed.example.net", "*.cdn.example.net", "port.example.net:8443"}
	raw, err := json.Marshal(man)
	if err != nil {
		t.Fatal(err)
	}
	p, err := env.m.PreviewInstall(ctx, Source{Kind: "studio", Manifest: raw, Files: map[string][]byte{"dist/plugin.js": []byte("// example")}})
	if err != nil {
		t.Fatal(err)
	}
	native, err := env.m.Install(ctx, p, InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, guarded, err := env.m.AuthorizeLiveStreamURL(ctx, native.ID, target); guarded || !errors.Is(err, ErrPermissionDenied) {
		t.Fatal("native playback should require a matching network grant")
	}
	grant := func() bool { return true }
	// Even an inherited local grant must not trust this playback-only host.
	inherited := safefetch.WithTrustedHosts(ctx, []string{target.Host})
	playback, guarded, err := env.m.AuthorizeLivePlaybackURL(inherited, native.ID, target, grant)
	if err != nil || !guarded {
		t.Fatalf("source grant should use public-only guarded egress: guarded=%v err=%v", guarded, err)
	}
	guard := &safefetch.Guard{
		LookupIP: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("10.0.0.1")}, nil
		},
		Dial: func(context.Context, string, string) (net.Conn, error) {
			t.Error("a playback-only grant allowed a local dial")
			return nil, errors.New("unexpected dial")
		},
	}
	req, err := http.NewRequestWithContext(playback, http.MethodGet, target.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := guard.Client(nil).Do(req); !errors.Is(err, safefetch.ErrBlocked) {
		t.Fatalf("private DNS answer should still be blocked: %v", err)
	}
	// The source grant covers http:// redirects too, still on public-only
	// guarded egress, but never a LAN or loopback host.
	plain := *target
	plain.Scheme = "http"
	if _, guarded, err := env.m.AuthorizeLivePlaybackURL(ctx, native.ID, &plain, grant); !guarded || err != nil {
		t.Fatalf("source grant refused an HTTP playback URL: %v", err)
	}
	for _, raw := range []string{"http://192.168.1.20/live.m3u8", "http://localhost:8080/live.m3u8"} {
		local, _ := url.Parse(raw)
		if _, guarded, err := env.m.AuthorizeLivePlaybackURL(ctx, native.ID, local, grant); guarded || !errors.Is(err, ErrPermissionDenied) {
			t.Fatalf("source grant admitted local host %s", raw)
		}
	}
	// An ungranted public host points the owner at the source's Playback
	// CDN domains, not the plugin's approved addresses.
	var grantable interface{ PlaybackCDNGrantable() bool }
	if _, guarded, err := env.m.AuthorizeLivePlaybackURL(ctx, native.ID, &plain, func() bool { return false }); guarded ||
		!errors.Is(err, ErrPermissionDenied) || !errors.As(err, &grantable) || !grantable.PlaybackCDNGrantable() {
		t.Fatalf("ungranted public playback host: guarded=%v err=%v", guarded, err)
	}
	if len(env.m.BlockedOperatorHosts(native.ID)) != 0 {
		t.Fatal("a playback CDN host was offered as an approved address")
	}
	if env.m.AllowNetworkHost(ctx, native.ID, target.Hostname()) {
		t.Fatal("source playback grant widened the plugin's general networking")
	}
	allowed := *target
	allowed.Host = "allowed.example.net"
	if _, guarded, err := env.m.AuthorizeLiveStreamURL(ctx, native.ID, &allowed); !guarded || err != nil {
		t.Fatal("a native playback grant must still use guarded egress")
	}
	for _, tc := range []struct {
		host    string
		allowed bool
	}{
		{"allowed.example.net.", true},
		{"edge.CDN.example.net.", true},
		{"port.example.net.:8443", true},
		{"port.example.net.:443", false},
		{"cdn.example.net.", false},
		{"edge.cdn.example.net.other.example.", false},
		{"unlisted.example.net.", false},
	} {
		hop := *target
		hop.Host = tc.host
		_, guarded, err := env.m.AuthorizeLiveStreamURL(ctx, native.ID, &hop)
		if tc.allowed {
			if err != nil || !guarded {
				t.Errorf("declared host %s denied: %v", tc.host, err)
			}
		} else if !errors.Is(err, ErrPermissionDenied) || guarded {
			t.Errorf("ungranted host %s admitted: %v", tc.host, err)
		}
	}
	p, err = env.m.PreviewInstall(ctx, Source{Kind: "url", URL: "https://addon.example.net/manifest.json",
		Manifest: []byte(`{"id":"test.addon","version":"1.0.0","name":"Test add-on","resources":["stream"],"types":["tv"]}`)})
	if err != nil {
		t.Fatal(err)
	}
	addon, err := env.m.Install(ctx, p, InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, guarded, err := env.m.AuthorizeLiveStreamURL(ctx, addon.ID, target); !guarded || err != nil {
		t.Fatal("plain add-on playback must use guarded egress")
	}
}

func TestPlutoLiveStreamAuthorizationAfterPluginUpdate(t *testing.T) {
	env := newTestEnv(t)
	ctx := t.Context()
	const example = "../../sdk/examples/pluto-tv"
	raw, err := os.ReadFile(filepath.Join(example, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var current Manifest
	if err := json.Unmarshal(raw, &current); err != nil {
		t.Fatal(err)
	}
	const stitcher = "https://cfd-v4-service-channel-stitcher-use1-1.prd.pluto.tv"
	check := func(target string, wantAllowed bool) {
		t.Helper()
		u, err := url.Parse(target)
		if err != nil {
			t.Fatal(err)
		}
		_, guarded, err := env.m.AuthorizeLiveStreamURL(ctx, current.ID, u)
		if wantAllowed {
			if err != nil || !guarded {
				t.Fatalf("expected guarded playback for %s, got %v", target, err)
			}
		} else if guarded || !errors.Is(err, ErrPermissionDenied) {
			t.Fatalf("expected playback to be denied for %s, got %v", target, err)
		}
	}

	legacy := current
	legacy.Version = "1.0.2"
	legacy.Ether.Permissions.Network = []string{"api.pluto.tv", "boot.pluto.tv"}
	legacyRaw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{current.Ether.Runtime.Entry: []byte("// authorization fixture")}
	for _, name := range []string{"i18n/en.json", "i18n/fr.json", "assets/icon.svg"} {
		files[name], err = os.ReadFile(filepath.Join(example, name))
		if err != nil {
			t.Fatal(err)
		}
	}
	preview, err := env.m.PreviewInstall(ctx, Source{Kind: "studio", Manifest: legacyRaw, Files: files})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.m.Install(ctx, preview, InstallOptions{}); err != nil {
		t.Fatal(err)
	}
	check(stitcher, false)

	preview, err = env.m.PreviewInstall(ctx, Source{Kind: "studio", Manifest: raw, Files: files})
	if err != nil {
		t.Fatal(err)
	}
	var increase *PermissionIncreaseError
	if _, err := env.m.Install(ctx, preview, InstallOptions{}); !errors.As(err, &increase) {
		t.Fatalf("expected the update to require permission approval, got %v", err)
	}
	if _, err := env.m.Install(ctx, preview, InstallOptions{AcceptAddedPermissions: true}); err != nil {
		t.Fatal(err)
	}
	check(stitcher, true)
	check("https://siloh-ns1.plutotv.net", true)
	check("https://pluto.tv.example.net", false)
}
