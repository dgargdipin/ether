package app

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFirstRunConsoleNetworkAdmission(t *testing.T) {
	const pin = "ff45b334aef940a2b6887600bdaf61dd"
	t.Setenv("ETHER_SETUP_TOKEN", pin)
	t.Setenv("ETHER_TRUSTED_PROXIES", "10.12.0.9")
	for _, viaProxy := range []bool{false, true} {
		name := "setup code"
		if viaProxy {
			name = "proxy authentication"
		}
		t.Run(name, func(t *testing.T) {
			if viaProxy {
				t.Setenv("ETHER_PROXY_AUTH_HEADER", "X-Console-Gate")
				t.Setenv("ETHER_PROXY_AUTH_SECRET", "routed")
			}
			a := setupTestApp(t, false)
			if viaProxy {
				if _, err := os.Stat(filepath.Join(a.opts.DataDir, "setup-code.txt")); !os.IsNotExist(err) {
					t.Fatalf("proxy-auth setup should have no setup code file: %v", err)
				}
			}
			call := func(method, path, peer, secret, body string, cookie *http.Cookie) *httptest.ResponseRecorder {
				r := httptest.NewRequest(method, "http://192.168.1.2"+path, strings.NewReader(body))
				r.RemoteAddr = peer
				r.Header.Set("X-Ether-Request", "1")
				r.Header.Set("Content-Type", "application/json")
				if secret != "" {
					r.Header.Set("X-Console-Gate", secret)
				}
				if cookie != nil {
					r.AddCookie(cookie)
				}
				w := httptest.NewRecorder()
				a.Handler().ServeHTTP(w, r)
				return w
			}

			const status = "/ether/api/setup/status"
			const redeem = "/ether/api/setup/code"
			const local = "192.168.1.10:1234"
			const remote = "203.0.113.5:1234"
			const proxy = "10.12.0.9:1234"
			const code = `{"code":"` + pin + `"}`
			if viaProxy {
				if got := call("POST", "/ether/api/setup/local", local, "routed", `{}`, nil); got.Code != 403 {
					t.Fatalf("direct setup claim: %d %s", got.Code, got.Body)
				}
				if got := call("POST", redeem, proxy, "routed", code, nil); got.Code != 403 {
					t.Fatalf("code redemption in proxy mode: %d %s", got.Code, got.Body)
				}
				if got := call("GET", status, proxy, "routed", "", nil); got.Code != 200 {
					t.Fatalf("trusted setup request: %d %s", got.Code, got.Body)
				}
				return
			}
			if got := call("GET", status, local, "", "", nil); got.Code != 200 {
				t.Fatalf("LAN setup: %d %s", got.Code, got.Body)
			}
			if got := call("GET", status, remote, "", "", nil); got.Code != 403 {
				t.Fatalf("remote setup without code: %d %s", got.Code, got.Body)
			}
			if got := call("GET", "/ether?setup=preview", remote, "", "", nil); got.Code != 302 || got.Header().Get("Location") != "/ether/?setup=preview" {
				t.Fatalf("setup link redirect: %d %v", got.Code, got.Header())
			}
			got := call("POST", redeem, remote, "", code, nil)
			if cookies := got.Result().Cookies(); got.Code != 200 || len(cookies) != 1 {
				t.Fatalf("remote code exchange: %d %s", got.Code, got.Body)
			} else if got := call("GET", status, remote, "", "", cookies[0]); got.Code != 200 {
				t.Fatalf("remote setup with code: %d %s", got.Code, got.Body)
			}
		})
	}
}
