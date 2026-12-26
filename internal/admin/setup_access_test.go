package admin_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
)

const pinnedSetupFixture = "917ab682e52f48b09199bfa1a966f87b"

func TestSetupCodeStartupLogOmitsCredential(t *testing.T) {
	const credential = pinnedSetupFixture
	t.Setenv("ETHER_SETUP_TOKEN", credential)
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	if admin.NewSetupCode(t.TempDir(), log, true) == nil {
		t.Fatal("setup code was not initialized")
	}
	if strings.Contains(logs.String(), credential) || !strings.Contains(logs.String(), "setup-code.txt") {
		t.Fatal("startup log should identify the file without recording its contents")
	}
}

func TestSetupCodeRejectsWeakPinnedTokensAtStartup(t *testing.T) {
	for _, tc := range []struct{ name, pin string }{
		{"empty", ""},
		{"short mixed", "a1b2c3d4e5f6a7b8c9d0e1f"},
		{"letters only", "AaBbCcDdEeFfGgHhIiJjKkLl"},
		{"digits only", "012345678901234567890123"},
		{"symbols only", strings.Repeat("!", 24)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ETHER_SETUP_TOKEN", tc.pin)
			var logs bytes.Buffer
			log := slog.New(slog.NewTextHandler(&logs, nil))
			dir := t.TempDir()
			file := filepath.Join(dir, "setup-code.txt")
			if err := os.WriteFile(file, []byte("stale"), 0o600); err != nil {
				t.Fatal(err)
			}
			if admin.NewSetupCode(dir, log, true) != nil {
				t.Fatal("weak pin enabled code redemption")
			}
			if _, err := os.Stat(file); !os.IsNotExist(err) {
				t.Fatalf("stale code file was not removed: %v", err)
			}
			if output := logs.String(); !strings.Contains(output, "level=ERROR") ||
				!strings.Contains(output, "openssl rand -hex 16") ||
				(tc.pin != "" && strings.Contains(output, tc.pin)) {
				t.Fatal("startup error should explain how to generate a code without logging the rejected value")
			}
		})
	}
}

func TestCodeFreeSetupRequiresClientAddressFromConfiguredProxy(t *testing.T) {
	trusted := netip.MustParsePrefix("10.12.0.9/32")
	r := httptest.NewRequest(http.MethodGet, "http://ether.lan/ether/", nil)
	r.RemoteAddr = "10.12.0.8:80"
	if !admin.SetupOpen(false, r, trusted) {
		t.Fatal("direct LAN setup must remain available")
	}
	r.RemoteAddr = "10.12.0.9:80"
	if admin.SetupOpen(false, r, trusted) {
		t.Fatal("a proxy address does not establish a local client address")
	}
	r.Header.Set("X-Forwarded-For", "10.12.0.8")
	if !admin.SetupOpen(false, r, trusted) {
		t.Fatal("the trusted proxy's LAN client can complete local setup")
	}
}

