package mediabrowser

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestWebExtrasScriptOnlyInTheExpectedIndex(t *testing.T) {
	page := []byte(`<html><head><title>Jellyfin</title></head><body><script src="main.jellyfin.bundle.js?x"></script></body></html>`)
	got := string(withWebExtras(page))
	if !strings.Contains(got, webExtrasScriptTag+"</head>") {
		t.Fatalf("script not added before </head>: %s", got)
	}
	if again := string(withWebExtras([]byte(got))); strings.Count(again, "ether-extras.js") != 1 {
		t.Fatalf("script added twice: %s", again)
	}
	for name, unexpected := range map[string]string{
		"no head":             `<html><script src="main.jellyfin.bundle.js?x"></script></html>`,
		"two heads":           `<html><head></head><head></head><script src="main.jellyfin.bundle.js"></script></html>`,
		"not jellyfin":        `<html><head></head><body>other app</body></html>`,
		"empty response":      ``,
		"wrong title":         `<html><head><title>Other</title><script src="main.jellyfin.bundle.js"></script></head></html>`,
		"rewrites asset URLs": `<html><head><title>Jellyfin</title><base href="/elsewhere/"><script src="main.jellyfin.bundle.js"></script></head></html>`,
		"no main script":      `<html><head><title>Jellyfin</title><script data-src="main.jellyfin.bundle.js"></script></head></html>`,
	} {
		if got := string(withWebExtras([]byte(unexpected))); got != unexpected {
			t.Errorf("%s: page changed to %q", name, got)
		}
	}
}

func TestWebExtrasScriptIsServed(t *testing.T) {
	rec := httptest.NewRecorder()
	serveWebExtrasJS(rec, httptest.NewRequest("GET", "/web/ether-extras.js", nil))
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/javascript") || !strings.Contains(rec.Body.String(), "Ether/WebExtras") {
		t.Fatalf("script response: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	h := jellyfinRouter(t, installedWebClient(t))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/jellyfin/web/ether-extras.js", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "/dashboard") {
		t.Fatalf("served script: %d", rec.Code)
	}
}

func TestConsoleBase(t *testing.T) {
	for portal, want := range map[string]string{
		"https://dashboard.example.com/ether/me": "https://dashboard.example.com/ether",
		"http://192.168.1.5:32400/ether/me/":     "http://192.168.1.5:32400/ether",
		"https://me.example.com/viewers":         "",
		"ftp://example.com/ether/me":             "",
		"not a url":                              "",
	} {
		if got := consoleBase(portal); got != want {
			t.Errorf("consoleBase(%q) = %q, want %q", portal, got, want)
		}
	}
}

func TestWebExtrasSendsTheConsoleOnlyToTheOwner(t *testing.T) {
	i := &instance{protocol: "jellyfin", host: frontend.Host{ViewerPortalURL: func(context.Context, *http.Request) (string, error) {
		return "https://media.example.com/ether/me", nil
	}}}
	call := func(v *frontend.Viewer, token string) (int, map[string]any) {
		r := httptest.NewRequest("GET", "/Ether/WebExtras", nil)
		if v != nil {
			r = r.WithContext(context.WithValue(r.Context(), principalKey{}, principal{viewer: v, token: token}))
		}
		w := httptest.NewRecorder()
		i.webExtras(w, r)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	if code, out := call(&frontend.Viewer{ID: 1, IsOwner: true}, "session"); code != http.StatusOK || out["console"] != "https://media.example.com/ether" {
		t.Fatalf("owner: %d %v", code, out)
	}
	if code, out := call(&frontend.Viewer{ID: 2}, "session"); code != http.StatusForbidden || out["console"] != nil {
		t.Fatalf("viewer got the console: %d %v", code, out)
	}
	if code, out := call(&frontend.Viewer{ID: 1, IsOwner: true, Delegated: true}, "session"); code != http.StatusForbidden || out["console"] != nil {
		t.Fatalf("delegated credential got the console: %v", out)
	}
	if code, out := call(&frontend.Viewer{ID: 1, IsOwner: true}, "ek1_example"); code != http.StatusForbidden || out["console"] != nil {
		t.Fatalf("API key got the console: %d %v", code, out)
	}
	if code, _ := call(nil, ""); code != http.StatusUnauthorized {
		t.Fatalf("anonymous: %d", code)
	}
}