func TestProxyConsoleAdmission(t *testing.T) {
	t.Setenv("ETHER_PROXY_AUTH_HEADER", "X-Console-Gate")
	t.Setenv("ETHER_PROXY_AUTH_SECRET", "fallback")
	t.Setenv("ETHER_TRUSTED_PROXIES", "10.12.0.9/32")
	file := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(file, []byte("routed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ETHER_PROXY_AUTH_SECRET_FILE", file)
	store := newStore(t, nil)
	ui := fstest.MapFS{
		"index.html":    &fstest.MapFile{Data: []byte("console shell")},
		"assets/app.js": &fstest.MapFile{Data: []byte("app bundle")},
		"favicon.svg":   &fstest.MapFile{Data: []byte("<svg/>")},
	}
	h := admin.NewHandler(admin.Deps{Config: store, ProxyAuth: admin.LoadProxyAuth(quietLog()), UI: ui,
		IsOwnerToken: func(_ context.Context, token string) bool { return token == "owner" }})
	for _, tc := range []struct {
		name, path, peer, secret string
		status                   int
	}{
		{"header", "/ether/api/setup/status", "10.12.0.9:80", "routed", 200},
		{"missing", "/ether/api/setup/status", "10.12.0.9:80", "", 403},
		{"wrong", "/ether/api/setup/status", "10.12.0.9:80", "wrong", 403},
		{"file takes precedence", "/ether/api/setup/status", "10.12.0.9:80", "fallback", 403},
		{"untrusted and IP Host", "/ether/api/setup/status", "10.12.0.10:80", "routed", 403},
		{"loopback needs explicit trust", "/ether/", "127.0.0.1:80", "routed", 403},
		{"owner shell", "/ether/", "10.12.0.10:80", "", 403},
		{"portal shell", "/ether/me", "10.12.0.10:80", "", 200},
		{"portal apps tab", "/ether/me/apps", "10.12.0.10:80", "", 200},
		{"portal account tab", "/ether/me/account", "10.12.0.10:80", "", 200},
		{"portal help tab", "/ether/me/help", "10.12.0.10:80", "", 200},
		{"unknown portal tab", "/ether/me/unknown", "10.12.0.10:80", "", 403},
		{"portal API", "/ether/api/me", "10.12.0.10:80", "", 401},
		{"portal API subtree", "/ether/api/me/devices", "10.12.0.10:80", "", 401},
		{"portal asset", "/ether/assets/app.js", "10.12.0.10:80", "", 200},
		{"portal favicon", "/ether/favicon.svg", "10.12.0.10:80", "", 200},
		{"bootstrap", "/ether/api/bootstrap", "10.12.0.10:80", "", 200},
		{"metadata isn't portal", "/ether/api/metadata/sources", "10.12.0.10:80", "", 403},
		{"doubled console prefix", "/ether/ether/me", "10.12.0.10:80", "", 403},
		{"unclean path", "/ether/assets/../api/config", "10.12.0.10:80", "", 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "http://10.12.0.20"+tc.path, nil)
			r.RemoteAddr = tc.peer
			if tc.secret != "" {
				r.Header.Set("X-Console-Gate", tc.secret)
			}
			w := serve(h, r)
			if w.Code != tc.status {
				t.Fatalf("got %d, want %d: %s", w.Code, tc.status, w.Body)
			}
			if tc.name == "bootstrap" && strings.Contains(w.Body.String(), `"authenticated":true`) {
				t.Fatalf("bootstrap indicates setup is open directly: %s", w.Body)
			}
		})
	}
	owner := httptest.NewRequest(http.MethodGet, "http://10.12.0.20/ether/api/setup/status", nil)
	owner.Header.Set("X-Ether-Admin-Token", "owner")
	if w := serve(h, owner); w.Code != 403 {
		t.Fatalf("owner token bypassed proxy during setup: %d", w.Code)
	}
	if err := store.Update(func(c *config.Config) error { c.SetupComplete = true; return nil }); err != nil {
		t.Fatal(err)
	}
	if w := serve(h, owner); w.Code != 200 {
		t.Fatalf("owner token after setup: %d %s", w.Code, w.Body)
	}
	edit := req(http.MethodPut, "/ether/api/config/server", `{"allowRemoteConsole":true}`)
	edit.Header.Set("X-Ether-Admin-Token", "owner")
	if w := serve(h, edit); w.Code != 400 || !strings.Contains(w.Body.String(), "server.allowRemoteConsole") {
		t.Fatalf("proxy mode allowed a remote-console settings write: %d %s", w.Code, w.Body)
	}
	owner.Header.Set("X-Ether-Admin-Token", "wrong")
	if w := serve(h, owner); w.Code != 403 {
		t.Fatalf("wrong owner token: %d", w.Code)
	}
}

func TestProxySecretFileFailureClosesConsole(t *testing.T) {
	t.Setenv("ETHER_PROXY_AUTH_HEADER", "X-Console-Gate")
	t.Setenv("ETHER_PROXY_AUTH_SECRET", "fallback")
	file := filepath.Join(t.TempDir(), "secret")
	t.Setenv("ETHER_PROXY_AUTH_SECRET_FILE", file)
	for _, empty := range []bool{false, true} {
		if empty {
			if err := os.WriteFile(file, []byte(" \n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		p := admin.LoadProxyAuth(quietLog())
		if p == nil {
			t.Fatal("invalid secret file must keep proxy auth enabled and deny access")
		}
		r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/ether/", nil)
		r.Header.Set("X-Console-Gate", "fallback")
		if p.Admit(r, []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}) || r.Header.Get("X-Console-Gate") != "" {
			t.Fatal("proxy header was accepted or forwarded")
		}
	}
}

func TestProxySecretChangesTakeEffectOnReload(t *testing.T) {
	const header = "X-Console-Gate"
	t.Setenv("ETHER_PROXY_AUTH_HEADER", header)
	file := filepath.Join(t.TempDir(), "secret")
	t.Setenv("ETHER_PROXY_AUTH_SECRET_FILE", file)
	write := func(secret string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(secret+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	admit := func(policy *admin.ProxyAuth, secret string) bool {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "http://ether.lan/ether/", nil)
		r.RemoteAddr = "127.0.0.1:80"
		r.Header.Set(header, secret)
		ok := policy.Admit(r, []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")})
		if r.Header.Get(header) != "" {
			t.Fatal("proxy credential was left on the request")
		}
		return ok
	}
	write("before-rotation")
	current := admin.LoadProxyAuth(quietLog())
	write("after-rotation")
	if !admit(current, "before-rotation") || admit(current, "after-rotation") {
		t.Fatal("changing the file changed the live proxy policy")
	}
	reloaded := admin.LoadProxyAuth(quietLog())
	if !admit(reloaded, "after-rotation") || admit(reloaded, "before-rotation") {
		t.Fatal("reloading proxy policy did not rotate the proxy secret")
	}
}

func TestSetupCodeClaim(t *testing.T) {
	t.Setenv("ETHER_SETUP_TOKEN", pinnedSetupFixture)
	const pinnedBody = `{"code":"` + pinnedSetupFixture + `"}`
	dir := t.TempDir()
	code := admin.NewSetupCode(dir, quietLog(), true)
	file := filepath.Join(dir, "setup-code.txt")
	if b, err := os.ReadFile(file); err != nil || string(b) != pinnedSetupFixture+"\n" {
		t.Fatalf("setup code file: %q, %v", b, err)
	}
	if info, err := os.Stat(file); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != fs.FileMode(0o600)) {
		t.Fatalf("setup code mode: %v, %v", info, err)
	}
	cfg := newStore(t, nil)
	h := admin.NewHandler(admin.Deps{Config: cfg, SetupCode: code})
	request := func(method, route, body, peer string, cookie *http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "https://example.com/ether"+route, strings.NewReader(body))
		r.RemoteAddr = peer
		r.Header.Set("X-Ether-Request", "1")
		r.Header.Set("Content-Type", "application/json")
		if cookie != nil {
			r.AddCookie(cookie)
		}
		return serve(h, r)
	}

	peer := "203.0.113.4:9999"
	boot := request("GET", "/api/bootstrap", "", peer, nil)
	var view struct {
		Authenticated     bool
		SetupCodeRequired bool
	}
	if err := json.Unmarshal(boot.Body.Bytes(), &view); err != nil || view.Authenticated || !view.SetupCodeRequired {
		t.Fatalf("bootstrap: %s", boot.Body)
	}
	if w := request("GET", "/api/setup/status", "", peer, nil); w.Code != 403 {
		t.Fatalf("setup without code: %d", w.Code)
	}
	if w := request("POST", "/api/setup/code", `{"code":"wrong"}`, peer, nil); w.Code != 401 {
		t.Fatalf("invalid code: %d", w.Code)
	}
	w := request("POST", "/api/setup/code", pinnedBody, peer, nil)
	cookies := w.Result().Cookies()
	if w.Code != 200 || len(cookies) != 1 || !cookies[0].HttpOnly || !cookies[0].Secure {
		t.Fatalf("code exchange: %d %s %v", w.Code, w.Body, cookies)
	}
	cookie := cookies[0]
	if w := request("GET", "/api/setup/status", "", peer, cookie); w.Code != 200 {
		t.Fatalf("setup with session: %d %s", w.Code, w.Body)
	}
	for i := 0; i < 30; i++ {
		if w := request("POST", "/api/setup/code", `{"code":"wrong"}`, "203.0.113.8:9998", nil); w.Code != 401 {
			t.Fatalf("attempt %d: %d", i, w.Code)
		}
	}
	if w := request("POST", "/api/setup/code", pinnedBody, "203.0.113.8:1234", nil); w.Code != 429 || w.Header().Get("Retry-After") != "60" {
		t.Fatalf("rate limit: %d %v", w.Code, w.Header())
	}
	if err := cfg.Update(func(c *config.Config) error { c.SetupComplete = true; return nil }); err != nil {
		t.Fatal(err)
	}
	if w := request("POST", "/api/setup/code", pinnedBody, peer, nil); w.Code != 403 {
		t.Fatalf("code still works after completion: %d", w.Code)
	}
	if w := request("GET", "/api/setup/status", "", peer, cookie); w.Code != 401 {
		t.Fatalf("setup session still works after completion: %d", w.Code)
	}
}

func TestSetupCodeGlobalBudgetAcrossPeers(t *testing.T) {
	t.Setenv("ETHER_SETUP_TOKEN", pinnedSetupFixture)
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	code := admin.NewSetupCode(t.TempDir(), log, true)
	h := admin.NewHandler(admin.Deps{Config: newStore(t, nil), SetupCode: code, Logger: log})
	redeem := func(peer, body string) *httptest.ResponseRecorder {
		r := req(http.MethodPost, "/ether/api/setup/code", body)
		r.RemoteAddr = peer
		return serve(h, r)
	}
	const pinnedBody = `{"code":"` + pinnedSetupFixture + `"}`
	for i := range 100 {
		peer := fmt.Sprintf("203.0.113.%d:1234", 1+i/25)
		if i == 99 {
			if w := redeem(peer, pinnedBody); w.Code != http.StatusOK {
				t.Fatalf("valid code before exhaustion: %d %s", w.Code, w.Body)
			}
		}
		if w := redeem(peer, `{"code":"incorrect"}`); w.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: %d %s", i+1, w.Code, w.Body)
		}
	}
	w := redeem("203.0.113.99:1234", pinnedBody)
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" || len(w.Result().Cookies()) != 0 {
		t.Fatalf("locked redemption: %d %v %s", w.Code, w.Header(), w.Body)
	}
	if output := logs.String(); !strings.Contains(output, "level=WARN") ||
		strings.Count(output, "redemption locked") != 1 || strings.Contains(output, pinnedSetupFixture) {
		t.Fatal("budget exhaustion should log one warning without credentials")
	}
	if w := serve(h, req(http.MethodGet, "/ether/api/setup/status", "")); w.Code != http.StatusOK {
		t.Fatalf("code-free LAN setup while redemption is locked: %d %s", w.Code, w.Body)
	}
}

func TestRequiredConsoleProxyKeyAfterSetup(t *testing.T) {
	t.Setenv("ETHER_POLICY_REQUIRE", "console.require-proxy-key")
	t.Setenv("ETHER_PROXY_AUTH_HEADER", "X-Console-Gate")
	t.Setenv("ETHER_PROXY_AUTH_SECRET", "routed")
	t.Setenv(config.TrustedProxiesEnv, "10.12.0.9/32")
	store := newStore(t, func(c *config.Config) { c.SetupComplete = true })
	proxy := admin.LoadProxyAuth(quietLog())
	for _, tc := range []struct {
		name, path, peer, secret, token string
		missingProxy                    bool
		want                            int
	}{
		{"missing", "/ether/api/setup/status", "10.12.0.9:80", "", "owner", false, 403},
		{"wrong", "/ether/api/setup/status", "10.12.0.9:80", "wrong", "owner", false, 403},
		{"untrusted", "/ether/api/setup/status", "10.12.0.10:80", "routed", "owner", false, 403},
		{"trusted", "/ether/api/setup/status", "10.12.0.9:80", "routed", "owner", false, 200},
		{"proxy alone", "/ether/api/setup/status", "10.12.0.9:80", "routed", "", false, 401},
		{"bootstrap owner", "/ether/api/bootstrap", "10.12.0.9:80", "", "owner", false, 403},
		{"bootstrap viewer", "/ether/api/bootstrap", "10.12.0.9:80", "", "", false, 200},
		{"missing configuration", "/ether/api/setup/status", "10.12.0.9:80", "", "owner", true, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps := admin.Deps{Config: store, ProxyAuth: proxy, IsOwnerToken: func(_ context.Context, token string) bool { return token == "owner" }}
			if tc.missingProxy {
				deps.ProxyAuth = nil
			}
			r := httptest.NewRequest(http.MethodGet, "http://10.12.0.20"+tc.path, nil)
			r.RemoteAddr = tc.peer
			if tc.secret != "" {
				r.Header.Set("X-Console-Gate", tc.secret)
			}
			if tc.token != "" {
				r.Header.Set("Authorization", "Bearer "+tc.token)
			}
			got := serve(admin.NewHandler(deps), r)
			if got.Code != tc.want {
				t.Fatalf("got %d, want %d: %s", got.Code, tc.want, got.Body)
			}
		})
	}
}
